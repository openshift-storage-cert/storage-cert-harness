package k8s

import (
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
)

func TestChildObservedBeforeOwnedNamespace(t *testing.T) {
	namespace := K8sKey{GVK: namespaceKind, Name: "work", UID: "ns-uid"}
	child := K8sKey{Namespace: "work", Name: "disk", UID: "pvc-uid"}
	e := &ExecutionInventory{
		id: "attempt", ledger: core.NewMemoryLedger[K8sKey](),
		evidence: unknownEvidence{namespace: {Labels: map[string]string{kube.ExecutionLabel: "attempt"}}, child: {}},
		workload: map[string]struct{}{"work": {}}, namespaces: map[string]K8sKey{},
		unowned: map[K8sKey]core.Event[K8sKey]{}, verified: map[K8sKey]struct{}{},
	}
	e.tracking = inventory.NewTracking[K8sKey](e.tracker, e.ledger)
	e.observe(core.Event[K8sKey]{Type: core.EventUpsert, Item: core.Item[K8sKey]{Key: child}})
	if e.ledger.Has(child) {
		t.Fatal("child claimed before namespace was observed")
	}
	e.observe(core.Event[K8sKey]{Type: core.EventUpsert, Item: core.Item[K8sKey]{Key: namespace}})
	if !e.ledger.Has(child) || !e.ledger.Has(namespace) {
		t.Fatalf("namespace did not reconcile child: %+v", e.ledger.Snapshot())
	}
}
