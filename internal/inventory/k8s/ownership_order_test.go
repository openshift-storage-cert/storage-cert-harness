package k8s

import (
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
)

func TestChildObservedBeforeOwnedNamespace(t *testing.T) {
	namespace := K8sKey{GVK: namespaceKind, Name: "work", UID: "ns-uid"}
	child := K8sKey{Namespace: "work", Name: "disk", UID: "pvc-uid"}
	e := &ExecutionInventory{
		id: "attempt", ledger: newExecutionLedger(),
		workload: map[string]struct{}{"work": {}},
	}
	e.observe(resourceEvent(K8sKey{}, core.EventUpsert, observation{item: core.Item[K8sKey]{Key: child}}))
	if e.ledger.resources[child].owned {
		t.Fatal("child claimed before namespace was observed")
	}
	e.observe(resourceEvent(K8sKey{}, core.EventUpsert, observation{item: core.Item[K8sKey]{Key: namespace}, evidence: Evidence{Labels: map[string]string{kube.ExecutionLabel: "attempt"}}}))
	if !e.ledger.resources[child].owned || !e.ledger.resources[namespace].owned {
		t.Fatalf("namespace did not reconcile child: %+v", e.ledger.resources)
	}
}

func TestNamespaceOwnershipPrefersLiveIdentity(t *testing.T) {
	e := &ExecutionInventory{id: "attempt", ledger: newExecutionLedger(), workload: map[string]struct{}{"work": {}}}
	old := K8sKey{GVK: namespaceKind, Name: "work", UID: "old-uid"}
	replacement := K8sKey{GVK: namespaceKind, Name: "work", UID: "new-uid"}
	child := K8sKey{Namespace: "work", Name: "disk", UID: "child-uid"}
	scope := K8sKey{GVK: namespaceKind, Name: "work"}
	e.observe(resourceEvent(scope, core.EventUpsert, observation{
		item: core.Item[K8sKey]{Key: old}, evidence: Evidence{Labels: map[string]string{kube.ExecutionLabel: "attempt"}},
	}))
	e.observe(resourceEvent(scope, core.EventUpsert, observation{item: core.Item[K8sKey]{Key: replacement}}))
	e.observe(resourceEvent(scope, core.EventDelete, observation{item: core.Item[K8sKey]{Key: old}}))
	e.observe(resourceEvent(K8sKey{}, core.EventUpsert, observation{item: core.Item[K8sKey]{Key: child}}))
	if e.ledger.resources[child].owned {
		t.Fatal("new namespace's child attributed to the deleted namespace")
	}
}

func TestLabelledBaselineNamespaceAttributesNewChildren(t *testing.T) {
	e := &ExecutionInventory{id: "attempt", ledger: newExecutionLedger(), workload: map[string]struct{}{"work": {}}}
	namespace := K8sKey{GVK: namespaceKind, Name: "work", UID: "ns-uid"}
	old := K8sKey{Namespace: "work", Name: "old", UID: "old-uid"}
	child := K8sKey{Namespace: "work", Name: "disk", UID: "pvc-uid"}
	e.observe(resourceEvent(K8sKey{}, core.EventUpsert, observation{
		item: core.Item[K8sKey]{Key: old}, evidence: Evidence{Baseline: true},
	}))
	e.observe(resourceEvent(K8sKey{}, core.EventUpsert, observation{item: core.Item[K8sKey]{Key: child}}))
	e.observe(resourceEvent(namespace, core.EventUpsert, observation{
		item: core.Item[K8sKey]{Key: namespace}, evidence: Evidence{Baseline: true, Labels: map[string]string{kube.ExecutionLabel: "attempt"}},
	}))
	if !e.ledger.resources[child].owned || e.ledger.resources[namespace].owned || e.ledger.resources[old].owned {
		t.Fatal("labelled baseline namespace did not attribute only the new child")
	}
}
