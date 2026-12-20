package korrel8r

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	podKind        = schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	attachmentKind = schema.GroupVersionKind{Group: "storage.k8s.io", Version: "v1", Kind: "VolumeAttachment"}
	driverKind     = attachmentKind.GroupVersion().WithKind("CSIDriver")
)

func relatedKey(item *unstructured.Unstructured) k8s.K8sKey {
	return k8s.K8sKey{GVK: item.GroupVersionKind(), Namespace: item.GetNamespace(), Name: item.GetName(), UID: item.GetUID()}
}

func (b *Korrel8rBrain) podTargets(ctx context.Context, pod k8s.K8sKey, object *unstructured.Unstructured) ([]k8s.K8sKey, error) {
	node, _, _ := unstructured.NestedString(object.Object, "spec", "nodeName")
	volumes, _, _ := unstructured.NestedSlice(object.Object, "spec", "volumes")
	seen := make(map[string]bool)
	var targets []k8s.K8sKey
	var failures []error
	for _, raw := range volumes {
		volume, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name, _, _ := unstructured.NestedString(volume, "persistentVolumeClaim", "claimName")
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		pv, err := b.podVolume(ctx, pod.Namespace, name)
		if err != nil {
			failures = append(failures, fmt.Errorf("pod %s claim %s: %w", pod.Name, name, err))
			continue
		}
		if pv == nil {
			continue
		}
		targets = append(targets, relatedKey(pv))
		key, err := b.attachment(ctx, pv, node)
		if err != nil {
			failures = append(failures, err)
		}
		if key.Name != "" {
			targets = append(targets, key)
		}
	}
	return targets, errors.Join(failures...)
}

func (b *Korrel8rBrain) podVolume(ctx context.Context, namespace, name string) (*unstructured.Unstructured, error) {
	claims := b.evidence.FindEvidence(claimKind, namespace, name)
	if len(claims) != 1 {
		return nil, fmt.Errorf("claim identity is unavailable or ambiguous")
	}
	claim := claims[0]
	if claim.Baseline {
		return nil, nil
	}
	key := relatedKey(claim.Relationship)
	r := relationFor(key, claim.Relationship)
	if r.name == "" {
		return nil, nil
	}
	for _, pv := range b.evidence.FindEvidence(r.kind, "", r.name) {
		if !pv.Baseline && pv.Deleted && matchesTarget(key, r, pv.Relationship, true) {
			return pv.Relationship, nil
		}
	}
	pv, err := b.bound(ctx, key, claim)
	if err != nil || pv == nil {
		return pv, err
	}
	if evidence, ok := b.evidence.Evidence(relatedKey(pv)); ok && evidence.Baseline {
		return nil, nil
	}
	return pv, nil
}

func (b *Korrel8rBrain) attachment(ctx context.Context, pv *unstructured.Unstructured, node string) (k8s.K8sKey, error) {
	driver, _, _ := unstructured.NestedString(pv.Object, "spec", "csi", "driver")
	if node == "" || driver == "" {
		return k8s.K8sKey{}, nil
	}
	handle, _, _ := unstructured.NestedString(pv.Object, "spec", "csi", "volumeHandle")
	if handle == "" {
		return k8s.K8sKey{}, fmt.Errorf("volume %s has no CSI handle", pv.GetName())
	}
	// CSI derives its VolumeAttachment name from the handle, driver, and node.
	name := fmt.Sprintf("csi-%x", sha256.Sum256([]byte(handle+driver+node)))
	source := pv.DeepCopy()
	source.Object["attachmentName"] = name
	targets, err := b.client.related(ctx, source, "PVToVolumeAttachment", attachmentKind)
	if len(targets) != 0 {
		if len(targets) != 1 || !matchesAttachment(&targets[0], name, pv.GetName(), driver, node) {
			return k8s.K8sKey{}, fmt.Errorf("unverified volume attachment %s", name)
		}
		return relatedKey(&targets[0]), err
	}
	for _, item := range b.evidence.FindEvidence(attachmentKind, "", name) {
		if !item.Baseline && matchesAttachment(item.Relationship, name, pv.GetName(), driver, node) {
			return relatedKey(item.Relationship), err
		}
	}
	optional, optionalErr := b.attachmentOptional(ctx, driver)
	if optional {
		return k8s.K8sKey{}, err
	}
	return k8s.K8sKey{GVK: attachmentKind, Name: name}, errors.Join(err, optionalErr)
}

func matchesAttachment(item *unstructured.Unstructured, name, pv, driver, node string) bool {
	ref, _, _ := unstructured.NestedString(item.Object, "spec", "source", "persistentVolumeName")
	attacher, _, _ := unstructured.NestedString(item.Object, "spec", "attacher")
	placement, _, _ := unstructured.NestedString(item.Object, "spec", "nodeName")
	return item.GroupVersionKind() == attachmentKind && item.GetName() == name && item.GetUID() != "" &&
		item.GetNamespace() == "" && ref == pv && attacher == driver && placement == node
}

func (b *Korrel8rBrain) attachmentOptional(ctx context.Context, driver string) (bool, error) {
	drivers, err := b.client.objects(ctx, driverKind, driver)
	if err != nil || len(drivers) == 0 {
		return false, err
	}
	if len(drivers) != 1 || drivers[0].GroupVersionKind() != driverKind || drivers[0].GetName() != driver {
		return false, fmt.Errorf("unverified CSI driver %s", driver)
	}
	required, found, err := unstructured.NestedBool(drivers[0].Object, "spec", "attachRequired")
	return found && !required, err
}
