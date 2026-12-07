package inventory

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

var classKind = schema.FromAPIVersionAndKind("storage.k8s.io/v1", "StorageClass")
var profileKind = schema.FromAPIVersionAndKind("cdi.kubevirt.io/v1beta1", "StorageProfile")

func (t *Tracker) Begin(ctx context.Context, id string, names []string, labels ...string) (*ExecutionInventory, error) {
	if id == "" || len(names) == 0 {
		return nil, fmt.Errorf("tracker requires an execution ID and at least one workload namespace")
	}
	l := New(id)
	resolver := newResourceResolver(l)
	session, err := t.NewSession(ctx, &resolver, labels...)
	if err != nil {
		return nil, err
	}
	o := session.tracker.o
	o.ledgers = map[string]*Ledger{id: l}
	o.baselineGaps = make(map[schema.GroupVersionKind]string)
	o.first = &ExecutionInventory{o, l}
	resolver.ledgers = o.ledgers
	resolver.requestLookup = func(request lookup) { session.Request(resolver.track(request)) }
	initial := make([]TrackedLookup, 0, len(names))
	for _, ns := range names {
		initial = append(initial, resolver.track(lookup{kind: namespaceKind, name: ns, verify: executionVerifier{}}))
	}
	if err := session.Start(names, initial); err != nil {
		session.Close()
		return nil, err
	}
	return o.first, nil
}

func (e *ExecutionInventory) TrackSnapshotNamespace(ns string) error {
	a := e.observer.tracker
	s := &Session{tracker: a}
	return s.Watch(ns, snapshotKind, ExecutionLabel+"="+e.ledger.ExecutionID())
}

func (e *ExecutionInventory) TrackStorageClass(name string) {
	o := e.observer
	o.mu.Lock()
	defer o.mu.Unlock()
	if resolver, ok := o.resolver.(*resourceResolver); ok {
		resolver.requestExecution(classKind, name)
	}
}

func (e *ExecutionInventory) Close() { e.observer.Close() }
