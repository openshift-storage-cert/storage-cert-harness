package k8s

import (
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

type resourceRecord struct {
	observation
	scope    K8sKey
	observed bool
}

// discoveryEvidence derives deletion from the ledger state for Korrel8r.
func (r resourceRecord) discoveryEvidence() Evidence {
	evidence := r.evidence.DeepCopy()
	evidence.Deleted = r.item.State == core.StateDeleted
	return evidence
}

type executionLedger struct {
	resources   map[K8sKey]resourceRecord
	collections map[K8sKey]bool
}

func newExecutionLedger() executionLedger {
	return executionLedger{
		resources:   make(map[K8sKey]resourceRecord),
		collections: make(map[K8sKey]bool),
	}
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
