package k8s

import (
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// TestReplacedGenerationDoesNotStrandRecords pins the live-found phantom-
// survivor fix: when a resource name is reused by a new generation (live
// migration recreating a VolumeAttachment), each generation's events carry
// the registered scope of its own UID. A record bound to the previous
// generation's registered scope must still accept the new generation's
// scope — scope is bookkeeping, identity is the UID-keyed record.
func TestReplacedGenerationDoesNotStrandRecords(t *testing.T) {
	gvk := schema.GroupVersionKind{Group: "storage.k8s.io", Version: "v1", Kind: "VolumeAttachment"}
	e := &ExecutionInventory{id: "attempt", ledger: newExecutionLedger(),
		workload: map[string]struct{}{}, initial: map[K8sKey]struct{}{}}
	observe := func(kind core.EventType, object, scope K8sKey, rv string) {
		e.ledger.observe(Observation{
			Event:           core.Event[K8sKey]{Type: kind, Key: object, Item: core.Item[K8sKey]{Key: object}},
			Scope:           scope,
			ResourceVersion: rv,
		})
	}
	gen1 := K8sKey{GVK: gvk, Name: "csi-shared", UID: "uid-1"}
	gen2 := K8sKey{GVK: gvk, Name: "csi-shared", UID: "uid-2"}
	observe(core.EventUpsert, gen1, gen1, "2") // first generation under its registered scope
	observe(core.EventDelete, gen1, gen1, "3")
	observe(core.EventUpsert, gen2, gen1, "4") // second generation first seen under the OLD registration
	observe(core.EventUpsert, gen2, gen2, "5") // its own registration arrives; events switch scope
	observe(core.EventDelete, gen2, gen2, "6") // ... and its deletion must apply
	for _, key := range []K8sKey{gen1, gen2} {
		record := e.ledger.resources[key]
		if !record.observed || record.item.State != core.StateDeleted {
			t.Fatalf("generation %v stranded: %+v", key.UID, record)
		}
	}
}
