package k8s

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
)

type K8sRule struct {
	Namespace string
	GVKs      []schema.GroupVersionKind
}

// K8sKey identifies an observed UID or a Kubernetes lookup scope.
type K8sKey struct {
	GVK       schema.GroupVersionKind
	Namespace string
	Name      string
	UID       types.UID
	source    string
	scope     string
	token     uint64
}

// K8sTracker adapts the Kubernetes session's lookup and coverage events.
type K8sTracker struct {
	*Coordinator
	session KubernetesSession
	names   []string
	initial []TrackedLookup
	events  chan core.Event[K8sKey]
	started chan error

	objectMu sync.Mutex
	objects  chan objectObservation

	ruleMu      sync.Mutex
	rules       []K8sRule
	startCalled bool
	ready       bool
}

type objectObservation struct {
	facts    Observation
	baseline bool
	missing  bool
	at       time.Time
	done     chan error
}

var _ core.Tracker[K8sKey] = (*K8sTracker)(nil)

func newK8sTracker(c *Coordinator) *K8sTracker {
	return &K8sTracker{
		Coordinator: c,
		events:      make(chan core.Event[K8sKey]),
		started:     make(chan error, 1),
		objects:     make(chan objectObservation, 1),
	}
}

func (w *K8sTracker) Start(ctx context.Context) (<-chan core.Event[K8sKey], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w.ruleMu.Lock()
	defer w.ruleMu.Unlock()
	if w.startCalled {
		return nil, fmt.Errorf("Kubernetes tracker already started")
	}
	w.startCalled = true
	go func() { w.started <- w.startRules(ctx) }()
	return w.events, nil
}

func (w *K8sTracker) startRules(ctx context.Context) error {
	if err := w.session.Start(w.names, w.initial); err != nil {
		return err
	}
	w.ruleMu.Lock()
	defer w.ruleMu.Unlock()
	for _, rule := range w.rules {
		if err := w.followRule(ctx, rule, ""); err != nil {
			return err
		}
	}
	w.rules = nil
	w.ready = true
	return nil
}

func (w *K8sTracker) TrackRule(ctx context.Context, rule K8sRule) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if rule.Namespace == "" || len(rule.GVKs) == 0 {
		return fmt.Errorf("tracking rule requires a namespace and at least one kind")
	}
	for _, kind := range rule.GVKs {
		if _, err := w.session.ResolveKind((K8sKey{GVK: kind, Namespace: rule.Namespace}).resource()); err != nil {
			return err
		}
	}
	w.ruleMu.Lock()
	defer w.ruleMu.Unlock()
	if !w.ready {
		rule.GVKs = slices.Clone(rule.GVKs)
		w.rules = append(w.rules, rule)
		return nil
	}
	return w.followRule(ctx, rule, "")
}

func (w *K8sTracker) followRule(ctx context.Context, rule K8sRule, selector string) error {
	for _, kind := range rule.GVKs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := w.session.Watch(rule.Namespace, kind, selector); err != nil {
			return err
		}
	}
	return nil
}

func (w *K8sTracker) TrackObject(ctx context.Context, key K8sKey) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if key.Name == "" {
		return fmt.Errorf("incomplete Kubernetes resource identity")
	}
	kind, err := w.session.ResolveKind(key.resource())
	if err != nil {
		return err
	}
	target := TrackedLookup{Kind: kind, Namespace: key.Namespace, Name: key.Name, ExpectedUID: key.UID, discovered: true}
	if !w.call(func(s *executionState) {
		s.expect(target)
		s.expectScope(K8sKey{scope: namedWatchScope(target)})
	}) {
		return w.ctx.Err()
	}
	w.session.FollowObject(target)
	return nil
}

func (w *K8sTracker) Get(ctx context.Context, key K8sKey) (core.Item[K8sKey], bool, error) {
	item, ok, err := w.session.GetObject(ctx, key)
	if err != nil || !ok {
		return core.Item[K8sKey]{}, false, err
	}
	return toItem(item.Evidence()), true, nil
}

func (w *K8sTracker) publish(event core.Event[K8sKey]) {
	select {
	case w.events <- event:
	case <-w.ctx.Done():
	}
}

// deliver pairs each object event with its Kubernetes evidence in stream order.
func (w *K8sTracker) deliver(event core.Event[K8sKey], facts objectObservation) error {
	w.objectMu.Lock()
	defer w.objectMu.Unlock()
	facts.done = make(chan error, 1)
	w.objects <- facts
	select {
	case w.events <- event:
	case <-w.ctx.Done():
		<-w.objects
		return w.ctx.Err()
	}
	select {
	case err := <-facts.done:
		return err
	case <-w.stopped:
		return w.ctx.Err()
	}
}

func (w *K8sTracker) Observe(event watch.EventType, object Object, baseline bool, at time.Time) error {
	if err := interpretFields(&object); err != nil {
		return err
	}
	facts := object.Evidence()
	kind, err := watchEvent(event)
	if err != nil {
		return err
	}
	return w.deliver(objectEvent(kind, facts), objectObservation{facts: facts, baseline: baseline, at: at})
}

func (w *K8sTracker) Missing(ref corev1.ObjectReference, at time.Time) error {
	key := k8sKey(featureResource(ref))
	event := core.Event[K8sKey]{Type: core.EventDelete, Key: key, Item: core.Item[K8sKey]{Key: key, State: core.StateDeleted}}
	return w.deliver(event, objectObservation{missing: true, at: at})
}

func (w *K8sTracker) MarkGap(kind schema.GroupVersionKind, reason string) {
	w.Coordinator.MarkGap(kubernetesKind(kind), reason)
}

func (w *K8sTracker) AcceptLookup(target TrackedLookup, item Object, baseline bool, previous types.UID) (Object, bool, error) {
	data, accepted, err := w.acceptLookup(target.Token, item.Evidence(), baseline, string(previous))
	if !accepted || err != nil {
		return Object{}, false, err
	}
	item.Relationships = data.Relationships
	return item, true, nil
}

func watchEvent(event watch.EventType) (core.EventType, error) {
	switch event {
	case watch.Added, watch.Modified:
		return core.EventUpsert, nil
	case watch.Deleted:
		return core.EventDelete, nil
	default:
		return 0, fmt.Errorf("unknown Kubernetes watch event %q", event)
	}
}

func (w *K8sTracker) LookupStatus(target TrackedLookup, err error) {
	w.publish(coverageEvent(lookupScope(target), err))
}

func (w *K8sTracker) WatchStatus(scope string, err error) {
	w.publish(watchStatusEvent(scope, err))
}

func watchStatusEvent(scope string, err error) core.Event[K8sKey] {
	if err != nil {
		err = fmt.Errorf("%s: %w", scope, err)
	}
	return coverageEvent(K8sKey{scope: scope}, err)
}

func lookupScope(target TrackedLookup) K8sKey {
	return K8sKey{GVK: target.Kind, Namespace: target.Namespace, Name: target.Name, UID: target.ExpectedUID, token: target.Token}
}

func coverageEvent(key K8sKey, err error) core.Event[K8sKey] {
	if err != nil {
		return core.Event[K8sKey]{Type: core.EventGap, Key: key, Diagnostic: err.Error()}
	}
	return core.Event[K8sKey]{Type: core.EventLookupDone, Key: key}
}

func k8sKey(resource core.Resource) K8sKey {
	key := K8sKey{GVK: schema.FromAPIVersionAndKind(resource.APIVersion, resource.Kind), Namespace: resource.Namespace, Name: resource.Name, UID: types.UID(resource.UID)}
	if resource.Source != kubernetesSource {
		key.source = resource.Source
	}
	return key
}

func (key K8sKey) resource() core.Resource {
	source := key.source
	if source == "" {
		source = kubernetesSource
	}
	return core.Resource{Source: source, APIVersion: key.GVK.GroupVersion().String(), Kind: key.GVK.Kind, Namespace: key.Namespace, Name: key.Name, UID: string(key.UID)}
}

func toItem(object Observation) core.Item[K8sKey] {
	item := core.Item[K8sKey]{Key: k8sKey(object.ResourceMetadata.Resource), DeletionTimestamp: object.DeletionTimestamp, Diagnostics: object.Finalizers}
	if item.DeletionTimestamp != nil {
		item.State = core.StateTerminating
	}
	return item
}
