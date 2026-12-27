package k8s

import (
	"context"
	"slices"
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
}

// discoveryEvidence derives deletion from the ledger state for Korrel8r.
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
	generation  uint64
}

func newExecutionLedger() executionLedger {
	return executionLedger{
		resources: make(map[K8sKey]resourceRecord), lookups: make(map[K8sKey]lookup),
		collections: make(map[K8sKey]bool),
	}
}

func (l *executionLedger) expect(key K8sKey) {
	l.lookups[key] = lookup{registered: true, pending: true}
	l.generation++
}

func (l *executionLedger) track(ctx context.Context, tracker ExecutionTracker, key K8sKey) error {
	collection := K8sKey{GVK: key.GVK, Namespace: key.Namespace}
	if l.lookups[key].registered || (l.collections[collection] && (key.UID == "" || l.resources[key].observed)) {
		return nil
	}
	l.expect(key)
	if err := tracker.TrackObject(ctx, key); err != nil {
		l.lookups[key] = lookup{failure: err.Error()}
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
}

func (l *executionLedger) blocked() bool {
	for key, state := range l.lookups {
		if l.redundantLookup(key) {
			continue
		}
		if state.pending || state.failure != "" {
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
	for key, state := range l.lookups {
		if state.failure != "" && !l.redundantLookup(key) {
			gaps = append(gaps, state.failure)
		}
		if state.history != "" && (state.history != state.failure || l.redundantLookup(key)) {
			gaps = append(gaps, state.history)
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
	} else if previous.observed && previous.scope != scope {
		return false
	}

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
	l.resources[key] = previous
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

func (l *executionLedger) caughtUp(check confirmation) bool {
	for key, expected := range check.versions {
		record := l.resources[key]
		if !record.observed {
			return false
		}
		if record.item.State == core.StateDeleted {
			continue
		}
		rv := record.resourceVersion
		if rv != expected && !olderVersion(expected, rv) {
			return false
		}
	}
	return true
}

func (l *executionLedger) verify(key K8sKey) {
	record := l.resources[key]
	record.verified = true
	l.resources[key] = record
}

func (l *executionLedger) discoveryKeys() []K8sKey {
	var keys []K8sKey
	for key, record := range l.resources {
		if record.owned {
			keys = append(keys, key)
		}
	}
	return keys
}

func (l *executionLedger) discoveryErrors() []string {
	var failures []string
	for _, record := range l.resources {
		if record.discoveryError != "" {
			failures = append(failures, record.discoveryError)
		}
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
