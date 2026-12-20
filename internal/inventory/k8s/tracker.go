package k8s

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

type K8sRule struct {
	Namespace string
	GVKs      []schema.GroupVersionKind
	Selector  string
}

type RelationshipProjector interface {
	Project(*unstructured.Unstructured) *unstructured.Unstructured
}

type EvidenceReader interface {
	Evidence(K8sKey) (Evidence, bool)
	FindEvidence(schema.GroupVersionKind, string, string) []Evidence
}

type K8sKey struct {
	GVK       schema.GroupVersionKind
	Namespace string
	Name      string
	UID       types.UID
}

type target struct {
	key      K8sKey
	client   dynamic.ResourceInterface
	selector string
	labels   string
	baseline bool
}

type K8sTracker struct {
	client    dynamic.Interface
	mapper    meta.RESTMapper
	events    chan core.Event[K8sKey]
	labels    []string
	projector RelationshipProjector

	mu      sync.Mutex
	ctx     context.Context
	targets map[K8sKey]target
	workers sync.WaitGroup

	evidenceMu sync.RWMutex
	evidence   map[K8sKey]Evidence
}

var _ core.Tracker[K8sKey] = (*K8sTracker)(nil)

func NewTracker(client dynamic.Interface, mapper meta.RESTMapper, projector RelationshipProjector, labels ...string) *K8sTracker {
	return &K8sTracker{
		client: client, mapper: mapper, projector: projector, labels: append([]string(nil), labels...), events: make(chan core.Event[K8sKey], 64),
		targets: make(map[K8sKey]target), evidence: make(map[K8sKey]Evidence),
	}
}

func (t *K8sTracker) Start(ctx context.Context) (<-chan core.Event[K8sKey], error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if t.ctx != nil {
		return nil, fmt.Errorf("tracker already started")
	}
	t.ctx = ctx
	for _, scope := range t.targets {
		t.workers.Go(func() { t.follow(ctx, scope) })
	}
	go func() {
		<-ctx.Done()
		t.mu.Lock()
		t.targets = nil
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
	scopes := make([]target, 0, len(rule.GVKs))
	for _, kind := range rule.GVKs {
		key := K8sKey{GVK: kind, Namespace: rule.Namespace}
		client, err := t.resource(key)
		if err != nil {
			return err
		}
		scopes = append(scopes, target{key: key, client: client, labels: rule.Selector})
	}
	return t.register(ctx, scopes...)
}

func (t *K8sTracker) TrackObject(ctx context.Context, key K8sKey) error {
	if key.Name == "" {
		return fmt.Errorf("tracking an object requires a name")
	}
	client, err := t.resource(key)
	if err != nil {
		return err
	}
	return t.register(ctx, target{
		key: key, client: client,
		selector: fields.OneTermEqualSelector("metadata.name", key.Name).String(),
	})
}

func (t *K8sTracker) register(ctx context.Context, scopes ...target) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.ctx != nil && t.ctx.Err() != nil {
		return t.ctx.Err()
	}
	for _, scope := range scopes {
		if _, exists := t.targets[scope.key]; exists {
			continue
		}
		scope.baseline = t.ctx == nil
		t.targets[scope.key] = scope
		if t.ctx != nil {
			t.workers.Go(func() { t.follow(t.ctx, scope) })
		}
	}
	return nil
}

func (t *K8sTracker) Get(ctx context.Context, key K8sKey) (core.Item[K8sKey], bool, error) {
	if key.Name == "" {
		return core.Item[K8sKey]{}, false, fmt.Errorf("reading an object requires a name")
	}
	client, err := t.resource(key)
	if err != nil {
		return core.Item[K8sKey]{}, false, err
	}
	item, found, err := read(ctx, target{key: key, client: client})
	if err != nil || !found {
		return core.Item[K8sKey]{}, false, err
	}
	return toItem(item), true, nil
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
	if item.GroupVersionKind() != scope.key.GVK || item.GetName() != scope.key.Name || item.GetNamespace() != scope.key.Namespace || item.GetUID() == "" {
		return nil, false, fmt.Errorf("GET returned an invalid identity for %v", scope.key)
	}
	return item, scope.key.UID == "" || item.GetUID() == scope.key.UID, nil
}
