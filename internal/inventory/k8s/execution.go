package k8s

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

var namespaceKind = schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}

type DiscoveryService interface {
	Projector() RelationshipProjector
	Brain(EvidenceReader) core.Brain[K8sKey]
	Close(context.Context) error
}

type executionTracker interface {
	core.Tracker[K8sKey]
	TrackRule(context.Context, K8sRule) error
	Snapshot(context.Context) ([]core.Event[K8sKey], map[K8sKey]error)
}

type ExecutionTracker interface {
	executionTracker
	EvidenceReader
}

type ExecutionInventory struct {
	id       string
	label    string
	ctx      context.Context
	cancel   context.CancelFunc
	tracker  executionTracker
	evidence EvidenceReader
	ledger   core.Ledger[K8sKey]
	brain    core.Brain[K8sKey]
	tracking *inventory.Tracking[K8sKey]
	workers  sync.WaitGroup

	refreshMu       sync.Mutex
	mu              sync.Mutex
	initial         map[K8sKey]struct{}
	scopes          map[K8sKey]struct{}
	namespaces      map[string]K8sKey
	workload        map[string]struct{}
	unowned         map[K8sKey]core.Event[K8sKey]
	verified        map[K8sKey]struct{}
	discoveryErrors map[K8sKey]string
	confirmation    map[K8sKey]error
	discoveryGaps   []string
	discoveryDirty  bool
	discoveryBusy   bool
	changed         chan struct{}
}

func BeginExecution(ctx context.Context, tracker ExecutionTracker, id string, names []string, discovery DiscoveryService, label string, available ...WorkloadDiscovery) (*ExecutionInventory, error) {
	if id == "" || len(names) == 0 || tracker == nil || (reflect.ValueOf(tracker).Kind() == reflect.Pointer && reflect.ValueOf(tracker).IsNil()) || discovery == nil {
		return nil, fmt.Errorf("execution requires inventory tracking, discovery, and workload namespaces")
	}
	ctx, cancel := context.WithCancel(ctx)
	e := &ExecutionInventory{
		id: id, label: label, ctx: ctx, cancel: cancel, tracker: tracker, evidence: tracker,
		ledger: core.NewMemoryLedger[K8sKey](), initial: map[K8sKey]struct{}{},
		scopes: map[K8sKey]struct{}{}, namespaces: map[string]K8sKey{}, workload: map[string]struct{}{},
		unowned: map[K8sKey]core.Event[K8sKey]{}, verified: map[K8sKey]struct{}{},
		discoveryErrors: map[K8sKey]string{}, changed: make(chan struct{}),
	}
	e.tracking = inventory.NewTracking[K8sKey](tracker, e.ledger)
	brain := discovery.Brain(tracker)
	if brain == nil {
		cancel()
		return nil, fmt.Errorf("discovery service returned no inventory brain")
	}
	e.brain = brain
	kinds := workloadKinds()
	if len(available) > 0 {
		kinds = available[0].Kinds
		e.discoveryGaps = slices.Clone(available[0].Gaps)
	}
	for _, name := range names {
		if err := e.configureNamespace(name, kinds); err != nil {
			cancel()
			return nil, err
		}
	}
	events, err := e.tracker.Start(ctx)
	if err != nil {
		cancel()
		return nil, err
	}
	e.workers.Go(func() { e.consume(events) })
	e.workers.Go(e.discover)
	if err := e.wait(ctx, func() bool { return len(e.initial) == 0 }); err != nil {
		e.Close()
		return nil, err
	}
	return e, nil
}

func (e *ExecutionInventory) configureNamespace(name string, kinds []schema.GroupVersionKind) error {
	e.workload[name] = struct{}{}
	root := K8sKey{GVK: namespaceKind, Name: name}
	e.initial[root] = struct{}{}
	if err := e.tracking.TrackObject(e.ctx, root); err != nil {
		return err
	}
	for _, kind := range kinds {
		key := K8sKey{GVK: kind, Namespace: name}
		e.initial[key] = struct{}{}
		e.scopes[key] = struct{}{}
		e.tracking.ExpectLookup(key)
	}
	if len(kinds) == 0 {
		return nil
	}
	return e.tracker.TrackRule(e.ctx, K8sRule{Namespace: name, GVKs: kinds})
}

func (e *ExecutionInventory) TrackNamed(resource core.Resource) error {
	if resource.Source != "kubernetes" || resource.Name == "" || resource.UID != "" {
		return fmt.Errorf("named inventory tracking requires a Kubernetes name without a UID")
	}
	return e.tracking.TrackObject(e.ctx, resourceKey(resource))
}

func (e *ExecutionInventory) WatchCollection(resource core.Resource) error {
	if resource.Source != "kubernetes" || resource.Namespace == "" || resource.Name != "" || resource.UID != "" {
		return fmt.Errorf("collection tracking requires a Kubernetes namespace and kind")
	}
	key := resourceKey(resource)
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, exists := e.scopes[key]; exists {
		return nil
	}
	e.scopes[key] = struct{}{}
	e.tracking.ExpectLookup(key)
	rule := K8sRule{
		Namespace: key.Namespace, GVKs: []schema.GroupVersionKind{key.GVK},
	}
	if err := e.tracker.TrackRule(e.ctx, rule); err != nil {
		delete(e.scopes, key)
		e.tracking.Apply(core.Event[K8sKey]{Type: core.EventGap, Key: key, Diagnostic: err.Error()})
		e.signal()
		return err
	}
	return nil
}

func resourceKey(resource core.Resource) K8sKey {
	return K8sKey{GVK: schema.FromAPIVersionAndKind(resource.APIVersion, resource.Kind), Namespace: resource.Namespace, Name: resource.Name, UID: types.UID(resource.UID)}
}

func (e *ExecutionInventory) consume(events <-chan core.Event[K8sKey]) {
	for event := range events {
		e.mu.Lock()
		switch event.Type {
		case core.EventUpsert, core.EventDelete:
			e.observe(event)
		case core.EventLookupDone, core.EventGap:
			delete(e.initial, event.Key)
			e.tracking.Apply(event)
		}
		e.signal()
		e.mu.Unlock()
	}
}

func (e *ExecutionInventory) observe(event core.Event[K8sKey]) {
	key := event.Item.Key
	evidence, present := e.evidence.Evidence(key)
	if key.GVK == namespaceKind && event.Type == core.EventUpsert {
		if current := e.namespaces[key.Name]; current != key {
			delete(e.namespaces, key.Name)
		}
		if present && !evidence.Baseline && e.labelled(evidence) {
			e.namespaces[key.Name] = key
		}
	}
	if present && evidence.Baseline {
		return
	}
	if e.ledger.Has(key) || e.owns(key, evidence) {
		e.tracking.Apply(event)
		delete(e.unowned, key)
		e.reconcileOwnership()
		e.queueDiscovery()
		return
	}
	e.unowned[key] = event
	if key.GVK != namespaceKind {
		e.queueDiscovery()
	}
}

func (e *ExecutionInventory) owns(key K8sKey, evidence Evidence) bool {
	if evidence.Baseline {
		return false
	}
	if _, ok := e.verified[key]; ok || e.labelled(evidence) {
		return true
	}
	if evidence.OriginUnknown {
		return false
	}
	_, workload := e.workload[key.Namespace]
	_, ownedNamespace := e.namespaces[key.Namespace]
	return workload && ownedNamespace
}

func (e *ExecutionInventory) labelled(evidence Evidence) bool {
	values := evidence.Labels
	return values[kube.ExecutionLabel] == e.id || (e.label != "" && values[e.label] == e.id)
}

func (e *ExecutionInventory) reconcileOwnership() {
	for key, event := range e.unowned {
		evidence, _ := e.evidence.Evidence(key)
		if e.owns(key, evidence) {
			e.tracking.Apply(event)
			delete(e.unowned, key)
			e.queueDiscovery()
		}
	}
}

func (e *ExecutionInventory) queueDiscovery() {
	e.discoveryDirty = true
}

func (e *ExecutionInventory) signal() {
	close(e.changed)
	e.changed = make(chan struct{})
}

func (e *ExecutionInventory) wait(ctx context.Context, complete func() bool) error {
	for {
		e.mu.Lock()
		done, changed := complete(), e.changed
		e.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-e.ctx.Done():
			return e.ctx.Err()
		case <-changed:
		}
	}
}

func (e *ExecutionInventory) Close() {
	e.cancel()
	e.workers.Wait()
}

// Refresh reconciles the current scoped API view with the streamed observations.
func (e *ExecutionInventory) Refresh(ctx context.Context) {
	e.refreshMu.Lock()
	defer e.refreshMu.Unlock()
	events, failures := e.tracker.Snapshot(ctx)
	e.mu.Lock()
	for _, event := range events {
		e.observe(event)
	}
	e.confirmation = failures
	e.signal()
	e.mu.Unlock()
}

func (e *ExecutionInventory) Inventory() Inventory {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.inventoryLocked()
}

func (e *ExecutionInventory) inventoryLocked() Inventory {
	gaps := e.tracking.CoverageGaps()
	gaps = append(gaps, e.discoveryGaps...)
	for key, err := range e.confirmation {
		gaps = append(gaps, fmt.Sprintf("confirm %v: %v", key, err))
	}
	for _, err := range e.discoveryErrors {
		gaps = append(gaps, err)
	}
	for key := range e.unowned {
		if evidence, ok := e.evidence.Evidence(key); ok && evidence.OriginUnknown {
			gaps = append(gaps, fmt.Sprintf("ownership unknown for %v", key))
		}
	}
	result := Inventory{Gaps: slices.Sorted(slices.Values(gaps))}
	for _, item := range e.ledger.Snapshot() {
		result.History = append(result.History, e.cleanupRecord(item))
	}
	slices.SortFunc(result.History, compareRecords)
	for _, record := range result.History {
		if record.Item.State != core.StateDeleted {
			result.Survivors = append(result.Survivors, record)
		}
	}
	return result
}

func (e *ExecutionInventory) cleanupRecord(item core.Item[K8sKey]) Record {
	evidence, ok := e.evidence.Evidence(item.Key)
	record := Record{Item: item, LastSeen: evidence.LastSeen}
	if ok {
		record.SkipCleanupWait = strings.EqualFold(evidence.Labels[skipCleanupWaitLabel], "true")
		record.CleanupWaitReason = evidence.Annotations[cleanupWaitReasonAnnotation]
	}
	return record
}

func (e *ExecutionInventory) hasBlockingSurvivorLocked() bool {
	for _, item := range e.ledger.Snapshot() {
		if item.State != core.StateDeleted && e.cleanupRecord(item).blocksCleanupWait() {
			return true
		}
	}
	return false
}

func (e *ExecutionInventory) WaitClean(ctx context.Context) (inventory.CleanupResult, error) {
	e.Refresh(ctx)
	var settled Inventory
	err := e.wait(ctx, func() bool {
		if e.discoveryDirty || e.discoveryBusy || len(e.discoveryErrors) != 0 || e.tracking.HasBlockingConfirmation(e.confirmation) || e.tracking.HasPendingLookups() || e.tracking.HasBlockingGaps() {
			return false
		}
		if e.hasBlockingSurvivorLocked() {
			return false
		}
		inv := e.inventoryLocked()
		// Tracker evidence can change between the scan and the snapshot.
		if slices.ContainsFunc(inv.Survivors, Record.blocksCleanupWait) {
			return false
		}
		settled = inv
		return true
	})
	if err == nil {
		return settled.cleanupResult(), nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	inv := e.inventoryLocked()
	if e.tracking.HasPendingLookups() {
		inv.Gaps = append(inv.Gaps, "inventory observations still pending")
	}
	if e.discoveryDirty || e.discoveryBusy {
		inv.Gaps = append(inv.Gaps, "related-resource discovery still pending")
	}
	return inv.cleanupResult(), err
}

func (e *ExecutionInventory) discoveryKeys() []K8sKey {
	items := e.ledger.Snapshot()
	keys := make([]K8sKey, 0, len(items))
	for _, item := range items {
		keys = append(keys, item.Key)
	}
	return keys
}
