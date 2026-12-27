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

func TestRelationshipProjectorRetainsAttachRequiredFalse(t *testing.T) {
	driver := testResource(driverKind, "", "example.csi", "uid", map[string]any{"attachRequired": false, "podInfoOnMount": true})
	projected := (RelationshipProjector{}).Project(driver)
	if projected == nil {
		t.Fatal("CSI driver was not projected")
	}
	required, found, err := unstructured.NestedBool(projected.Object, "spec", "attachRequired")
	if err != nil || !found || required {
		t.Fatalf("expected attachRequired=false, got %t (found=%t, err=%v)", required, found, err)
	}
	if _, found, _ := unstructured.NestedBool(projected.Object, "spec", "podInfoOnMount"); found {
		t.Fatal("unrelated CSI field retained")
	}
}
