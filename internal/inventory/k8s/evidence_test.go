package k8s

import (
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	tracker := NewTracker(nil, nil, nil, testProjector{})
	object := &unstructured.Unstructured{Object: map[string]any{"field": "first"}}
	object.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "Pod"})
	object.SetNamespace("work")
	object.SetName("pod")
	object.SetUID("uid")
	object.SetLabels(map[string]string{"selected": "kept", "other": "discarded"})
	object.SetAnnotations(map[string]string{"other": "discarded"})
	object.SetFinalizers([]string{"test/hold"})
	now := metav1.Now()
	object.SetDeletionTimestamp(&now)
	object.SetCreationTimestamp(now)
	l := ledgerLoop()
	l.label = "selected"
	first := tracker.projectObservation(object)
	key := first.item.Key
	l.observe(first, false)
	record := l.ledger.resources[key]
	evidence := record.discoveryEvidence()
	if evidence.Excluded || len(evidence.Labels) != 1 || len(evidence.Annotations) != 0 ||
		record.item.State != core.StateTerminating || record.item.DeletionTimestamp == nil || len(record.item.Diagnostics) != 1 {
		t.Fatalf("unexpected lifecycle observation: %+v, %+v", record.item, evidence)
	}
	evidence.Relationship.Object["field"] = "changed"
	evidence.Labels["selected"] = "changed"
	item := first
	item.item.State = core.StateDeleted
	item.evidence.Relationship = nil
	l.observe(item, false)
	deleted := l.ledger.resources[key].discoveryEvidence()
	if !deleted.Deleted || deleted.Relationship.Object["field"] != "first" || deleted.Labels["selected"] != "kept" {
		t.Fatalf("delete lost projection or exposed mutable evidence: %+v", deleted)
	}
	secret := object.DeepCopy()
	secret.SetKind("Secret")
	secret.Object["data"] = map[string]any{"password": "sensitive"}
	if tracker.projectObservation(secret).evidence.Relationship != nil {
		t.Fatal("secret data retained")
	}
}
