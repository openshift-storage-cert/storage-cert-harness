package k8s

import (
	"context"
	"errors"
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

// startupSyncTimeout bounds the readiness gate: a kind whose API never
// becomes listable fails the attempt with a clear error instead of hanging.
var startupSyncTimeout = 5 * time.Minute

type DiscoveryFactory interface {
	Projector() RelationshipProjector
	Brain(EvidenceReader, ObjectReader) BrainFactory
}

type BrainFactory interface {
	Pass() core.Brain[K8sKey]
}

type ExecutionInventory struct {
	id      string
	label   string
	ctx     context.Context
	cancel  context.CancelFunc
	tracker ExecutionTracker
	ledger  executionLedger
	brain   BrainFactory
	workers sync.WaitGroup

	mu             sync.Mutex
	initial        map[K8sKey]struct{}
	workload       map[string]struct{}
	discoveryGaps  []string
	discoveryDirty bool
	discoveryBusy  bool
	changed        chan struct{}
}

func BeginExecution(ctx context.Context, tracker Tracker, id string, names []string, discovery DiscoveryFactory, label string, available ...WorkloadDiscovery) (*ExecutionInventory, error) {
	if id == "" || len(names) == 0 || nilImplementation(tracker) || nilImplementation(discovery) {
		return nil, fmt.Errorf("execution requires inventory tracking, discovery, and workload namespaces")
	}
	ctx, cancel := context.WithCancel(ctx)
	e := &ExecutionInventory{
		id: id, label: label, ctx: ctx, cancel: cancel, tracker: tracker,
		ledger: newExecutionLedger(), initial: map[K8sKey]struct{}{},
		workload: map[string]struct{}{}, changed: make(chan struct{}),
	}
	brain := discovery.Brain(e, tracker)
	if nilImplementation(brain) {
		cancel()
		return nil, fmt.Errorf("discovery factory returned no inventory brain")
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
	// Pre-register the cluster-scoped foreign-key streams (PV, VolumeAtta-
	// chment, VolumeSnapshotContent) so discovery evidence exists before
	// any scope needs it; their kind-level sync joins the readiness gate.
	if registrar, ok := tracker.(interface {
		preRegisterKinds() []schema.GroupVersionKind
	}); ok {
		for _, gvk := range registrar.preRegisterKinds() {
			e.initial[K8sKey{GVK: gvk}] = struct{}{}
		}
	}
	events, err := e.tracker.Start(ctx)
	if err != nil {
		cancel()
		return nil, err
	}
	e.workers.Go(func() { e.consume(events) })
	e.workers.Go(e.discover)
	startupCtx, cancelStartup := context.WithTimeout(ctx, startupSyncTimeout)
	defer cancelStartup()
	if err := e.wait(startupCtx, func() bool { return len(e.initial) == 0 }); err != nil {
		// Capture before Close: closing cancels the tracker context, which
		// tears down the stream map the diagnostics read.
		outerErr := ctx.Err()
		var diagnostics []string
		if diagnoser, ok := tracker.(interface{ startupDiagnostics() []string }); ok {
			diagnostics = diagnoser.startupDiagnostics()
		}
		e.Close()
		if errors.Is(startupCtx.Err(), context.DeadlineExceeded) && outerErr == nil {
			e.mu.Lock()
			pending := make([]K8sKey, 0, len(e.initial))
			for key := range e.initial {
				pending = append(pending, key)
			}
			e.mu.Unlock()
			slices.SortFunc(pending, compareKeys)
			scopes := make([]string, 0, len(pending))
			for _, key := range pending {
				if len(scopes) == 10 {
					scopes = append(scopes, fmt.Sprintf("and %d more", len(pending)-10))
					break
				}
				scopes = append(scopes, key.GVK.Kind+"/"+key.Namespace+"/"+key.Name)
			}
			detail := fmt.Sprintf("inventory startup did not complete within %s; pending scopes: %s", startupSyncTimeout, strings.Join(scopes, ", "))
			if len(diagnostics) > 0 {
				detail = fmt.Sprintf("%s; failing kinds: %s", detail, strings.Join(diagnostics, "; "))
			}
			return nil, fmt.Errorf("%s", detail)
		}
		return nil, err
	}
	return e, nil
}

func nilImplementation(value any) bool {
	rv := reflect.ValueOf(value)
	return !rv.IsValid() || (rv.Kind() == reflect.Pointer && rv.IsNil())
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
		e.ledger.failLookup(key, err.Error())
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
		case event.Type == core.EventLookupDone:
			// Only a successful sync satisfies startup readiness; gaps keep
			// lookups pending but never open the gate.
			delete(e.initial, event.Key)
			e.ledger.status(event.Event)
		case event.Type == core.EventGap:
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
	if scope.Name == "" {
		e.ledger.collections[scope] = true
	}
	present := make(map[K8sKey]struct{}, len(event.list.items))
	for _, item := range event.list.items {
		present[item.item.Key] = struct{}{}
		e.observe(resourceEvent(scope, core.EventUpsert, item))
	}
	// Named snapshots reconcile only the records sharing their name; the
	// (GVK, namespace) index would scan every record of the kind per list.
	var candidates []K8sKey
	if scope.Name == "" {
		candidates = e.ledger.byScope[K8sKey{GVK: scope.GVK, Namespace: scope.Namespace}]
	} else {
		candidates = e.ledger.byName[K8sKey{GVK: scope.GVK, Namespace: scope.Namespace, Name: scope.Name}]
	}
	for _, key := range candidates {
		record := e.ledger.resources[key]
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
		if key.GVK == namespaceKind && e.labelled(record.evidence) {
			e.reconcileNamespace(key.Name)
		}
		return
	}
	if !record.owned && e.owns(key, record) {
		record.owned = true
		e.ledger.put(key, record)
	}
	if record.owned || key.GVK != namespaceKind {
		e.discoveryDirty = true
	}
	if key.GVK == namespaceKind && record.owned {
		e.reconcileNamespace(key.Name)
	}
}

func (e *ExecutionInventory) owns(key K8sKey, record resourceRecord) bool {
	if record.evidence.Baseline {
		return false
	}
	// Verified targets are owned regardless of stream observation: the GET
	// that verified them IS the observation. Cluster-scoped targets without
	// streams are always verified-but-unobserved.
	if record.verified {
		return true
	}
	if !record.observed {
		return false
	}
	if e.labelled(record.evidence) {
		return true
	}
	if key.Namespace == "" || record.evidence.OriginUnknown {
		return false
	}
	if _, workload := e.workload[key.Namespace]; !workload {
		return false
	}
	var latest resourceRecord
	for _, root := range e.ledger.nsRoots[key.Namespace] {
		namespace := e.ledger.resources[root]
		if !namespace.observed {
			continue
		}
		deleted := namespace.item.State == core.StateDeleted
		latestDeleted := latest.item.State == core.StateDeleted
		if !latest.observed || (!deleted && latestDeleted) ||
			(deleted == latestDeleted && namespace.evidence.LastSeen.After(latest.evidence.LastSeen)) {
			latest = namespace
		}
	}
	return latest.owned || (latest.observed && e.labelled(latest.evidence))
}

func (e *ExecutionInventory) labelled(evidence Evidence) bool {
	values := evidence.Labels
	return values[kube.ExecutionLabel] == e.id || (e.label != "" && values[e.label] == e.id)
}

// reconcileNamespace re-attempts attribution for one namespace's records
// after its Namespace root changed; only that namespace can flip.
func (e *ExecutionInventory) reconcileNamespace(name string) {
	for _, key := range e.ledger.byNamespace[name] {
		record := e.ledger.resources[key]
		if !record.owned && e.owns(key, record) {
			record.owned = true
			e.ledger.put(key, record)
			e.discoveryDirty = true
		}
	}
}

func (e *ExecutionInventory) reconcileOwnership() {
	for key, record := range e.ledger.resources {
		if !record.owned && e.owns(key, record) {
			record.owned = true
			e.ledger.put(key, record)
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

// FindEvidence returns discovery evidence for a kind; an empty name matches
// every observed record of that kind and namespace.
func (e *ExecutionInventory) FindEvidence(gvk schema.GroupVersionKind, namespace, name string) []Evidence {
	e.mu.Lock()
	defer e.mu.Unlock()
	var matches []Evidence
	for _, key := range e.ledger.byScope[K8sKey{GVK: gvk, Namespace: namespace}] {
		record := e.ledger.resources[key]
		if (name == "" || key.Name == name) && record.observed {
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
		if record.discoveryGap != "" {
			gaps = append(gaps, fmt.Sprintf("unresolved discovery for %v: %s", key, record.discoveryGap))
		}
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
	for key := range e.ledger.ownedKeys {
		record := e.ledger.resources[key]
		if record.item.State == core.StateDeleted {
			continue
		}
		// Mirrors cleanupRecord(record).blocksCleanupWait() without cloning.
		if !strings.EqualFold(record.evidence.Labels[skipCleanupWaitLabel], "true") {
			return true
		}
	}
	return false
}

func (e *ExecutionInventory) WaitClean(ctx context.Context) (inventory.CleanupResult, error) {
	var settled Inventory
	err := e.wait(ctx, func() bool {
		if !e.readyLocked() || e.hasBlockingSurvivorLocked() {
			return false
		}
		settled = e.inventoryLocked()
		return true
	})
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
	return inv.cleanupResult(), err
}
