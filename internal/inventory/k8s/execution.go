package k8s

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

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

type ExecutionTracker interface {
	Start(context.Context) (<-chan Observation, error)
	TrackObject(context.Context, K8sKey) error
	TrackRule(context.Context, K8sRule) error
	Confirm(context.Context) confirmation
}

type ExecutionInventory struct {
	id      string
	label   string
	ctx     context.Context
	cancel  context.CancelFunc
	tracker ExecutionTracker
	ledger  executionLedger
	brain   core.Brain[K8sKey]
	workers sync.WaitGroup

	mu             sync.Mutex
	initial        map[K8sKey]struct{}
	workload       map[string]struct{}
	discoveryGaps  []string
	discoveryDirty bool
	discoveryBusy  bool
	changed        chan struct{}
}

func BeginExecution(ctx context.Context, tracker ExecutionTracker, id string, names []string, discovery DiscoveryService, label string, available ...WorkloadDiscovery) (*ExecutionInventory, error) {
	if id == "" || len(names) == 0 || tracker == nil || (reflect.ValueOf(tracker).Kind() == reflect.Pointer && reflect.ValueOf(tracker).IsNil()) || discovery == nil {
		return nil, fmt.Errorf("execution requires inventory tracking, discovery, and workload namespaces")
	}
	ctx, cancel := context.WithCancel(ctx)
	e := &ExecutionInventory{
		id: id, label: label, ctx: ctx, cancel: cancel, tracker: tracker,
		ledger: newExecutionLedger(), initial: map[K8sKey]struct{}{},
		workload: map[string]struct{}{}, changed: make(chan struct{}),
	}
	brain := discovery.Brain(e)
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
	if err := e.ledger.track(e.ctx, e.tracker, root); err != nil {
		return err
	}
	for _, kind := range kinds {
		key := K8sKey{GVK: kind, Namespace: name}
		e.initial[key] = struct{}{}
		e.ledger.expect(key)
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
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ledger.track(e.ctx, e.tracker, resourceKey(resource))
}

func (e *ExecutionInventory) WatchCollection(resource core.Resource) error {
	if resource.Source != "kubernetes" || resource.Namespace == "" || resource.Name != "" || resource.UID != "" {
		return fmt.Errorf("collection tracking requires a Kubernetes namespace and kind")
	}
	key := resourceKey(resource)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ledger.lookups[key].registered {
		return nil
	}
	e.ledger.expect(key)
	rule := K8sRule{
		Namespace: key.Namespace, GVKs: []schema.GroupVersionKind{key.GVK},
	}
	if err := e.tracker.TrackRule(e.ctx, rule); err != nil {
		e.ledger.lookups[key] = lookup{failure: err.Error()}
		e.signal()
		return err
	}
	return nil
}

func resourceKey(resource core.Resource) K8sKey {
	return K8sKey{GVK: schema.FromAPIVersionAndKind(resource.APIVersion, resource.Kind), Namespace: resource.Namespace, Name: resource.Name, UID: types.UID(resource.UID)}
}

func (e *ExecutionInventory) consume(events <-chan Observation) {
	for event := range events {
		e.mu.Lock()
		switch {
		case event.list != nil:
			e.applyList(event)
		case event.Type == core.EventLookupDone || event.Type == core.EventGap:
			delete(e.initial, event.Key)
			e.ledger.status(event.Event)
		default:
			e.observe(event)
		}
		e.signal()
		e.mu.Unlock()
	}
}

func (e *ExecutionInventory) applyList(event Observation) {
	scope := event.Scope
	if scope.Name == "" && !event.list.filtered {
		e.ledger.collections[scope] = true
	}
	present := make(map[K8sKey]struct{}, len(event.list.items))
	for _, item := range event.list.items {
		present[item.item.Key] = struct{}{}
		e.observe(resourceEvent(scope, core.EventUpsert, item))
	}
	if event.list.filtered {
		return
	}
	for key, record := range e.ledger.resources {
		if _, found := present[key]; !found && record.observed && e.ledger.covers(record, scope) {
			e.observe(resourceEvent(scope, core.EventDelete, observation{
				item: record.item, resourceVersion: event.ResourceVersion,
			}))
		}
	}
	if scope.UID != "" {
		if _, found := present[scope]; !found {
			e.observe(resourceEvent(scope, core.EventDelete, observation{
				item: core.Item[K8sKey]{Key: scope}, resourceVersion: event.ResourceVersion,
			}))
		}
	}
}

func (e *ExecutionInventory) observe(event Observation) {
	if !e.ledger.observe(event) {
		return
	}
	key := event.Item.Key
	record := e.ledger.resources[key]
	if record.evidence.Baseline {
		return
	}
	if !record.owned && e.owns(key, record) {
		record.owned = true
		e.ledger.resources[key] = record
	}
	if record.owned || key.GVK != namespaceKind {
		e.discoveryDirty = true
	}
	if key.GVK == namespaceKind && record.owned {
		e.reconcileOwnership()
	}
}

func (e *ExecutionInventory) owns(key K8sKey, record resourceRecord) bool {
	if !record.observed || record.evidence.Baseline {
		return false
	}
	if record.verified || e.labelled(record.evidence) {
		return true
	}
	if key.Namespace == "" || record.evidence.OriginUnknown {
		return false
	}
	if _, workload := e.workload[key.Namespace]; !workload {
		return false
	}
	var latest resourceRecord
	for root, namespace := range e.ledger.resources {
		if root.GVK != namespaceKind || root.Name != key.Namespace || !namespace.observed {
			continue
		}
		deleted := namespace.item.State == core.StateDeleted
		latestDeleted := latest.item.State == core.StateDeleted
		if !latest.observed || (!deleted && latestDeleted) ||
			(deleted == latestDeleted && namespace.evidence.LastSeen.After(latest.evidence.LastSeen)) {
			latest = namespace
		}
	}
	return latest.owned
}

func (e *ExecutionInventory) labelled(evidence Evidence) bool {
	values := evidence.Labels
	return values[kube.ExecutionLabel] == e.id || (e.label != "" && values[e.label] == e.id)
}

func (e *ExecutionInventory) reconcileOwnership() {
	for key, record := range e.ledger.resources {
		if !record.owned && e.owns(key, record) {
			record.owned = true
			e.ledger.resources[key] = record
			e.discoveryDirty = true
		}
	}
}

func (e *ExecutionInventory) Evidence(key K8sKey) (Evidence, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	record := e.ledger.resources[key]
	return record.discoveryEvidence(), record.observed
}

func (e *ExecutionInventory) FindEvidence(gvk schema.GroupVersionKind, namespace, name string) []Evidence {
	e.mu.Lock()
	defer e.mu.Unlock()
	var matches []Evidence
	for key, record := range e.ledger.resources {
		if key.GVK == gvk && key.Namespace == namespace && key.Name == name && record.observed {
			matches = append(matches, record.discoveryEvidence())
		}
	}
	return matches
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

// Refresh waits for a fresh observation and discovery pass before teardown.
func (e *ExecutionInventory) Refresh(ctx context.Context) error {
	return e.confirmBoundary(ctx, nil)
}

func (e *ExecutionInventory) confirmBoundary(ctx context.Context, settled func() bool) error {
	var failures map[K8sKey]error
	for ctx.Err() == nil && e.ctx.Err() == nil {
		e.mu.Lock()
		generation := e.ledger.generation
		e.mu.Unlock()
		check := e.tracker.Confirm(ctx)
		failures = check.failures
		if len(failures) != 0 {
			select {
			case <-ctx.Done():
			case <-e.ctx.Done():
			case <-time.After(time.Second):
			}
			continue
		}
		err := e.wait(ctx, func() bool {
			return e.ledger.generation != generation || (e.ledger.caughtUp(check) && e.readyLocked() && (settled == nil || settled()))
		})
		if err != nil {
			return e.confirmationWaitError(check, err)
		}
		e.mu.Lock()
		sameGeneration := e.ledger.generation == generation
		e.mu.Unlock()
		if sameGeneration {
			return nil
		}
	}
	err := ctx.Err()
	if err == nil {
		err = e.ctx.Err()
	}
	if len(failures) == 0 {
		return err
	}
	var messages []string
	for scope, failure := range failures {
		messages = append(messages, fmt.Sprintf("%v: %v", scope, failure))
	}
	slices.Sort(messages)
	return fmt.Errorf("fresh Kubernetes read incomplete (%s): %w", strings.Join(messages, "; "), err)
}

func (e *ExecutionInventory) confirmationWaitError(check confirmation, err error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case !e.ledger.caughtUp(check):
		return fmt.Errorf("waiting for fresh watch observations: %w", err)
	case e.ledger.blocked():
		return fmt.Errorf("waiting for inventory lookups: %w", err)
	case e.discoveryDirty || e.discoveryBusy || len(e.ledger.discoveryErrors()) != 0:
		return fmt.Errorf("waiting for related-resource discovery: %w", err)
	default:
		return err
	}
}

func (e *ExecutionInventory) readyLocked() bool {
	return !e.discoveryDirty && !e.discoveryBusy && len(e.ledger.discoveryErrors()) == 0 && !e.ledger.blocked()
}

func (e *ExecutionInventory) Inventory() Inventory {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.inventoryLocked()
}

func (e *ExecutionInventory) inventoryLocked() Inventory {
	gaps := append(e.ledger.gaps(), e.discoveryGaps...)
	gaps = append(gaps, e.ledger.discoveryErrors()...)
	result := Inventory{}
	for key, record := range e.ledger.resources {
		if record.owned {
			result.History = append(result.History, cleanupRecord(record))
		} else if record.evidence.OriginUnknown {
			gaps = append(gaps, fmt.Sprintf("ownership unknown for %v", key))
		}
	}
	slices.Sort(gaps)
	result.Gaps = slices.Compact(gaps)
	slices.SortFunc(result.History, compareRecords)
	for _, record := range result.History {
		if record.Item.State != core.StateDeleted {
			result.Survivors = append(result.Survivors, record)
		}
	}
	return result
}

func cleanupRecord(record resourceRecord) Record {
	return Record{
		Item: cloneRecordItem(record.item), LastSeen: record.evidence.LastSeen,
		SkipCleanupWait:   strings.EqualFold(record.evidence.Labels[skipCleanupWaitLabel], "true"),
		CleanupWaitReason: record.evidence.Annotations[cleanupWaitReasonAnnotation],
	}
}

func (e *ExecutionInventory) hasBlockingSurvivorLocked() bool {
	for _, record := range e.ledger.resources {
		if record.owned && record.item.State != core.StateDeleted && cleanupRecord(record).blocksCleanupWait() {
			return true
		}
	}
	return false
}

func (e *ExecutionInventory) WaitClean(ctx context.Context) (inventory.CleanupResult, error) {
	var settled Inventory
	err := e.wait(ctx, func() bool { return e.readyLocked() && !e.hasBlockingSurvivorLocked() })
	confirming := err == nil
	if confirming {
		err = e.confirmBoundary(ctx, func() bool {
			if e.hasBlockingSurvivorLocked() {
				return false
			}
			settled = e.inventoryLocked()
			return true
		})
	}
	if err == nil {
		return settled.cleanupResult(), nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	inv := e.inventoryLocked()
	if e.ledger.blocked() {
		inv.Gaps = append(inv.Gaps, "inventory observations still pending")
	}
	if e.discoveryDirty || e.discoveryBusy {
		inv.Gaps = append(inv.Gaps, "related-resource discovery still pending")
	}
	if confirming {
		inv.Gaps = append(inv.Gaps, fmt.Sprintf("cleanup inventory confirmation incomplete: %v", err))
	}
	return inv.cleanupResult(), err
}
