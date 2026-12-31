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

// discoveryStamp records the record state a discovery pass last fully resolved.
type discoveryStamp struct {
	revision uint64
	version  string
	deleted  bool
}

// matches reports whether re-running discovery on the record cannot produce new targets.
func (s discoveryStamp) matches(record resourceRecord) bool {
	if s.revision != record.revision || s.deleted != (record.item.State == core.StateDeleted) {
		return false
	}
	return record.item.Key.GVK.Kind != "Pod" || s.version == record.resourceVersion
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
