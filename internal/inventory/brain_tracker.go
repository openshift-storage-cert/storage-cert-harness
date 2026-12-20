package k8s

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

// ExecutionInventory is the handle for one attempt's tracking session.
type ExecutionInventory struct {
	coordinator *Coordinator
	tracker     *K8sTracker
	id          string
}

func (e *ExecutionInventory) Inventory() Inventory { return e.Done().Inventory }

// BeginExecution creates one coordinator and establishes its baseline before the workload starts.
func BeginExecution(ctx context.Context, tracker KubernetesSessionFactory, id string, names []string, discovery Discovery, labels ...string) (*ExecutionInventory, error) {
	if id == "" || len(names) == 0 || tracker == nil {
		return nil, fmt.Errorf("execution requires a tracker, ID and workload namespaces")
	}
	c := newCoordinator(ctx, New(id))
	watcher := newK8sTracker(c)
	watcher.names = names
	session, err := tracker.NewSession(c.ctx, watcher, labels...)
	if err != nil {
		c.Close()
		return nil, err
	}
	c.session = session
	watcher.session = session
	execution := &ExecutionInventory{coordinator: c, tracker: watcher, id: id}
	var startErr error
	if !c.call(func(s *executionState) {
		brain := &Korrel8rBrain{Discovery: discovery, reader: c, record: execution.RecordDiscovery}
		s.pipeline = core.NewOrchestrator[K8sKey](watcher, brain, s.resolver.ledger.items)
		s.resolver.ledger.pipeline = s.pipeline
		for _, ns := range names {
			watcher.initial = append(watcher.initial, s.register(lookup{kind: namespaceKind, name: ns, verify: executionVerifier{}}))
		}
		c.objects = watcher.objects
		c.events, startErr = s.pipeline.Start(c.ctx)
		if startErr != nil {
			return
		}
		if discovery != nil {
			execution.startDiscovery(s, s.pipeline.Spread, func(history, changed []Record) []DiscoveryRequest {
				return kubernetesDiscoveryRequests(history, changed, discovery)
			})
		}
	}) {
		c.Close()
		return nil, c.ctx.Err()
	}
	if startErr != nil {
		c.Close()
		return nil, startErr
	}
	if err := <-watcher.started; err != nil {
		c.Close()
		return nil, err
	}
	return execution, nil
}

// Start discovery before the first baseline or watch callback.
func (e *ExecutionInventory) startDiscovery(s *executionState, spread func(context.Context, K8sKey) error, reconcile func(history, changed []Record) []DiscoveryRequest) {
	c := e.coordinator
	worker := &discoveryWorker{
		spread:    spread,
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
	if e.tracker != nil {
		return e.tracker.followRule(e.coordinator.ctx, K8sRule{Namespace: resource.Namespace, GVKs: []schema.GroupVersionKind{kind}}, ExecutionLabel+"="+e.id)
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
