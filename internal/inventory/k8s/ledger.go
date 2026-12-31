package k8s

import (
	"slices"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

type resourceRecord struct {
	observation
	owned    bool
	revision uint64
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
