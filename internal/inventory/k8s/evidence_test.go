package k8s

import (
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type testProjector struct{}

func (testProjector) Project(object *unstructured.Unstructured) *unstructured.Unstructured {
	if object.GetKind() == "Secret" {
		return nil
	}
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
	event, ok := tracker.rememberObservation(core.EventUpsert, tracker.projectObservation(object), true, time.Time{})
	if !ok {
		t.Fatal("initial event rejected")
	}
	key := event.Item.Key
	listStarted := time.Now().Add(-time.Second)
	object.Object["field"] = "stale"
	if _, ok := tracker.rememberObservation(core.EventUpsert, tracker.projectObservation(object), false, listStarted); ok {
		t.Fatal("stale list overwrote watch")
	}
	object.Object["field"] = "latest"
	tracker.rememberObservation(core.EventUpsert, tracker.projectObservation(object), false, time.Time{})
	evidence, _ := tracker.Evidence(key)
	if !evidence.Baseline || evidence.Relationship.Object["field"] != "latest" || len(evidence.Labels) != 1 || len(evidence.Annotations) != 0 {
		t.Fatalf("unexpected evidence: %+v", evidence)
	}
	evidence.Relationship.Object["field"] = "changed"
	evidence.Labels["selected"] = "changed"
	evidence.Finalizers[0] = "changed"
	found := tracker.FindEvidence(key.GVK, key.Namespace, key.Name)
	if len(found) != 1 || found[0].Relationship.Object["field"] != "latest" || found[0].Labels["selected"] != "kept" || found[0].Finalizers[0] != "finalizer" {
		t.Fatalf("evidence mutated: %+v", found)
	}
	object.Object["field"] = "delete"
	tracker.rememberObservation(core.EventDelete, tracker.projectObservation(object), false, time.Time{})
	deleted, _ := tracker.Evidence(key)
	if !deleted.Deleted || deleted.Relationship.Object["field"] != "latest" {
		t.Fatalf("delete lost projection: %+v", deleted)
	}
	if _, ok := tracker.rememberObservation(core.EventUpsert, tracker.projectObservation(object), false, time.Time{}); ok {
		t.Fatal("deleted UID restored")
	}
	secret := object.DeepCopy()
	secret.SetKind("Secret")
	secret.SetName("secret")
	secret.Object["data"] = map[string]any{"password": "sensitive"}
	secretEvent, _ := tracker.rememberObservation(core.EventUpsert, tracker.projectObservation(secret), false, time.Time{})
	secretEvidence, _ := tracker.Evidence(secretEvent.Item.Key)
	if secretEvidence.Relationship != nil {
		t.Fatal("secret data retained")
	}
}
