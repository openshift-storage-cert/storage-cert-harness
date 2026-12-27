package k8s

import (
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type testProjector struct{}

func (testProjector) Project(object *unstructured.Unstructured) *unstructured.Unstructured {
	projected := &unstructured.Unstructured{Object: map[string]any{"field": object.Object["field"]}}
	projected.SetGroupVersionKind(object.GroupVersionKind())
	projected.SetName(object.GetName())
	projected.SetNamespace(object.GetNamespace())
	projected.SetUID(object.GetUID())
	return projected
}

func TestEvidenceRetentionAndIsolation(t *testing.T) {
	tracker := NewTracker(nil, nil, testProjector{}, "selected")
	object := &unstructured.Unstructured{Object: map[string]any{"field": "first"}}
	object.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "Pod"})
	object.SetNamespace("ns")
	object.SetName("pod")
	object.SetUID("uid")
	object.SetLabels(map[string]string{"selected": "kept", "other": "discarded"})
	object.SetAnnotations(map[string]string{"other": "discarded"})
	object.SetFinalizers([]string{"finalizer"})
	ledger := newExecutionLedger()
	first := tracker.projectObservation(object)
	first.evidence.Baseline = true
	ledger.observe(resourceEvent(K8sKey{}, core.EventUpsert, first))
	key := first.item.Key
	object.Object["field"] = "latest"
	ledger.observe(resourceEvent(K8sKey{}, core.EventUpsert, tracker.projectObservation(object)))
	evidence := ledger.resources[key].discoveryEvidence()
	if !evidence.Baseline || evidence.Relationship.Object["field"] != "latest" || len(evidence.Labels) != 1 || len(evidence.Annotations) != 0 {
		t.Fatalf("unexpected evidence: %+v", evidence)
	}
	evidence.Relationship.Object["field"] = "changed"
	evidence.Labels["selected"] = "changed"
	evidence.Finalizers[0] = "changed"
	found := ledger.resources[key].discoveryEvidence()
	if found.Relationship.Object["field"] != "latest" || found.Labels["selected"] != "kept" || found.Finalizers[0] != "finalizer" {
		t.Fatalf("evidence mutated: %+v", found)
	}
	object.Object["field"] = "delete"
	ledger.observe(resourceEvent(K8sKey{}, core.EventDelete, tracker.projectObservation(object)))
	deleted := ledger.resources[key].discoveryEvidence()
	if !deleted.Deleted || deleted.Relationship.Object["field"] != "latest" {
		t.Fatalf("delete lost projection: %+v", deleted)
	}
	ledger.observe(resourceEvent(K8sKey{}, core.EventUpsert, tracker.projectObservation(object)))
	if deleted := ledger.resources[key].discoveryEvidence(); !deleted.Deleted {
		t.Fatal("deleted UID restored")
	}
	secret := object.DeepCopy()
	secret.SetKind("Secret")
	secret.SetName("secret")
	secret.Object["data"] = map[string]any{"password": "sensitive"}
	secretEvidence := tracker.projectObservation(secret).evidence
	if secretEvidence.Relationship != nil {
		t.Fatal("secret data retained")
	}
}
