package k8s

import (
	"slices"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

type resourceRecord struct {
	observation
	owned      bool
	revision   uint64
	discovered discoveryStamp
}

// discoveryStamp captures the record state a discovery pass last fully resolved;
// only Pods track resourceVersion because their spec is lazily fetched.
type discoveryStamp struct {
	revision uint64
	version  string
	deleted  bool
}

// matches reports whether re-running discovery on the record cannot produce new targets.
func (s discoveryStamp) matches(record resourceRecord) bool {
	return s == fingerprintOf(record)
}

// fingerprintOf captures the record state discovery results depend on.
func fingerprintOf(record resourceRecord) discoveryStamp {
	stamp := discoveryStamp{revision: record.revision, deleted: record.item.State == core.StateDeleted}
	if record.item.Key.GVK.Kind == "Pod" {
		stamp.version = record.resourceVersion
	}
	return stamp
}

func (r resourceRecord) discoveryEvidence() Evidence {
	evidence := r.evidence.DeepCopy()
	evidence.Deleted = r.item.State == core.StateDeleted
	evidence.Excluded = !r.owned
	return evidence
}

type executionLedger struct {
	resources map[K8sKey]resourceRecord
	byName    map[K8sKey][]K8sKey
	byScope   map[K8sKey][]K8sKey
}

func newExecutionLedger() executionLedger {
	return executionLedger{
		resources: make(map[K8sKey]resourceRecord),
		byName:    make(map[K8sKey][]K8sKey),
		byScope:   make(map[K8sKey][]K8sKey),
	}
}

func (l *executionLedger) put(record resourceRecord) {
	key := record.item.Key
	_, exists := l.resources[key]
	if !exists {
		l.byName[key.nameKey()] = append(l.byName[key.nameKey()], key)
		l.byScope[key.collection()] = append(l.byScope[key.collection()], key)
	}
	l.resources[key] = record
}

func (l *executionLedger) keys(scope K8sKey) []K8sKey {
	if scope.Name == "" {
		return l.byScope[scope]
	}
	return l.byName[scope]
}

func cloneRecordItem(item core.Item[K8sKey]) core.Item[K8sKey] {
	item.Diagnostics = slices.Clone(item.Diagnostics)
	if item.DeletionTimestamp != nil {
		at := *item.DeletionTimestamp
		item.DeletionTimestamp = &at
	}
	return item
}
