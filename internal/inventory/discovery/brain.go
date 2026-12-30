package discovery

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

type Brain struct {
	evidence k8s.EvidenceReader
	objects  k8s.ObjectReader
	// fetchedPodSpecs retains the spec of each pod fetched during this
	// attempt, at most once per UID: the scheduling fields discovery reads
	// (node, mounted claims) never change while a pod lives, and a deleted
	// pod's absence is permanent. A nil entry means "confirmed gone".
	fetchedPodSpecs map[types.UID]*unstructured.Unstructured
	// driverOptionality retains each CSIDriver's attach-required policy,
	// fetched at most once per driver name.
	driverOptionality map[string]bool
}

type Factory struct{}

var _ k8s.DiscoveryFactory = Factory{}

func (Factory) Projector() k8s.RelationshipProjector { return RelationshipProjector{} }

func (Factory) Brain(evidence k8s.EvidenceReader, objects k8s.ObjectReader) k8s.BrainFactory {
	return NewBrain(evidence, objects)
}

func NewBrain(evidence k8s.EvidenceReader, objects k8s.ObjectReader) *Brain {
	return &Brain{
		evidence: evidence, objects: objects,
		fetchedPodSpecs:   map[types.UID]*unstructured.Unstructured{},
		driverOptionality: map[string]bool{},
	}
}

func (b *Brain) Pass() core.Brain[k8s.K8sKey] {
	return &discoveryPass{Brain: b}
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

func (b *discoveryPass) Related(ctx context.Context, key k8s.K8sKey) ([]k8s.K8sKey, error) {
	// Terminal cluster-scoped targets: liveness via re-GET (no stream, no
	// evidence requirement). Already confirmed gone → skip the GET.
	if terminalTargetKinds[key.GVK] {
		if evidence, ok := b.evidence.Evidence(key); ok && evidence.Deleted {
			return nil, nil
		}
		_, found, err := b.objects.GetObject(ctx, key)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, core.ErrTargetGone
		}
		return nil, nil // alive; terminal targets have no outgoing relations
	}
	switch key.GVK {
	case claimKind, snapshotKind, classKind, podKind:
	default:
		return nil, nil
	}
	evidence, ok := b.evidence.Evidence(key)
	if !ok || key.UID == "" {
		return nil, fmt.Errorf("no matching discovery evidence for %s/%s", key.Namespace, key.Name)
	}
	if evidence.Baseline {
		return nil, nil
	}
	if key.GVK == podKind {
		// A metadata-only pod watch cannot carry spec; fetch it lazily.
		object, err := b.podObject(ctx, key, evidence)
		if err != nil {
			return nil, err
		}
		if object == nil {
			return nil, nil
		}
		return b.podTargets(ctx, key, object)
	}
	if key.GVK != classKind && (evidence.Relationship == nil ||
		evidence.Relationship.GetUID() != key.UID || evidence.Relationship.GetName() != key.Name ||
		evidence.Relationship.GetNamespace() != key.Namespace || evidence.Relationship.GroupVersionKind() != key.GVK) {
		// StorageClass streams metadata only; its relation is built from the
		// registered identity, so no relationship payload is required.
		return nil, fmt.Errorf("no matching discovery evidence for %s/%s", key.Namespace, key.Name)
	}
	bound, err := b.bound(ctx, key, evidence, false)
	if err != nil || bound == nil {
		return nil, err
	}
	return []k8s.K8sKey{relatedKey(bound)}, nil
}

var errUnverifiedTarget = errors.New("unverified relationship target")

func (b *Brain) bound(ctx context.Context, key k8s.K8sKey, evidence k8s.Evidence, requireUID bool) (*unstructured.Unstructured, error) {
	r := relationFor(key, evidence.Relationship)
	if r.name == "" {
		return nil, nil
	}
	// Prefer the target's stream evidence over a live GET: full-object
	// streams already hold the verified projection, and per-pass GETs for
	// every relation would drown the client rate limiter at scale. Metadata-
	// only kinds (no relationship payload) still need the GET.
	for _, candidate := range b.evidence.FindEvidence(r.kind, "", r.name) {
		if candidate.Baseline || candidate.Deleted || candidate.Relationship == nil {
			continue
		}
		if matchesTarget(key, r, candidate.Relationship, requireUID || evidence.Deleted) {
			return candidate.Relationship, nil
		}
	}
	target, found, err := b.objects.GetObject(ctx, k8s.K8sKey{GVK: r.kind, Name: r.name})
	if err != nil || !found {
		return nil, err
	}
	if !matchesTarget(key, r, target, requireUID || evidence.Deleted) {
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
	driverKind     = attachmentKind.GroupVersion().WithKind("CSIDriver")
	pvKind         = schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolume"}
	vscKind        = schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotContent"}
	profileKind    = schema.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "StorageProfile"}
)

// terminalTargetKinds are cluster-scoped kinds with no outgoing relations
// and no watch stream: the discovery pass owns their lifecycle via a
// periodic re-GET. A 404 is confirmed absence (core.ErrTargetGone).
var terminalTargetKinds = map[schema.GroupVersionKind]bool{
	pvKind:         true,
	attachmentKind: true,
	vscKind:        true,
	profileKind:    true,
}

func relatedKey(item *unstructured.Unstructured) k8s.K8sKey {
	return k8s.K8sKey{GVK: item.GroupVersionKind(), Namespace: item.GetNamespace(), Name: item.GetName(), UID: item.GetUID()}
}

// podObject returns the spec fields a metadata-only pod watch cannot carry,
// fetching at most once per UID: status churn spins the resourceVersion
// while nodeName and claim references almost never change. A pod that is
// already deleted has no claims left to establish; that is terminal, not an
// error — blocking cleanup on it would never converge.
func (b *Brain) podObject(ctx context.Context, key k8s.K8sKey, evidence k8s.Evidence) (*unstructured.Unstructured, error) {
	if relationship := evidence.Relationship; relationship != nil && relationship.GetUID() == key.UID && relationship.GetName() == key.Name {
		if _, found, _ := unstructured.NestedFieldNoCopy(relationship.Object, "spec", "volumes"); found {
			return relationship, nil
		}
	}
	if cached, ok := b.fetchedPodSpecs[key.UID]; ok {
		return cached, nil
	}
	object, found, err := b.objects.GetObject(ctx, key)
	if err != nil {
		return nil, err
	}
	if !found {
		if evidence.Deleted {
			// Terminal: remember the 404 so later passes never re-fetch a
			// deleted pod (a nil entry means vanished-for-good).
			b.fetchedPodSpecs[key.UID] = nil
			return nil, nil
		}
		return nil, fmt.Errorf("pod %s/%s vanished before its claims could be established", key.Namespace, key.Name)
	}
	// Retain only scheduled specs: an unscheduled pod has no placement, and
	// its node never changes once set, so refetch until the scheduler picks
	// a node and retain from then on.
	if node, _, _ := unstructured.NestedString(object.Object, "spec", "nodeName"); node != "" {
		b.fetchedPodSpecs[key.UID] = object
	}
	return object, nil
}

func (b *discoveryPass) podTargets(ctx context.Context, pod k8s.K8sKey, object *unstructured.Unstructured) ([]k8s.K8sKey, error) {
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
		attachments, err := b.attachment(ctx, pv, node)
		if err != nil {
			failures = append(failures, err)
		}
		targets = append(targets, attachments...)
	}
	return targets, errors.Join(failures...)
}

func (b *Brain) podVolume(ctx context.Context, namespace, name string) (*unstructured.Unstructured, error) {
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
	if len(claims) == 1 && claims[0].Baseline {
		return nil, nil
	}
	var match *unstructured.Unstructured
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

func (b *Brain) claimVolume(ctx context.Context, claim k8s.Evidence, requireUID bool) (*unstructured.Unstructured, error) {
	if claim.Baseline || claim.Relationship == nil {
		return nil, nil
	}
	key := relatedKey(claim.Relationship)
	r := relationFor(key, claim.Relationship)
	if r.name == "" {
		return nil, nil
	}
	var match *unstructured.Unstructured
	for _, pv := range b.evidence.FindEvidence(r.kind, "", r.name) {
		if pv.Baseline || !pv.Deleted || !matchesTarget(key, r, pv.Relationship, true) {
			continue
		}
		if match != nil {
			return nil, fmt.Errorf("multiple deleted PVs match claim UID %s", key.UID)
		}
		match = pv.Relationship
	}
	if match != nil && !requireUID {
		return match, nil
	}
	pv, err := b.bound(ctx, key, claim, requireUID)
	if err != nil && (match == nil || !errors.Is(err, errUnverifiedTarget)) {
		return nil, err
	}
	if pv == nil {
		return match, nil
	}
	if evidence, ok := b.evidence.Evidence(relatedKey(pv)); ok && evidence.Baseline {
		return match, nil
	}
	if match != nil && pv.GetUID() != match.GetUID() {
		return nil, fmt.Errorf("multiple PV targets match claim UID %s", key.UID)
	}
	return pv, nil
}
