package korrel8r

import (
	"context"
	"fmt"
	"slices"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type Korrel8rBrain struct {
	client   *Client
	evidence k8s.EvidenceReader
}

var _ core.Brain[k8s.K8sKey] = (*Korrel8rBrain)(nil)

func NewBrain(client *Client, evidence k8s.EvidenceReader) *Korrel8rBrain {
	return &Korrel8rBrain{client: client, evidence: evidence}
}

var (
	claimKind    = schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}
	snapshotKind = schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshot"}
	classKind    = schema.GroupVersionKind{Group: "storage.k8s.io", Version: "v1", Kind: "StorageClass"}
)

type relation struct {
	rule, name string
	kind       schema.GroupVersionKind
	ref        []string
}

func (b *Korrel8rBrain) Related(ctx context.Context, key k8s.K8sKey) ([]k8s.K8sKey, error) {
	switch key.GVK {
	case claimKind, snapshotKind, classKind, podKind:
	default:
		return nil, nil
	}
	evidence, ok := b.evidence.Evidence(key)
	if !ok || evidence.Relationship == nil || key.UID == "" ||
		evidence.Relationship.GetUID() != key.UID || evidence.Relationship.GetName() != key.Name ||
		evidence.Relationship.GetNamespace() != key.Namespace || evidence.Relationship.GroupVersionKind() != key.GVK {
		return nil, fmt.Errorf("no matching discovery evidence for %s/%s", key.Namespace, key.Name)
	}
	if evidence.Baseline {
		return nil, nil
	}
	if key.GVK == podKind {
		return b.podTargets(ctx, key, evidence.Relationship)
	}
	bound, err := b.bound(ctx, key, evidence)
	if err != nil || bound == nil {
		return nil, err
	}
	return []k8s.K8sKey{relatedKey(bound)}, nil
}

func (b *Korrel8rBrain) bound(ctx context.Context, key k8s.K8sKey, evidence k8s.Evidence) (*unstructured.Unstructured, error) {
	r := relationFor(key, evidence.Relationship)
	if r.name == "" {
		return nil, nil
	}
	results, err := b.client.related(ctx, evidence.Relationship, r.rule, r.kind)
	if err != nil {
		return nil, err
	}
	if len(results) == 0 && evidence.Deleted {
		exists, err := b.client.exists(ctx, r.kind, r.name)
		if err != nil {
			return nil, err
		}
		if exists {
			return nil, fmt.Errorf("existing %s %s has no verified %s relationship", r.kind.Kind, r.name, r.rule)
		}
	}
	if len(results) == 0 {
		return nil, nil
	}
	if len(results) != 1 || !matchesTarget(key, r, &results[0], evidence.Deleted) {
		return nil, fmt.Errorf("Korrel8r returned an unverified %s target for %s", r.rule, key.Name)
	}
	return &results[0], nil
}

func relationFor(key k8s.K8sKey, source *unstructured.Unstructured) relation {
	switch key.GVK {
	case claimKind:
		name, _, _ := unstructured.NestedString(source.Object, "spec", "volumeName")
		return relation{"PVCToPV", name, schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolume"}, []string{"spec", "claimRef"}}
	case snapshotKind:
		name, _, _ := unstructured.NestedString(source.Object, "status", "boundVolumeSnapshotContentName")
		return relation{"ExperimentSnapshotToContent", name, snapshotKind.GroupVersion().WithKind("VolumeSnapshotContent"), []string{"spec", "volumeSnapshotRef"}}
	default:
		return relation{"ExperimentClassToProfile", key.Name, schema.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "StorageProfile"}, nil}
	}
}

func matchesTarget(source k8s.K8sKey, r relation, target *unstructured.Unstructured, deleted bool) bool {
	if target.GroupVersionKind() != r.kind || target.GetNamespace() != "" || target.GetName() != r.name || target.GetUID() == "" {
		return false
	}
	if len(r.ref) == 0 {
		for _, owner := range target.GetOwnerReferences() {
			if owner.UID == source.UID && owner.Name == source.Name && owner.Kind == source.GVK.Kind && owner.APIVersion == source.GVK.GroupVersion().String() {
				return true
			}
		}
		return false
	}
	name, _, _ := unstructured.NestedString(target.Object, append(slices.Clone(r.ref), "name")...)
	namespace, _, _ := unstructured.NestedString(target.Object, append(slices.Clone(r.ref), "namespace")...)
	uid, _, _ := unstructured.NestedString(target.Object, append(slices.Clone(r.ref), "uid")...)
	return name == source.Name && namespace == source.Namespace && (uid == string(source.UID) || (!deleted && uid == ""))
}
