package k8s

import (
	"context"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type Evidence struct {
	Object  *unstructured.Unstructured
	Deleted bool
}

func keyFor(object *unstructured.Unstructured) K8sKey {
	return K8sKey{GVK: object.GroupVersionKind(), Namespace: object.GetNamespace(), Name: object.GetName(), UID: object.GetUID()}
}

func toItem(object *unstructured.Unstructured) core.Item[K8sKey] {
	item := core.Item[K8sKey]{Key: keyFor(object), Diagnostics: object.GetFinalizers()}
	if deleted := object.GetDeletionTimestamp(); deleted != nil {
		item.State = core.StateTerminating
		at := deleted.Time
		item.DeletionTimestamp = &at
	}
	return item
}

func (t *K8sTracker) Evidence(key K8sKey) (Evidence, bool) {
	t.evidenceMu.RLock()
	defer t.evidenceMu.RUnlock()
	evidence, ok := t.evidence[key]
	if ok {
		evidence.Object = evidence.Object.DeepCopy()
	}
	return evidence, ok
}

func (t *K8sTracker) observe(ctx context.Context, kind core.EventType, object *unstructured.Unstructured) {
	item := toItem(object)
	t.evidenceMu.Lock()
	previous := t.evidence[item.Key]
	if previous.Deleted {
		t.evidenceMu.Unlock()
		return
	}
	evidence := Evidence{Object: relationshipFields(object), Deleted: kind == core.EventDelete}
	if evidence.Deleted {
		item.State = core.StateDeleted
		if previous.Object != nil {
			evidence.Object = previous.Object
		}
	}
	t.evidence[item.Key] = evidence
	t.evidenceMu.Unlock()
	t.emit(ctx, core.Event[K8sKey]{Type: kind, Key: item.Key, Item: item})
}

func relationshipFields(object *unstructured.Unstructured) *unstructured.Unstructured {
	evidence := &unstructured.Unstructured{Object: make(map[string]any)}
	evidence.SetGroupVersionKind(object.GroupVersionKind())
	evidence.SetName(object.GetName())
	evidence.SetNamespace(object.GetNamespace())
	evidence.SetUID(object.GetUID())
	evidence.SetOwnerReferences(object.GetOwnerReferences())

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
		copyField(evidence, object, "spec", "claimRef")
	case "VolumeSnapshot":
		copyField(evidence, object, "status", "boundVolumeSnapshotContentName")
	case "VolumeSnapshotContent":
		copyField(evidence, object, "spec", "volumeSnapshotRef")
	}
	return evidence
}

func copyField(target, source *unstructured.Unstructured, path ...string) {
	value, found, err := unstructured.NestedFieldNoCopy(source.Object, path...)
	if err == nil && found {
		_ = unstructured.SetNestedField(target.Object, value, path...)
	}
}
