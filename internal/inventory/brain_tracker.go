package inventory

import (
	"context"
	"fmt"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

// ExecutionInventory is the handle for one attempt's tracking session.
type ExecutionInventory struct {
	coordinator *Coordinator
	id          string
}

func (e *ExecutionInventory) Inventory() Inventory { return e.Done().Inventory }

// BeginExecution creates one coordinator and establishes its baseline before the workload starts.
func BeginExecution(ctx context.Context, tracker KubernetesSessionFactory, id string, names []string, discovery Discovery, labels ...string) (*ExecutionInventory, error) {
	if id == "" || len(names) == 0 || tracker == nil {
		return nil, fmt.Errorf("execution requires a tracker, ID and workload namespaces")
	}
	c := newCoordinator(ctx, New(id))
	session, err := tracker.NewSession(c.ctx, kubernetesTranslator{c}, labels...)
	if err != nil {
		c.Close()
		return nil, err
	}
	c.session = session
	execution := &ExecutionInventory{coordinator: c, id: id}
	initial := make([]TrackedLookup, 0, len(names))
	if !c.call(func(s *executionState) {
		if discovery != nil {
			scope, _ := discovery.(DiscoveryScope)
			execution.startDiscovery(s, discovery, func(history, changed []Record) []DiscoveryRequest {
				return kubernetesDiscoveryRequests(history, changed, scope)
			})
		}
		for _, ns := range names {
			initial = append(initial, s.register(lookup{kind: namespaceKind, name: ns, verify: executionVerifier{}}))
		}
	}) {
		c.Close()
		return nil, c.ctx.Err()
	}
	if err := session.Start(names, initial); err != nil {
		c.Close()
		return nil, err
	}
	return execution, nil
}

// Start discovery before the first baseline or watch callback.
func (e *ExecutionInventory) startDiscovery(s *executionState, discovery Discovery, reconcile func(history, changed []Record) []DiscoveryRequest) {
	c := e.coordinator
	worker := &discoveryWorker{
		discovery: discovery,
		reader:    c,
		recorder:  e,
		tracker:   c.session,
		reconcile: reconcile,
		notify:    func() { c.call((*executionState).signal) },
		pending:   make(map[resourceID]core.Resource),
		seen:      make(map[resourceID]string),
		wake:      make(chan struct{}, 1),
	}
	s.observed = make(map[resourceID]observedVersion)
	s.dirty = make(map[resourceID]bool)
	s.discovery = worker
	c.workers.Go(func() { worker.run(c.ctx) })
}

// WatchCollection limits additional watches to this execution's labeled resources.
func (e *ExecutionInventory) WatchCollection(resource core.Resource) error {
	if resource.Namespace == "" || resource.Name != "" || resource.UID != "" {
		return fmt.Errorf("collection tracking requires a namespace and no object identity")
	}
	session := e.coordinator.session
	if session == nil {
		return fmt.Errorf("collection tracking requires a session")
	}
	kind, err := session.ResolveKind(resource)
	if err != nil {
		return err
	}
	return session.Watch(resource.Namespace, kind, ExecutionLabel+"="+e.id)
}

// TrackNamed registers a lookup that requires the execution label before accepting a new UID.
func (e *ExecutionInventory) TrackNamed(resource core.Resource) error {
	if resource.Name == "" || resource.UID != "" {
		return fmt.Errorf("named tracking requires a name and no UID")
	}
	c := e.coordinator
	if c.session == nil {
		return fmt.Errorf("named tracking requires a session")
	}
	kind, err := c.session.ResolveKind(resource)
	if err != nil {
		return err
	}
	request := lookup{kind: kind, namespace: resource.Namespace, name: resource.Name, verify: executionVerifier{}}
	if !c.call(func(s *executionState) { c.session.Request(s.register(request)) }) {
		return c.ctx.Err()
	}
	return nil
}

func (e *ExecutionInventory) Close() { e.coordinator.Close() }
