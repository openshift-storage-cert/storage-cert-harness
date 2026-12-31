package discovery

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestRelationshipProjectorFiltersPayload(t *testing.T) {
	object := &unstructured.Unstructured{Object: map[string]any{"data": map[string]any{"password": "sensitive"}, "spec": map[string]any{"volumeName": "pv", "unrelated": "discard"}}}
	object.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"})
	object.SetNamespace("ns")
	object.SetName("claim")
	object.SetUID("uid")
	projection := (RelationshipProjector{}).Project(object)
	name, found, _ := unstructured.NestedString(projection.Object, "spec", "volumeName")
	if !found || name != "pv" || projection.GetUID() != "uid" || projection.Object["data"] != nil {
		t.Fatalf("unexpected projection: %+v", projection)
	}
	if _, found, _ := unstructured.NestedString(projection.Object, "spec", "unrelated"); found {
		t.Fatal("unrelated field retained")
	}
	object.SetKind("Secret")
	if (RelationshipProjector{}).Project(object) != nil {
		t.Fatal("secret payload retained")
	}
}
