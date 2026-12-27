package discovery

import "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

type RelationshipProjector struct{}

// Project retains only the fields needed for relationship discovery.
func (RelationshipProjector) Project(object *unstructured.Unstructured) *unstructured.Unstructured {
	switch object.GetKind() {
	case "Pod", "PersistentVolumeClaim", "PersistentVolume", "VolumeAttachment", "VolumeSnapshot", "VolumeSnapshotContent", "StorageClass", "StorageProfile", "CSIDriver":
	default:
		return nil
	}
	evidence := &unstructured.Unstructured{Object: make(map[string]any)}
	evidence.SetGroupVersionKind(object.GroupVersionKind())
	evidence.SetName(object.GetName())
	evidence.SetNamespace(object.GetNamespace())
	evidence.SetUID(object.GetUID())
	evidence.SetOwnerReferences(object.GetOwnerReferences())
	evidence.SetResourceVersion(object.GetResourceVersion())
	switch object.GetKind() {
	case "Pod":
		copyField(evidence, object, "spec", "nodeName")
		volumes, _, _ := unstructured.NestedSlice(object.Object, "spec", "volumes")
		var claims []any
		for _, raw := range volumes {
			volume, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			name, _, _ := unstructured.NestedString(volume, "persistentVolumeClaim", "claimName")
			if name != "" {
				claims = append(claims, map[string]any{"persistentVolumeClaim": map[string]any{"claimName": name}})
			}
		}
		if len(claims) != 0 {
			_ = unstructured.SetNestedSlice(evidence.Object, claims, "spec", "volumes")
		}
	case "PersistentVolumeClaim":
		copyField(evidence, object, "spec", "volumeName")
	case "PersistentVolume":
		copyField(evidence, object, "spec", "accessModes")
		copyField(evidence, object, "spec", "claimRef")
		copyField(evidence, object, "spec", "csi", "driver")
		copyField(evidence, object, "spec", "csi", "volumeHandle")
	case "VolumeAttachment":
		copyField(evidence, object, "spec", "source", "persistentVolumeName")
		copyField(evidence, object, "spec", "attacher")
		copyField(evidence, object, "spec", "nodeName")
	case "VolumeSnapshot":
		copyField(evidence, object, "status", "boundVolumeSnapshotContentName")
	case "VolumeSnapshotContent":
		copyField(evidence, object, "spec", "volumeSnapshotRef")
	case "CSIDriver":
		copyField(evidence, object, "spec", "attachRequired")
	}
	return evidence
}

func copyField(target, source *unstructured.Unstructured, path ...string) {
	value, found, err := unstructured.NestedFieldNoCopy(source.Object, path...)
	if err == nil && found {
		_ = unstructured.SetNestedField(target.Object, value, path...)
	}
}
