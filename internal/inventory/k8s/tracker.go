package k8s

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
)

// eventBufferSize backs the tracker's event channel. Large enough that a
// boot storm never backpressures stream readers into apiserver slow-watch
// termination while the single consumer catches up.
const eventBufferSize = 4096

type ExecutionTracker interface {
	Start(context.Context) (<-chan Observation, error)
	TrackObject(context.Context, K8sKey) error
	TrackRule(context.Context, K8sRule) error
}

type K8sRule struct {
	Namespace string
	GVKs      []schema.GroupVersionKind
}

type RelationshipProjector interface {
	Project(*unstructured.Unstructured) *unstructured.Unstructured
}

type EvidenceReader interface {
	Evidence(K8sKey) (Evidence, bool)
	// FindEvidence returns discovery evidence for a kind; an empty name
	// matches every observed record of that kind and namespace.
	FindEvidence(schema.GroupVersionKind, string, string) []Evidence
}

type ObjectReader interface {
	GetObject(context.Context, K8sKey) (*unstructured.Unstructured, bool, error)
	ListObjects(context.Context, schema.GroupVersionKind, string) ([]*unstructured.Unstructured, error)
}

type Tracker interface {
	ExecutionTracker
	ObjectReader
}

type K8sKey struct {
	GVK       schema.GroupVersionKind
	Namespace string
	Name      string
	UID       types.UID
}

type target struct {
	key             K8sKey
	client          dynamic.ResourceInterface
	selector        string
	baseline        bool
	baselineUnknown bool
	versionWarned   bool
}

type K8sTracker struct {
	client    dynamic.Interface
	meta      metadata.Interface
	mapper    meta.RESTMapper
	events    chan Observation
	logger    *slog.Logger
	labels    []string
	projector RelationshipProjector

	mu      sync.Mutex
	ctx     context.Context
	streams map[schema.GroupVersionKind]*kindStream
	workers sync.WaitGroup

	projectMu sync.Mutex
}

var _ Tracker = (*K8sTracker)(nil)

func NewTracker(client dynamic.Interface, metaClient metadata.Interface, mapper meta.RESTMapper, projector RelationshipProjector, labels ...string) *K8sTracker {
	return &K8sTracker{
		client: client, meta: metaClient, mapper: mapper, projector: projector,
		labels: append([]string(nil), labels...),
		events: make(chan Observation, eventBufferSize), logger: slog.Default(),
		streams: make(map[schema.GroupVersionKind]*kindStream),
	}
}

func (t *K8sTracker) Start(ctx context.Context) (<-chan Observation, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if t.ctx != nil {
		return nil, fmt.Errorf("tracker already started")
	}
	t.ctx = ctx
	for _, stream := range t.streams {
		stream := stream
		t.workers.Go(func() { stream.follow(ctx) })
	}
	go func() {
		<-ctx.Done()
		t.mu.Lock()
		t.streams = nil
		t.mu.Unlock()
		t.workers.Wait()
		close(t.events)
	}()
	return t.events, nil
}

func (t *K8sTracker) TrackRule(ctx context.Context, rule K8sRule) error {
	if rule.Namespace == "" || len(rule.GVKs) == 0 {
		return fmt.Errorf("tracking rule requires a namespace and at least one kind")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := t.registerable(); err != nil {
		return err
	}
	for _, kind := range rule.GVKs {
		stream, err := t.streamFor(kind)
		if err != nil {
			return err
		}
		stream.addNamespace(ctx, rule.Namespace)
	}
	return nil
}

func (t *K8sTracker) TrackObject(ctx context.Context, key K8sKey) error {
	if key.Name == "" {
		return fmt.Errorf("tracking an object requires a name")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := t.registerable(); err != nil {
		return err
	}
	// Cluster-scoped kinds (except the Namespace root) get no watch stream:
	// their lifecycle is owned by the discovery pass's re-GET. The lookup
	// is satisfied immediately — there is nothing to wait for.
	mapping, err := t.mapper.RESTMapping(key.GVK.GroupKind(), key.GVK.Version)
	if err != nil {
		return err
	}
	if mapping.Scope.Name() == meta.RESTScopeNameRoot && key.GVK != namespaceKind {
		t.emit(ctx, lookupDone(key))
		return nil
	}
	stream, err := t.streamFor(key.GVK)
	if err != nil {
		return err
	}
	if stream.namespaced {
		// A named namespaced target rides its kind's collection scope; the
		// ledger treats the named lookup as redundant once covered.
		stream.addNamespace(ctx, key.Namespace)
		return nil
	}
	stream.addTarget(key)
	return nil
}

// preRegisterKinds starts streams whose evidence discovery depends on
// before any scope needs them. With cluster-scoped kinds on lazy-GET, there
// is nothing to pre-register: those streams appear only when discovery
// registers a named target on them (lazy creation via TrackObject).
func (t *K8sTracker) preRegisterKinds() []schema.GroupVersionKind {
	return nil
}

// startupDiagnostics reports kinds that never completed their first sync,
// with the last error each saw, so the startup timeout names the cause.
// StreamKinds reports the kinds that have active watch streams; for tests
// verifying no cluster-scoped streams leaked.
func (t *K8sTracker) StreamKinds() []schema.GroupVersionKind {
	t.mu.Lock()
	defer t.mu.Unlock()
	kinds := make([]schema.GroupVersionKind, 0, len(t.streams))
	for gvk := range t.streams {
		kinds = append(kinds, gvk)
	}
	return kinds
}

func (t *K8sTracker) startupDiagnostics() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var lines []string
	for _, s := range t.streams {
		s.mu.Lock()
		if !s.everSynced && s.lastSyncErr != "" {
			lines = append(lines, fmt.Sprintf("%s: %s", s.gvk.Kind, s.lastSyncErr))
		}
		s.mu.Unlock()
	}
	slices.Sort(lines)
	return lines
}

func (t *K8sTracker) registerable() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ctx != nil && t.ctx.Err() != nil {
		return t.ctx.Err()
	}
	return nil
}

func (t *K8sTracker) resource(key K8sKey) (dynamic.ResourceInterface, error) {
	if key.GVK.Kind == "" || key.GVK.Version == "" {
		return nil, fmt.Errorf("missing kind or version for Kubernetes object")
	}
	mapping, err := t.mapper.RESTMapping(key.GVK.GroupKind(), key.GVK.Version)
	if err != nil {
		return nil, err
	}
	resource := t.client.Resource(mapping.Resource)
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		if key.Namespace == "" {
			return nil, fmt.Errorf("%s requires a namespace", key.GVK)
		}
		return resource.Namespace(key.Namespace), nil
	}
	if key.Namespace != "" {
		return nil, fmt.Errorf("%s is cluster-scoped", key.GVK)
	}
	return resource, nil
}

func read(ctx context.Context, scope target) (*unstructured.Unstructured, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	item, err := scope.client.Get(ctx, scope.key.Name, metav1.GetOptions{})
	if status, ok := err.(apierrors.APIStatus); ok && apierrors.IsNotFound(err) {
		if details := status.Status().Details; details != nil && details.Name == scope.key.Name {
			return nil, false, nil
		}
	}
	if err != nil {
		return nil, false, err
	}
	if item == nil || item.GroupVersionKind() != scope.key.GVK || item.GetName() != scope.key.Name || item.GetNamespace() != scope.key.Namespace || item.GetUID() == "" {
		return nil, false, fmt.Errorf("GET returned an invalid identity for %v", scope.key)
	}
	if scope.key.UID != "" && item.GetUID() != scope.key.UID {
		return nil, false, nil
	}
	return item, true, nil
}
