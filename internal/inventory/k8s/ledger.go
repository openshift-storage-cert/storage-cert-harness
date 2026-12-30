package k8s

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

type resourceRecord struct {
	observation
	scope          K8sKey
	observed       bool
	owned          bool
	verified       bool
	discoveryError string
	discoveryGap   string
	// discoveryFailures counts consecutive failed discovery passes; at
	// discoveryFailureLimit the error promotes to discoveryGap.
	discoveryFailures int
}

// discoveryEvidence derives deletion from the ledger state.
func (r resourceRecord) discoveryEvidence() Evidence {
	evidence := r.evidence.DeepCopy()
	evidence.Deleted = r.item.State == core.StateDeleted
	return evidence
}

type lookup struct {
	registered bool
	pending    bool
	failure    string
	history    string
}

type executionLedger struct {
	resources   map[K8sKey]resourceRecord
	lookups     map[K8sKey]lookup
	collections map[K8sKey]bool
	// Derived indexes over resources and lookups, maintained by put, expect,
	// failLookup and status, so hot paths never scan the full record map.
	nsRoots         map[string][]K8sKey // namespace name -> Namespace-kind records
	byScope         map[K8sKey][]K8sKey // (GVK, namespace) -> records
	byName          map[K8sKey][]K8sKey // (GVK, namespace, name) -> records
	byNamespace     map[string][]K8sKey // namespace -> records
	ownedKeys       map[K8sKey]struct{} // currently owned records
	pending         map[K8sKey]struct{} // lookups pending or failed
	gapped          map[K8sKey]struct{} // lookups that ever recorded a history-lost gap
	discoveryFailed map[K8sKey]struct{} // records whose last discovery pass failed
}

func newExecutionLedger() executionLedger {
	return executionLedger{
		resources: make(map[K8sKey]resourceRecord), lookups: make(map[K8sKey]lookup),
		collections: make(map[K8sKey]bool),
		nsRoots:     make(map[string][]K8sKey), byScope: make(map[K8sKey][]K8sKey),
		byNamespace: make(map[string][]K8sKey), byName: make(map[K8sKey][]K8sKey),
		ownedKeys: make(map[K8sKey]struct{}), pending: make(map[K8sKey]struct{}),
		gapped: make(map[K8sKey]struct{}), discoveryFailed: make(map[K8sKey]struct{}),
	}
}

// put stores a record and refreshes the derived indexes; always call it
// instead of writing resources directly.
func (l *executionLedger) put(key K8sKey, record resourceRecord) {
	if _, exists := l.resources[key]; !exists {
		scope := K8sKey{GVK: key.GVK, Namespace: key.Namespace}
		l.byScope[scope] = append(l.byScope[scope], key)
		l.byName[K8sKey{GVK: key.GVK, Namespace: key.Namespace, Name: key.Name}] =
			append(l.byName[K8sKey{GVK: key.GVK, Namespace: key.Namespace, Name: key.Name}], key)
		l.byNamespace[key.Namespace] = append(l.byNamespace[key.Namespace], key)
		if key.GVK == namespaceKind {
			l.nsRoots[key.Name] = append(l.nsRoots[key.Name], key)
		}
	}
	if record.owned {
		l.ownedKeys[key] = struct{}{}
	} else {
		delete(l.ownedKeys, key)
	}
	if record.discoveryError != "" {
		l.discoveryFailed[key] = struct{}{}
	} else {
		delete(l.discoveryFailed, key)
	}
	l.resources[key] = record
}

func (l *executionLedger) expect(key K8sKey) {
	l.lookups[key] = lookup{registered: true, pending: true}
	l.pending[key] = struct{}{}
}

func (l *executionLedger) failLookup(key K8sKey, message string) {
	l.lookups[key] = lookup{failure: message}
	l.pending[key] = struct{}{}
}

func (l *executionLedger) track(ctx context.Context, tracker ExecutionTracker, key K8sKey) error {
	collection := K8sKey{GVK: key.GVK, Namespace: key.Namespace}
	if l.lookups[key].registered || (l.collections[collection] && (key.UID == "" || l.resources[key].observed)) {
		return nil
	}
	l.expect(key)
	if err := tracker.TrackObject(ctx, key); err != nil {
		l.failLookup(key, err.Error())
		return err
	}
	return nil
}

func (l *executionLedger) status(event core.Event[K8sKey]) {
	state := l.lookups[event.Key]
	switch event.Type {
	case core.EventLookupDone:
		state.pending = false
		state.failure = ""
	case core.EventGap:
		state.pending = true
		state.failure = event.Diagnostic
		if event.HistoryLost && state.history == "" {
			state.history = event.Diagnostic
		}
	}
	l.lookups[event.Key] = state
	if state.history != "" {
		l.gapped[event.Key] = struct{}{}
	}
	if state.pending || state.failure != "" {
		l.pending[event.Key] = struct{}{}
	} else {
		delete(l.pending, event.Key)
	}
}

func (l *executionLedger) blocked() bool {
	for key := range l.pending {
		if !l.redundantLookup(key) {
			return true
		}
	}
	return false
}

func (l *executionLedger) redundantLookup(key K8sKey) bool {
	collection := K8sKey{GVK: key.GVK, Namespace: key.Namespace}
	return key.Name != "" && l.collections[collection] && (key.UID == "" || l.resources[key].observed)
}

func (l *executionLedger) gaps() []string {
	var gaps []string
	emit := func(key K8sKey) {
		state := l.lookups[key]
		if state.failure != "" && !l.redundantLookup(key) {
			gaps = append(gaps, state.failure)
		}
		if state.history != "" && (state.history != state.failure || l.redundantLookup(key)) {
			gaps = append(gaps, state.history)
		}
	}
	for key := range l.pending {
		emit(key)
	}
	for key := range l.gapped {
		if _, also := l.pending[key]; !also {
			emit(key)
		}
	}
	return gaps
}

func (l *executionLedger) observe(event Observation) bool {
	key := event.Item.Key
	previous := l.resources[key]
	if previous.item.State == core.StateDeleted || olderVersion(event.ResourceVersion, previous.resourceVersion) {
		return false
	}
	scope := event.Scope
	collection := K8sKey{GVK: key.GVK, Namespace: key.Namespace}
	if l.collections[collection] {
		if scope != collection && (previous.observed || event.Type != core.EventDelete) {
			return false
		}
	}
	// One stream per kind writes each record, so scope is bookkeeping, not
	// identity: a registered key changing (e.g. a second generation of the
	// same name registering its own UID) is a legitimate transition, and the
	// resourceVersion guard already drops stale events. Rejecting on scope
	// mismatch would strand replaced generations as phantom survivors.

	evidence := event.Evidence
	evidence.Baseline = previous.evidence.Baseline || evidence.Baseline
	evidence.OriginUnknown = previous.evidence.OriginUnknown || (!previous.observed && evidence.OriginUnknown)
	evidence.LastSeen = time.Now()
	item := event.Item
	if event.Type == core.EventDelete {
		item.State = core.StateDeleted
		if previous.observed {
			evidence = previous.evidence
			evidence.LastSeen = time.Now()
		}
	}
	changed := !previous.observed || previous.resourceVersion != event.ResourceVersion || previous.item.State != item.State
	previous.observation = observation{item: item, evidence: evidence, resourceVersion: event.ResourceVersion}
	previous.observed = true
	previous.scope = scope
	l.put(key, previous)
	return changed
}

func (l *executionLedger) covers(record resourceRecord, scope K8sKey) bool {
	key := record.item.Key
	if key.GVK != scope.GVK || key.Namespace != scope.Namespace {
		return false
	}
	if scope.Name == "" {
		return l.collections[scope]
	}
	collection := K8sKey{GVK: key.GVK, Namespace: key.Namespace}
	return !l.collections[collection] && record.scope == scope
}

func (l *executionLedger) verify(key K8sKey) {
	record := l.resources[key]
	if record.item.Key == (K8sKey{}) {
		record.item.Key = key
	}
	record.verified = true
	l.put(key, record)
}

// discoveryKeys returns owned records in a stable order so discovery passes
// are reproducible across runs. Targets already confirmed deleted are
// skipped: the liveness re-GET must not poll corpses.
func (l *executionLedger) discoveryKeys() []K8sKey {
	keys := make([]K8sKey, 0, len(l.ownedKeys))
	for key := range l.ownedKeys {
		if l.resources[key].item.State == core.StateDeleted && !l.collections[K8sKey{GVK: key.GVK, Namespace: key.Namespace}] {
			continue // terminal target confirmed gone; no stream will revive it
		}
		keys = append(keys, key)
	}
	slices.SortFunc(keys, compareKeys)
	return keys
}

func compareKeys(a, b K8sKey) int {
	if c := strings.Compare(a.GVK.String(), b.GVK.String()); c != 0 {
		return c
	}
	if c := strings.Compare(a.Namespace, b.Namespace); c != 0 {
		return c
	}
	if c := strings.Compare(a.Name, b.Name); c != 0 {
		return c
	}
	return strings.Compare(string(a.UID), string(b.UID))
}

// gap; those keys keep retrying on the discovery cadence so a later
// resolution clears the gap.
func (l *executionLedger) hasDiscoveryGaps() bool {
	for _, record := range l.resources {
		if record.discoveryGap != "" {
			return true
		}
	}
	return false
}

func (l *executionLedger) discoveryErrors() []string {
	var failures []string
	for key := range l.discoveryFailed {
		failures = append(failures, l.resources[key].discoveryError)
	}
	return failures
}

func cloneRecordItem(item core.Item[K8sKey]) core.Item[K8sKey] {
	item.Diagnostics = slices.Clone(item.Diagnostics)
	if item.DeletionTimestamp != nil {
		at := *item.DeletionTimestamp
		item.DeletionTimestamp = &at
	}
	return item
}
