package k8s

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// Tracker shares the API client across a plan's sequential attempts.
type Tracker struct {
	client      dynamic.Interface
	collections []Collection
}

func NewTracker(config string) (*Tracker, error) {
	cfg, err := kube.Config(config)
	if err != nil {
		return nil, err
	}
	return NewTrackerForConfig(cfg)
}

func NewTrackerForConfig(config *rest.Config) (*Tracker, error) {
	cfg := rest.CopyConfig(config)
	cfg.Burst = max(cfg.Burst, 2*len(WorkloadCollections()))
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &Tracker{client: client, collections: WorkloadCollections()}, nil
}

type attemptTracker struct {
	*Tracker
	o               *watchGroup
	serial          sync.Mutex
	targetMu        sync.Mutex
	collections     map[string]bool
	executionLabels []string
	targets         map[TrackedLookup]types.UID
	namedWatches    map[TrackedLookup]bool
	wake            chan struct{}
}

// Session tracks the collections and named lookups for one execution.
type Session struct {
	tracker *attemptTracker
	startMu sync.Mutex
	started bool
}

// NewSession creates a session before callbacks can request related objects.
func (t *Tracker) NewSession(ctx context.Context, sink KubernetesEventSink, labels ...string) (KubernetesSession, error) {
	if sink == nil {
		return nil, fmt.Errorf("tracker requires an event sink")
	}
	ctx, cancel := context.WithCancel(ctx)
	o := &watchGroup{ctx: ctx, cancel: cancel, sink: sink}
	a := &attemptTracker{
		Tracker:         t,
		o:               o,
		executionLabels: slices.Clone(labels),
		wake:            make(chan struct{}, 1),
		targets:         map[TrackedLookup]types.UID{},
		namedWatches:    map[TrackedLookup]bool{},
		collections:     map[string]bool{},
	}
	return &Session{tracker: a}, nil
}

// Start establishes baselines before returning and keeps watching until Close.
func (s *Session) Start(namespaces []string, initial []TrackedLookup) error {
	for _, ns := range namespaces {
		if ns == "" {
			return fmt.Errorf("empty workload namespace")
		}
	}
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if s.started {
		return fmt.Errorf("tracker session already started")
	}
	s.started = true
	a := s.tracker
	o := a.o
	ctx := o.ctx
	for _, key := range initial {
		a.add(key)
		o.sink.LookupStatus(key, a.read(ctx, key, true))
	}
	for _, ns := range namespaces {
		for _, c := range a.Tracker.collections {
			if c.Namespaced {
				a.scope(ns, c, "")
			}
		}
	}
	if err := ctx.Err(); err != nil {
		o.Close()
		return err
	}
	o.workers.Go(func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-a.wake:
				a.refresh(ctx)
			case <-ticker.C:
				a.refresh(ctx)
			}
		}
	})
	return nil
}

// Request adds a named object to the continuously refreshed lookups.
func (s *Session) Request(target TrackedLookup) { s.tracker.add(target) }

// ResolveKind checks the source and scope against the session's declared collections.
func (s *Session) ResolveKind(resource core.Resource) (schema.GroupVersionKind, error) {
	if err := s.tracker.o.ctx.Err(); err != nil {
		return schema.GroupVersionKind{}, err
	}
	if resource.Source != kubernetesSource || resource.Kind == "" {
		return schema.GroupVersionKind{}, fmt.Errorf("invalid Kubernetes resource source or kind")
	}
	gv, err := schema.ParseGroupVersion(resource.APIVersion)
	if err != nil || gv.Version == "" {
		return schema.GroupVersionKind{}, fmt.Errorf("invalid API version %q", resource.APIVersion)
	}
	kind := gv.WithKind(resource.Kind)
	collection, ok := s.tracker.collection(kind)
	if !ok || collection.Namespaced != (resource.Namespace != "") {
		return schema.GroupVersionKind{}, fmt.Errorf("invalid tracking scope for %s", kind)
	}
	return kind, nil
}

// Watch starts a namespaced collection watch with an optional label selector.
func (s *Session) Watch(namespace string, kind schema.GroupVersionKind, selector string) error {
	if namespace == "" {
		return fmt.Errorf("empty watch namespace")
	}
	a := s.tracker
	a.serial.Lock()
	defer a.serial.Unlock()
	c, ok := a.collection(kind)
	if !ok || !c.Namespaced {
		return fmt.Errorf("no namespaced collection declared for %s", kind)
	}
	a.scope(namespace, c, selector)
	return a.o.ctx.Err()
}

// Close stops the session and waits for its workers.
func (s *Session) Close() { s.tracker.o.Close() }

func (t *Tracker) collection(kind schema.GroupVersionKind) (Collection, bool) {
	for _, c := range t.collections {
		if c.Kind == kind {
			return c, true
		}
	}
	return Collection{}, false
}
func (a *Tracker) resource(kind schema.GroupVersionKind) (dynamic.NamespaceableResourceInterface, error) {
	c, ok := a.collection(kind)
	if !ok {
		return nil, fmt.Errorf("no collection declared for %s", kind)
	}
	return a.client.Resource(kind.GroupVersion().WithResource(c.Resource)), nil
}
func (a *attemptTracker) scope(ns string, c Collection, selector string) {
	k := ns + "/" + c.Resource
	if a.collections[k] {
		return
	}
	a.collections[k] = true
	collection := collection{client: a.client.Resource(c.Kind.GroupVersion().WithResource(c.Resource)).Namespace(ns), Collection: c, selector: selector, scopeName: ns, executionLabels: a.executionLabels}
	ready := make(chan struct{})
	a.o.workers.Go(func() { a.o.follow(a.o.ctx, collection, func() { close(ready) }) })
	<-ready
}
func (a *attemptTracker) add(k TrackedLookup) bool {
	if k.Name == "" {
		return false
	}
	a.targetMu.Lock()
	defer a.targetMu.Unlock()
	if _, exists := a.targets[k]; exists {
		return false
	}
	a.targets[k] = k.ExpectedUID
	select {
	case a.wake <- struct{}{}:
	default:
	}
	return true
}

func (s *Session) GetObject(ctx context.Context, key K8sKey) (Object, bool, error) {
	if key.Name == "" {
		return Object{}, false, fmt.Errorf("incomplete Kubernetes resource identity")
	}
	kind, err := s.ResolveKind(key.resource())
	if err != nil {
		return Object{}, false, err
	}
	obj, found, err := s.tracker.get(ctx, kind, key.Namespace, key.Name)
	if err != nil || !found || (key.UID != "" && string(key.UID) != obj.UID) {
		return Object{}, false, err
	}
	return obj, true, nil
}

func (a *attemptTracker) get(ctx context.Context, kind schema.GroupVersionKind, namespace, name string) (Object, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resource, err := a.resource(kind)
	if err != nil {
		return Object{}, false, err
	}
	var client dynamic.ResourceInterface = resource
	if namespace != "" {
		client = resource.Namespace(namespace)
	}
	raw, err := client.Get(ctx, name, metav1.GetOptions{})
	if status, ok := err.(apierrors.APIStatus); ok && apierrors.IsNotFound(err) {
		if details := status.Status().Details; details != nil && details.Name == name {
			return Object{}, false, nil
		}
	}
	if err == nil {
		var obj Object
		obj, err = observeObject(kind, raw, a.executionLabels...)
		if err == nil {
			if obj.Name != name || obj.Namespace != namespace {
				return Object{}, false, fmt.Errorf("%s %s: GET returned a different object", kind.Kind, name)
			}
			return obj, true, nil
		}
	}
	return Object{}, false, fmt.Errorf("%s %s: %w", kind.Kind, name, err)
}

func (a *attemptTracker) read(ctx context.Context, k TrackedLookup, baseline bool) error {
	obj, found, err := a.get(ctx, k.Kind, k.Namespace, k.Name)
	if err != nil {
		return err
	}
	return a.acceptNamed(k, obj, found, baseline)
}

func (a *attemptTracker) acceptNamed(k TrackedLookup, obj Object, found, baseline bool) error {
	missing := !found
	o := a.o
	a.targetMu.Lock()
	old := a.targets[k]
	a.targetMu.Unlock()
	if old != "" && (missing || string(old) != obj.UID) {
		ref := corev1.ObjectReference{Namespace: k.Namespace, Name: k.Name, UID: old}
		ref.SetGroupVersionKind(k.Kind)
		if err := o.sink.Missing(ref, time.Now()); err != nil {
			return err
		}
	}
	if missing {
		if k.discovered && old == "" {
			return fmt.Errorf("%s %s: cannot resolve identity by name", k.Kind.Kind, k.Name)
		}
		return nil
	}
	if k.discovered {
		if k.ExpectedUID != "" && obj.UID != string(k.ExpectedUID) {
			return nil
		}
	} else {
		acceptedObject, accepted, err := o.sink.AcceptLookup(k, obj, baseline, old)
		if err != nil {
			return err
		}
		if !accepted {
			return nil
		}
		obj = acceptedObject
	}
	if err := o.record(watch.Modified, obj, baseline); err != nil {
		return err
	}
	a.targetMu.Lock()
	a.targets[k] = types.UID(obj.UID)
	a.targetMu.Unlock()
	return nil
}
func (a *attemptTracker) refresh(ctx context.Context) {
	a.serial.Lock()
	defer a.serial.Unlock()

	// New targets wake the next pass while this one performs GETs without the map lock.
	a.targetMu.Lock()
	targets := slices.Collect(maps.Keys(a.targets))
	a.targetMu.Unlock()

	for _, key := range targets {
		if ctx.Err() != nil {
			break
		}
		if !a.namedWatches[key] {
			a.o.sink.LookupStatus(key, a.read(ctx, key, false))
		}
	}
}

// FollowObject pairs the initial named GET with a metadata.name-scoped watch.
func (s *Session) FollowObject(target TrackedLookup) {
	a := s.tracker
	a.serial.Lock()
	defer a.serial.Unlock()
	if a.o.ctx.Err() != nil || !a.add(target) {
		return
	}
	a.namedWatches[target] = true
	a.o.workers.Go(func() { a.followObject(a.o.ctx, target) })
}

func namedWatchScope(target TrackedLookup) string {
	return target.Kind.String() + " in " + namedWatchScopeName(target)
}

func namedWatchScopeName(target TrackedLookup) string {
	name := target.Namespace + "/" + target.Name
	if target.ExpectedUID != "" {
		name += " (" + string(target.ExpectedUID) + ")"
	}
	return name
}

func (a *attemptTracker) followObject(ctx context.Context, target TrackedLookup) {
	declared, ok := a.collection(target.Kind)
	if !ok {
		return
	}
	resource := a.client.Resource(target.Kind.GroupVersion().WithResource(declared.Resource))
	var client dynamic.ResourceInterface = resource
	if target.Namespace != "" {
		client = resource.Namespace(target.Namespace)
	}
	collection := collection{
		Collection: declared, client: client, executionLabels: a.executionLabels,
		scopeName: namedWatchScopeName(target), fieldSelector: fields.OneTermEqualSelector("metadata.name", target.Name).String(),
	}
	var version string
	for ctx.Err() == nil {
		if version == "" {
			if err := a.read(ctx, target, false); err != nil {
				a.o.sink.LookupStatus(target, err)
				if !watchRetry(ctx) {
					return
				}
				continue
			}
			a.o.sink.LookupStatus(target, nil)
			items, rv, err := collection.list(ctx)
			if err == nil {
				var obj Object
				for _, item := range items {
					obj = item
				}
				err = a.acceptNamed(target, obj, obj.UID != "", false)
			}
			if err != nil {
				a.o.sink.WatchStatus(collection.description(), err)
				if !watchRetry(ctx) {
					return
				}
				continue
			}
			version = rv
		}
		err := a.o.watch(ctx, collection, &version, func(event watch.EventType, obj Object) error {
			return a.observeNamedWatch(target, event, obj)
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			a.o.sink.WatchStatus(collection.description(), err)
			if errors.Is(err, errExpired) || errors.Is(err, errWatchEvent) {
				a.o.sink.WatchStatus(collection.description()+" history", err)
			}
			version = ""
		}
		if !watchRetry(ctx) {
			return
		}
	}
}

func watchRetry(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(time.Second):
		return true
	}
}

func (a *attemptTracker) observeNamedWatch(target TrackedLookup, event watch.EventType, obj Object) error {
	if obj.Name != target.Name || obj.Namespace != target.Namespace || (target.ExpectedUID != "" && obj.UID != string(target.ExpectedUID)) {
		return nil
	}
	if event == watch.Deleted {
		ref := corev1.ObjectReference{Namespace: target.Namespace, Name: target.Name, UID: types.UID(obj.UID)}
		ref.SetGroupVersionKind(target.Kind)
		return a.o.sink.Missing(ref, time.Now())
	}
	return a.acceptNamed(target, obj, true, false)
}
