package discovery

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type Brain struct {
	evidence k8s.EvidenceReader
	objects  k8s.ObjectReader
}

type Factory struct{}

var _ k8s.DiscoveryFactory = Factory{}

func (Factory) Projector() k8s.RelationshipProjector { return RelationshipProjector{} }

func (Factory) WatchRules() map[schema.GroupVersionKind]k8s.ParentReference {
	return map[schema.GroupVersionKind]k8s.ParentReference{attachmentKind: attachmentParent}
}

func attachmentParent(object *unstructured.Unstructured) k8s.K8sKey {
	name, _, _ := unstructured.NestedString(object.Object, "spec", "source", "persistentVolumeName")
	return k8s.K8sKey{GVK: pvKind, Name: name}
}

func (Factory) Brain(evidence k8s.EvidenceReader, objects k8s.ObjectReader) k8s.BrainFactory {
	return NewBrain(evidence, objects)
}

func NewBrain(evidence k8s.EvidenceReader, objects k8s.ObjectReader) *Brain {
	return &Brain{evidence: evidence, objects: objects}
}

func (b *Brain) Pass() k8s.DiscoveryPass {
	return b
}

var (
	claimKind    = schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}
	snapshotKind = schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshot"}
	classKind    = schema.GroupVersionKind{Group: "storage.k8s.io", Version: "v1", Kind: "StorageClass"}
)

type relation struct {
	name string
	kind schema.GroupVersionKind
	ref  []string
}

// Supports lists the source kinds with relationship lookups; watch and lifecycle tracking run independently.
func (b *Brain) Supports(kind schema.GroupVersionKind) bool {
	switch kind {
	case claimKind, snapshotKind, classKind, podKind:
		return true
	default:
		return false
	}
}

func (b *Brain) Related(ctx context.Context, key k8s.K8sKey) (k8s.DiscoveryResult, error) {
	if !b.Supports(key.GVK) {
		return k8s.DiscoveryResult{}, nil
	}
	evidence, ok := b.evidence.Evidence(key)
	if !ok || key.UID == "" {
		return k8s.DiscoveryResult{}, fmt.Errorf("no matching discovery evidence for %s/%s", key.Namespace, key.Name)
	}
	if evidence.Excluded {
		return k8s.DiscoveryResult{}, nil
	}
	if key.GVK == podKind {
		// A metadata-only pod watch cannot carry spec; fetch it lazily.
		object, err := b.podObject(ctx, key, evidence)
		if err != nil || object == nil {
			return k8s.DiscoveryResult{}, err
		}
		targets, err := b.podTargets(ctx, key, object.Relationship)
		result := k8s.DiscoveryResult{Targets: targets}
		// A scheduled Pod keeps its placement and claim references for the life of the UID.
		if node, _, _ := unstructured.NestedString(object.Relationship.Object, "spec", "nodeName"); node != "" {
			result.Source = object
		}
		return result, err
	}
	if key.GVK != classKind && (evidence.Relationship == nil ||
		evidence.Relationship.GetUID() != key.UID || evidence.Relationship.GetName() != key.Name ||
		evidence.Relationship.GetNamespace() != key.Namespace || evidence.Relationship.GroupVersionKind() != key.GVK) {
		// StorageClass streams metadata only; its relation is built from the
		// registered identity, so no relationship payload is required.
		return k8s.DiscoveryResult{}, fmt.Errorf("no matching discovery evidence for %s/%s", key.Namespace, key.Name)
	}
	bound, err := b.bound(ctx, key, evidence, false)
	if err != nil || bound == nil {
		return k8s.DiscoveryResult{}, err
	}
	return k8s.DiscoveryResult{Targets: []*k8s.DiscoveryObject{bound}}, nil
}

var errUnverifiedTarget = errors.New("unverified relationship target")

func (b *Brain) bound(ctx context.Context, key k8s.K8sKey, evidence k8s.Evidence, requireUID bool) (*k8s.DiscoveryObject, error) {
	r := relationFor(key, evidence.Relationship)
	if r.name == "" {
		return nil, nil
	}
	var deleted *k8s.DiscoveryObject
	for _, candidate := range b.evidence.FindEvidence(r.kind, "", r.name) {
		if candidate.Excluded || !matchesTarget(key, r, candidate.Relationship, requireUID || evidence.Deleted || candidate.Deleted) {
			continue
		}
		if !candidate.Deleted {
			return &k8s.DiscoveryObject{Relationship: candidate.Relationship}, nil
		}
		deleted = &k8s.DiscoveryObject{Relationship: candidate.Relationship}
	}
	target, found, err := b.objects.GetObject(ctx, k8s.K8sKey{GVK: r.kind, Name: r.name})
	if err != nil {
		return nil, err
	}
	if !found {
		if deleted != nil {
			return deleted, nil
		}
		return nil, fmt.Errorf("expected %s %s was not found", r.kind.Kind, r.name)
	}
	if !matchesTarget(key, r, target.Relationship, requireUID || evidence.Deleted || deleted != nil) {
		if deleted != nil {
			return deleted, nil
		}
		return nil, fmt.Errorf("%s %s has no verified relationship to %s %s: %w", r.kind.Kind, r.name, key.GVK.Kind, key.Name, errUnverifiedTarget)
	}
	return target, nil
}

func relationFor(key k8s.K8sKey, source *unstructured.Unstructured) relation {
	switch key.GVK {
	case claimKind:
		name, _, _ := unstructured.NestedString(source.Object, "spec", "volumeName")
		return relation{name, schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolume"}, []string{"spec", "claimRef"}}
	case snapshotKind:
		name, _, _ := unstructured.NestedString(source.Object, "status", "boundVolumeSnapshotContentName")
		return relation{name, snapshotKind.GroupVersion().WithKind("VolumeSnapshotContent"), []string{"spec", "volumeSnapshotRef"}}
	default:
		return relation{key.Name, schema.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "StorageProfile"}, nil}
	}
}

func matchesTarget(source k8s.K8sKey, r relation, target *unstructured.Unstructured, requireUID bool) bool {
	if target == nil || target.GroupVersionKind() != r.kind || target.GetNamespace() != "" || target.GetName() != r.name || target.GetUID() == "" {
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
	return name == source.Name && namespace == source.Namespace && (uid == string(source.UID) || (!requireUID && uid == ""))
}

var (
	podKind        = schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	attachmentKind = schema.GroupVersionKind{Group: "storage.k8s.io", Version: "v1", Kind: "VolumeAttachment"}
	pvKind         = schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolume"}
	vscKind        = schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotContent"}
	profileKind    = schema.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "StorageProfile"}
)

func relatedKey(item *unstructured.Unstructured) k8s.K8sKey {
	return k8s.K8sKey{GVK: item.GroupVersionKind(), Namespace: item.GetNamespace(), Name: item.GetName(), UID: item.GetUID()}
}

func (b *Brain) podObject(ctx context.Context, key k8s.K8sKey, evidence k8s.Evidence) (*k8s.DiscoveryObject, error) {
	if relationship := evidence.Relationship; relationship != nil && relatedKey(relationship) == key {
		node, _, _ := unstructured.NestedString(relationship.Object, "spec", "nodeName")
		_, hasClaims, _ := unstructured.NestedFieldNoCopy(relationship.Object, "spec", "volumes")
		if node != "" || hasClaims {
			return &k8s.DiscoveryObject{Relationship: relationship}, nil
		}
	}
	read, found, err := b.objects.GetObject(ctx, key)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("pod %s/%s vanished before its claims could be established", key.Namespace, key.Name)
	}
	return read, nil
}

func (b *Brain) podTargets(ctx context.Context, pod k8s.K8sKey, object *unstructured.Unstructured) ([]*k8s.DiscoveryObject, error) {
	volumes, _, _ := unstructured.NestedSlice(object.Object, "spec", "volumes")
	seen := make(map[string]bool)
	var targets []*k8s.DiscoveryObject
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
		targets = append(targets, pv)
	}
	return targets, errors.Join(failures...)
}

func (b *Brain) podVolume(ctx context.Context, namespace, name string) (*k8s.DiscoveryObject, error) {
	claims := b.evidence.FindEvidence(claimKind, namespace, name)
	if len(claims) == 0 || (len(claims) == 1 && claims[0].Relationship == nil) {
		return nil, fmt.Errorf("claim identity is unavailable")
	}
	if len(claims) == 1 {
		return b.claimVolume(ctx, claims[0], false)
	}

	live := slices.DeleteFunc(slices.Clone(claims), func(e k8s.Evidence) bool { return e.Deleted })
	if len(live) > 0 {
		claims = live
	}
	if len(claims) == 1 && claims[0].Excluded {
		return nil, nil
	}
	var match *k8s.DiscoveryObject
	for _, claim := range claims {
		pv, err := b.claimVolume(ctx, claim, true)
		if errors.Is(err, errUnverifiedTarget) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if pv == nil {
			continue
		}
		if match != nil {
			return nil, fmt.Errorf("multiple PV targets match claim UIDs for %s/%s", namespace, name)
		}
		match = pv
	}
	if match == nil {
		return nil, fmt.Errorf("no PV back-reference matches a claim UID for %s/%s", namespace, name)
	}
	return match, nil
}

func (b *Brain) claimVolume(ctx context.Context, claim k8s.Evidence, requireUID bool) (*k8s.DiscoveryObject, error) {
	if claim.Excluded || claim.Relationship == nil {
		return nil, nil
	}
	key := relatedKey(claim.Relationship)
	r := relationFor(key, claim.Relationship)
	if r.name == "" {
		return nil, nil
	}
	return b.bound(ctx, key, claim, requireUID)
}
