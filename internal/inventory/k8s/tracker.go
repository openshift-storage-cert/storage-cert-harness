package k8s

import (
	"context"
	"fmt"
	"log/slog"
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

type RelationshipProjector interface {
	Project(*unstructured.Unstructured) *unstructured.Unstructured
}

type EvidenceReader interface {
	Evidence(K8sKey) (Evidence, bool)
	FindEvidence(schema.GroupVersionKind, string, string) []Evidence
}

type ObjectReader interface {
	GetObject(context.Context, K8sKey) (*DiscoveryObject, bool, error)
}

type K8sKey struct {
	GVK       schema.GroupVersionKind
	Namespace string
	Name      string
	UID       types.UID
}

func (k K8sKey) nameKey() K8sKey {
	k.UID = ""
	return k
}

func (k K8sKey) collection() K8sKey {
	return K8sKey{GVK: k.GVK, Namespace: k.Namespace}
}

type target struct {
	key      K8sKey
	client   dynamic.ResourceInterface
	selector string
}

type K8sTracker struct {
	client    dynamic.Interface
	meta      metadata.Interface
	mapper    meta.RESTMapper
	logger    *slog.Logger
	projector RelationshipProjector
	projectMu sync.Mutex

	mu              sync.Mutex
	cancel          context.CancelFunc
	streams         map[schema.GroupVersionKind]*kindStream
	routes          map[K8sKey]map[*ExecutionInventory]struct{}
	watchRules      map[schema.GroupVersionKind]ParentReference
	relatedAttempts map[*ExecutionInventory]struct{}
	workers         sync.WaitGroup
}

func NewTracker(client dynamic.Interface, metaClient metadata.Interface, mapper meta.RESTMapper, projector RelationshipProjector) *K8sTracker {
	return &K8sTracker{
		client: client, meta: metaClient, mapper: mapper, projector: projector,
		logger:          slog.Default(),
		streams:         make(map[schema.GroupVersionKind]*kindStream),
		routes:          make(map[K8sKey]map[*ExecutionInventory]struct{}),
		relatedAttempts: make(map[*ExecutionInventory]struct{}),
	}
}

func (t *K8sTracker) Start(ctx context.Context, kinds []schema.GroupVersionKind) error {
	t.mu.Lock()
	if t.cancel != nil {
		t.mu.Unlock()
		return fmt.Errorf("tracker already started")
	}
	for _, kind := range append([]schema.GroupVersionKind{namespaceKind}, kinds...) {
		stream, err := t.newStream(kind)
		if err != nil {
			t.mu.Unlock()
			return err
		}
		t.streams[kind] = stream
	}
	run, cancel := context.WithCancel(ctx)
	t.cancel = cancel
	for _, stream := range t.streams {
		t.workers.Go(func() { stream.follow(run) })
	}
	t.mu.Unlock()

	startup, stop := context.WithTimeout(ctx, startupSyncTimeout)
	defer stop()
	for _, stream := range t.streams {
		select {
		case <-stream.ready:
		case <-startup.Done():
			t.Close()
			t.mu.Lock()
			var pending []string
			for kind, stream := range t.streams {
				select {
				case <-stream.ready:
				default:
					pending = append(pending, fmt.Sprintf("%s: %v", kind, stream.lastError))
				}
			}
			t.mu.Unlock()
			return fmt.Errorf("inventory watch startup: %w (pending: %v)", startup.Err(), pending)
		}
	}
	return nil
}

func (t *K8sTracker) Close() {
	t.mu.Lock()
	if t.cancel != nil {
		t.cancel()
	}
	t.mu.Unlock()
	t.workers.Wait()
}

func (t *K8sTracker) register(e *ExecutionInventory, scopes ...K8sKey) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.watchRules) > 0 {
		t.relatedAttempts[e] = struct{}{}
	}
	for _, scope := range scopes {
		if t.routes[scope] == nil {
			t.routes[scope] = make(map[*ExecutionInventory]struct{})
		}
		t.routes[scope][e] = struct{}{}
	}
}

func (t *K8sTracker) unregister(e *ExecutionInventory) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.relatedAttempts, e)
	for scope := range t.routes {
		delete(t.routes[scope], e)
		if len(t.routes[scope]) == 0 {
			delete(t.routes, scope)
		}
	}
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
