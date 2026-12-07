package inventory

import (
	"context"
	"errors"
	"fmt"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sort"
	"sync"
)

// ExecutionInventory provides read-only snapshots for one execution on the observer.
type ExecutionInventory struct {
	observer *Observer
	ledger   *Ledger
}

// Start waits for every initial baseline attempt before allowing workload creation.
func Start(ctx context.Context, kubeconfig, executionID string, resources []Collection) (*Observer, error) {
	if executionID == "" || len(resources) == 0 {
		return nil, errors.New("inventory requires an execution ID and collections")
	}
	config, err := kube.Config(kubeconfig)
	if err != nil {
		return nil, err
	}
	// Allow the initial LIST and WATCH for each collection in one burst.
	config.Burst = max(config.Burst, 2*len(resources))
	client, err := dynamic.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	seen := map[Collection]bool{}
	for _, r := range resources {
		if r.Kind.Empty() || r.Resource == "" || seen[r] {
			return nil, fmt.Errorf("invalid or duplicate inventory collection %v", r)
		}
		seen[r] = true
	}
	ctx, cancel := context.WithCancel(ctx)
	first := New(executionID)
	o := &Observer{changed: make(chan struct{}), ctx: ctx, ledgers: map[string]*Ledger{executionID: first}, cancel: cancel, unavailable: map[string]string{}}
	o.baselineGaps = make(map[schema.GroupVersionKind]string)
	o.first = &ExecutionInventory{o, first}
	resolver := newResourceResolver(first)
	resolver.ledgers = o.ledgers
	o.resolver = &resolver
	var ready sync.WaitGroup
	for _, r := range resources {
		c := collection{client: client.Resource(r.Kind.GroupVersion().WithResource(r.Resource)), Collection: r}
		o.collections = append(o.collections, c)
		ready.Add(1)
		o.workers.Go(func() {
			o.follow(ctx, c, ready.Done)
		})
	}
	ready.Wait()
	if err := ctx.Err(); err != nil {
		o.Close()
		return nil, err
	}
	return o, nil
}

// BeginExecution excludes already observed live UIDs and keeps earlier executions listening for late events.
func (o *Observer) BeginExecution(id string) (*ExecutionInventory, error) {
	if id == "" {
		return nil, errors.New("inventory requires an execution ID")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.ctx.Err(); err != nil {
		return nil, err
	}
	if _, exists := o.ledgers[id]; exists {
		return nil, fmt.Errorf("execution ID %q already registered", id)
	}
	l := New(id)
	for _, record := range o.first.ledger.List() {
		if !record.Deleted {
			if err := l.Seed(record.Observation, record.LastSeen); err != nil {
				return nil, err
			}
		}
	}
	// Only gaps that still overlap this execution belong in its ledger.
	for kind, reason := range o.baselineGaps {
		l.RecordGap(kind, reason, nil)
	}
	o.ledgers[id] = l
	return &ExecutionInventory{o, l}, nil
}

// Inventory returns the inventory for the execution passed to Start.
func (o *Observer) Inventory() Inventory { return o.first.Inventory() }

// LookupByExecID returns the inventory for a registered execution.
func (o *Observer) LookupByExecID(executionID string) (Inventory, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	ledger, ok := o.ledgers[executionID]
	if !ok {
		return Inventory{}, false
	}
	return (&ExecutionInventory{observer: o, ledger: ledger}).inventoryLocked(), true
}

func (e *ExecutionInventory) Inventory() Inventory {
	o := e.observer
	o.mu.Lock()
	defer o.mu.Unlock()
	return e.inventoryLocked()
}
func (e *ExecutionInventory) inventoryLocked() Inventory {
	o := e.observer
	s := resolveInventory(e.ledger)
	for r, reason := range o.unavailable {
		s.Gaps = append(s.Gaps, r+": "+reason)
	}
	sort.Strings(s.Gaps)
	return s
}
