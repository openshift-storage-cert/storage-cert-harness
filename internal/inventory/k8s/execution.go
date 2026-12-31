package k8s

import (
	"context"
	"fmt"
	"log/slog"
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
var startupSyncTimeout = 5 * time.Minute

const (
	eventBufferSize      = 4096
	lifecycleWorkerCount = 4
)

type DiscoveryFactory interface {
	Projector() RelationshipProjector
	Brain(EvidenceReader, ObjectReader) BrainFactory
	WatchRules() map[schema.GroupVersionKind]ParentReference
}

type BrainFactory interface {
	// Supports reports whether the resolver handles this kind without I/O or mutable pass state.
	Supports(schema.GroupVersionKind) bool
	Pass() DiscoveryPass
}

type DiscoveryPass interface {
	// Related returns verified evidence even when some relationships could not be resolved.
	Related(context.Context, K8sKey) (DiscoveryResult, error)
}

type DiscoveryResult struct {
	// Source carries relationship evidence that stays valid for the lifetime of the source UID.
	Source  *DiscoveryObject
	Targets []*DiscoveryObject
}

type ExecutionInventory struct {
	ctx           context.Context
	cancel        context.CancelFunc
	id            string
	tracker       *K8sTracker
	logger        *slog.Logger
	inbox         chan func(*executionLoop)
	discoveryJobs chan inventoryJob
	lifecycleJobs chan inventoryJob
	snapshotJobs  chan inventoryJob
	relatedEvents chan relatedEvent
	workers       sync.WaitGroup

	lossMu sync.Mutex
	losses map[scopeLoss]struct{}
}

type scopeLoss struct {
	scope     K8sKey
	reason    string
	watchOnly bool
}

type executionLoop struct {
	*ExecutionInventory
	label             string
	cutoff            time.Time
	workload          map[string]bool
	scopes            map[K8sKey]bool
	named             map[K8sKey]bool
	ledger            executionLedger
	supportsDiscovery func(schema.GroupVersionKind) bool

	discoveryQueue      []jobKey
	lifecycleQueue      []jobKey
	snapshotQueue       []jobKey
	outstanding         map[jobKey]bool
	failures            map[jobKey]jobFailure
	gaps                map[string]struct{}
	recovery            map[K8sKey]bool
	pass                uint64
	reconcileDue        bool
	passPending         map[jobKey]bool
	pendingRelated      map[K8sKey]map[K8sKey]relatedEvent
	pendingRelatedCount int

	cleaning bool
	fences   map[schema.GroupVersionKind]scopeSnapshot
	covered  map[K8sKey]bool
}

func beginExecution(ctx context.Context, tracker *K8sTracker, id string, names []string, discovery DiscoveryFactory, label string, workloads WorkloadDiscovery, logger *slog.Logger) (*ExecutionInventory, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if id == "" || len(names) == 0 || slices.Contains(names, "") {
		return nil, fmt.Errorf("execution requires an ID and workload namespaces")
	}

	ctx, cancel := context.WithCancel(ctx)
	e := &ExecutionInventory{
		ctx: ctx, cancel: cancel, id: id, tracker: tracker, logger: loggerOrDefault(logger),
		inbox: make(chan func(*executionLoop), eventBufferSize), discoveryJobs: make(chan inventoryJob),
		lifecycleJobs: make(chan inventoryJob), snapshotJobs: make(chan inventoryJob),
		relatedEvents: make(chan relatedEvent, eventBufferSize),
		losses:        make(map[scopeLoss]struct{}),
	}
	brain := discovery.Brain(e, tracker)
	if nilImplementation(brain) {
		cancel()
		return nil, fmt.Errorf("discovery factory returned no inventory brain")
	}
	loop := &executionLoop{
		ExecutionInventory: e, label: label, supportsDiscovery: brain.Supports,
		workload: make(map[string]bool), scopes: make(map[K8sKey]bool), named: make(map[K8sKey]bool),
		ledger: newExecutionLedger(), outstanding: make(map[jobKey]bool), failures: make(map[jobKey]jobFailure),
		gaps: make(map[string]struct{}), recovery: make(map[K8sKey]bool), passPending: make(map[jobKey]bool),
		fences: make(map[schema.GroupVersionKind]scopeSnapshot), covered: make(map[K8sKey]bool),
		pendingRelated: make(map[K8sKey]map[K8sKey]relatedEvent),
	}
	for _, gap := range workloads.Gaps {
		loop.gaps[gap] = struct{}{}
	}
	var scopes []K8sKey
	for _, name := range names {
		if loop.workload[name] {
			continue
		}
		loop.workload[name] = true
		scopes = append(scopes, K8sKey{GVK: namespaceKind, Name: name})
		for _, kind := range workloads.Kinds {
			scopes = append(scopes, K8sKey{GVK: kind, Namespace: name})
		}
	}
	for _, scope := range scopes {
		loop.scopes[scope] = true
	}
	loop.cutoff = time.Now().Truncate(time.Second)
	tracker.register(e, scopes...)
	e.workers.Go(func() { loop.run(reconcileInterval) })
	e.workers.Go(func() { e.workDiscovery(brain) })
	e.workers.Go(func() { e.workReads(e.snapshotJobs, e.snapshotJob) })
	for range lifecycleWorkerCount {
		e.workers.Go(func() { e.workReads(e.lifecycleJobs, e.readJob) })
	}
	return e, nil
}

func (e *ExecutionInventory) Close() {
	e.cancel()
	e.workers.Wait()
	e.tracker.unregister(e)
}

func nilImplementation(value any) bool {
	rv := reflect.ValueOf(value)
	return !rv.IsValid() || (rv.Kind() == reflect.Pointer && rv.IsNil())
}

func loggerOrDefault(logger *slog.Logger) *slog.Logger {
	if logger == nil {
		return slog.Default()
	}
	return logger
}

func (e *ExecutionInventory) submit(ctx context.Context, command func(*executionLoop)) bool {
	select {
	case <-ctx.Done():
		return false
	case <-e.ctx.Done():
		return false
	case e.inbox <- command:
		return true
	}
}

func request[T any](e *ExecutionInventory, ctx context.Context, command func(*executionLoop) T) (T, bool) {
	reply := make(chan T, 1)
	if e.submit(ctx, func(loop *executionLoop) { reply <- command(loop) }) {
		select {
		case result := <-reply:
			return result, true
		case <-ctx.Done():
		case <-e.ctx.Done():
		}
	}
	var empty T
	return empty, false
}

func (e *ExecutionInventory) deliver(item observation, scope K8sKey) {
	select {
	case <-e.ctx.Done():
	case e.inbox <- func(loop *executionLoop) { loop.observe(item, false) }:
	default:
		e.coverageLoss(scope, "inventory inbox overflow")
	}
}

func (e *ExecutionInventory) coverageLoss(scope K8sKey, reason string) {
	e.recordLoss(scopeLoss{scope: scope, reason: reason})
}

func (e *ExecutionInventory) recordLoss(loss scopeLoss) {
	e.lossMu.Lock()
	e.losses[loss] = struct{}{}
	e.lossMu.Unlock()
	select {
	case e.inbox <- func(*executionLoop) {}:
	default:
	}
}

func (l *executionLoop) takeLosses() {
	l.lossMu.Lock()
	if len(l.losses) == 0 {
		l.lossMu.Unlock()
		return
	}
	losses := l.losses
	l.losses = make(map[scopeLoss]struct{})
	l.lossMu.Unlock()
	for loss := range losses {
		l.gaps[fmt.Sprintf("%s for %s", loss.reason, describeKey(loss.scope))] = struct{}{}
		if loss.watchOnly {
			continue
		}
		l.recovery[loss.scope] = true
		l.enqueue(jobKey{kind: jobRecovery, key: K8sKey{GVK: loss.scope.GVK}})
	}
}

func (e *ExecutionInventory) TrackNamed(resource core.Resource) error {
	if resource.Source != "kubernetes" || resource.Name == "" || resource.UID != "" {
		return fmt.Errorf("named inventory tracking requires a Kubernetes name without a UID")
	}
	return e.register(resourceKey(resource))
}

func (e *ExecutionInventory) WatchCollection(resource core.Resource) error {
	if resource.Source != "kubernetes" || resource.Namespace == "" || resource.Name != "" || resource.UID != "" {
		return fmt.Errorf("collection tracking requires a Kubernetes namespace and kind")
	}
	return e.register(resourceKey(resource))
}

func (e *ExecutionInventory) register(key K8sKey) error {
	stream := e.tracker.streams[key.GVK]
	if key.Name == "" && (stream == nil || !stream.namespaced) {
		return fmt.Errorf("inventory has no collection watch for %s", key.GVK)
	}
	if _, err := e.tracker.resource(key); err != nil {
		return err
	}
	_, ok := request(e, e.ctx, func(l *executionLoop) struct{} {
		if stream == nil {
			if !l.named[key] {
				l.named[key] = true
				l.enqueue(jobKey{kind: jobNamed, key: key})
			}
		} else if !l.scopes[key] && !l.scopes[key.collection()] {
			l.scopes[key] = true
			e.tracker.register(e, key)
			l.enqueue(jobKey{kind: jobCatchup, key: key})
			if l.cleaning {
				l.enqueue(jobKey{kind: jobCoverage, key: K8sKey{GVK: key.GVK}})
			}
		}
		return struct{}{}
	})
	if !ok {
		return e.ctx.Err()
	}
	return nil
}

func resourceKey(resource core.Resource) K8sKey {
	return K8sKey{GVK: schema.FromAPIVersionAndKind(resource.APIVersion, resource.Kind), Namespace: resource.Namespace, Name: resource.Name, UID: types.UID(resource.UID)}
}

func describeKey(key K8sKey) string {
	return strings.Trim(strings.Join([]string{key.GVK.Kind, key.Namespace, key.Name, string(key.UID)}, "/"), "/")
}

// ownership decides whether an observation belongs to this execution: a verified
// relationship target, a workload-namespace member, or an execution-labelled object.
func (l *executionLoop) ownership(key K8sKey, item observation, verified bool) (candidate, owned bool) {
	namespace := key.Namespace
	if key.GVK == namespaceKind {
		namespace = key.Name
	}
	declared := l.workload[namespace]
	labelled := item.evidence.Labels[kube.ExecutionLabel] == l.id || (l.label != "" && item.evidence.Labels[l.label] == l.id)
	candidate = declared || labelled
	owned = verified || (candidate && !item.created.IsZero() && !item.created.Before(l.cutoff))
	return
}

func (l *executionLoop) observe(item observation, verified bool) {
	key := item.item.Key
	record, exists := l.ledger.resources[key]
	if exists && olderVersion(item.resourceVersion, record.resourceVersion) {
		return
	}
	if exists && !record.created.IsZero() {
		item.created = record.created
	}
	wasOwned := record.owned
	if !record.owned {
		candidate, owned := l.ownership(key, item, verified)
		if item.created.IsZero() && candidate && !verified {
			l.gaps[fmt.Sprintf("missing creation timestamp for %s", describeKey(key))] = struct{}{}
		}
		record.owned = owned
	}
	if exists && record.item.State == core.StateDeleted {
		if record.owned && !wasOwned {
			record.revision++
			l.ledger.put(record)
			l.retryRelated(key)
			l.scheduleDiscovery(record)
		}
		return
	}

	if key.GVK.Kind == "Pod" && item.evidence.Relationship == nil {
		item.evidence.Relationship = record.evidence.Relationship
	}
	if item.item.State == core.StateDeleted && exists && record.evidence.Relationship != nil && !hasRelationship(item.evidence.Relationship) {
		item.evidence.Relationship = record.evidence.Relationship
	}
	labels := make(map[string]string)
	for _, name := range []string{kube.ExecutionLabel, l.label, skipCleanupWaitLabel} {
		if value := item.evidence.Labels[name]; value != "" {
			labels[name] = value
		}
	}
	item.evidence.Labels = labels
	item.evidence.LastSeen = time.Now()
	changed := !exists || !reflect.DeepEqual(item.evidence.Relationship, record.evidence.Relationship)
	deleted := item.item.State == core.StateDeleted
	podModified := key.GVK.Kind == "Pod" && item.resourceVersion != record.resourceVersion
	if changed || (record.owned && !wasOwned) {
		record.revision++
	}
	record.observation = item
	l.ledger.put(record)
	if !exists || (record.owned && !wasOwned) {
		l.retryRelated(key)
	}

	if record.owned && (!wasOwned || changed || deleted || podModified) {
		l.scheduleDiscovery(record)
		if changed && key.GVK.Kind == "PersistentVolumeClaim" {
			pods := K8sKey{GVK: schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, Namespace: key.Namespace}
			for _, pod := range l.ledger.keys(pods) {
				if source := l.ledger.resources[pod]; source.owned {
					l.scheduleDiscovery(source)
				}
			}
		}
	}
	if l.cleaning && record.owned && !wasOwned {
		l.scheduleLifecycle(record)
	}
}

func (l *executionLoop) scheduleDiscovery(record resourceRecord) {
	key := record.item.Key
	if l.supportsDiscovery(key.GVK) {
		l.enqueue(jobKey{kind: jobDiscover, key: key})
	}
}

func (l *executionLoop) scheduleLifecycle(record resourceRecord) {
	key := record.item.Key
	if record.item.State != core.StateDeleted && !l.scopes[key.collection()] && !l.scopes[key.nameKey()] {
		l.enqueue(jobKey{kind: jobLifecycle, key: key})
	}
}

func (e *ExecutionInventory) Evidence(key K8sKey) (Evidence, bool) {
	type answer struct {
		evidence Evidence
		found    bool
	}
	result, _ := request(e, e.ctx, func(l *executionLoop) answer {
		record, found := l.ledger.resources[key]
		return answer{record.discoveryEvidence(), found}
	})
	return result.evidence, result.found
}

func (e *ExecutionInventory) FindEvidence(kind schema.GroupVersionKind, namespace, name string) []Evidence {
	result, _ := request(e, e.ctx, func(l *executionLoop) []Evidence {
		var matches []Evidence
		for _, key := range l.ledger.keys(K8sKey{GVK: kind, Namespace: namespace, Name: name}) {
			matches = append(matches, l.ledger.resources[key].discoveryEvidence())
		}
		return matches
	})
	return result
}

func (e *ExecutionInventory) Inventory() Inventory {
	result, _ := request(e, e.ctx, (*executionLoop).copyInventory)
	result.sortAndCollectSurvivors()
	return result
}

func (l *executionLoop) copyInventory() Inventory {
	result := Inventory{}
	for gap := range l.gaps {
		result.Gaps = append(result.Gaps, gap)
	}
	for job, failure := range l.failures {
		result.Gaps = append(result.Gaps, fmt.Sprintf("%s for %s: %s", job.kind, describeKey(job.key), failure.message))
	}
	for _, record := range l.ledger.resources {
		if record.owned {
			result.History = append(result.History, Record{
				Item: cloneRecordItem(record.item), LastSeen: record.evidence.LastSeen,
				SkipCleanupWait:   strings.EqualFold(record.evidence.Labels[skipCleanupWaitLabel], "true"),
				CleanupWaitReason: record.evidence.Annotations[cleanupWaitReasonAnnotation],
			})
		}
	}
	return result
}

func (l *executionLoop) cleanupResult(expired bool) inventory.CleanupResult {
	snapshot := l.copyInventory()
	snapshot.sortAndCollectSurvivors()
	if expired {
		// A current LIST can establish absence even when historical coverage is unresolved.
		absent := make(map[K8sKey]bool)
		for _, fence := range l.fences {
			for key := range l.confirmedAbsence(fence) {
				absent[key] = true
			}
		}
		snapshot.Survivors = slices.DeleteFunc(snapshot.Survivors, func(record Record) bool { return absent[record.Item.Key] })
		if !l.coverageComplete() {
			snapshot.Gaps = append(snapshot.Gaps, "watch progress could not be confirmed through the cleanup snapshot")
		}
		if len(l.outstanding) != 0 {
			snapshot.Gaps = append(snapshot.Gaps, "inventory verification still pending")
		}
	}
	return snapshot.cleanupResult()
}

func (e *ExecutionInventory) WaitClean(ctx context.Context) (inventory.CleanupResult, error) {
	if !e.submit(e.ctx, (*executionLoop).startCleanup) {
		return inventory.CleanupResult{}, e.ctx.Err()
	}
	type status struct {
		result inventory.CleanupResult
		done   bool
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		expired := ctx.Err() != nil
		state, ok := request(e, e.ctx, func(l *executionLoop) status {
			if !expired && !l.settled() {
				return status{}
			}
			return status{l.cleanupResult(expired), true}
		})
		if !ok {
			return inventory.CleanupResult{}, e.ctx.Err()
		}
		if state.done {
			e.logger.Debug("cleanup gate finished", "attempt", e.id, "expired", expired,
				"not_deleted", len(state.result.NotDeleted), "excluded", len(state.result.ExcludedFromWait),
				"gaps", state.result.Gaps)
			if ctx.Err() == context.Canceled || (expired && len(state.result.NotDeleted) != 0) {
				return state.result, ctx.Err()
			}
			return state.result, nil
		}
		select {
		case <-ctx.Done():
		case <-e.ctx.Done():
			return inventory.CleanupResult{}, e.ctx.Err()
		case <-ticker.C:
		}
	}
}
