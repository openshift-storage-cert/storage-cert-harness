package korrel8r

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

type Korrel8rBrain struct {
	client             *Client
	evidence           k8s.EvidenceReader
	attachmentResource func(context.Context) (dynamic.ResourceInterface, error)
}

var _ core.Brain[k8s.K8sKey] = (*Korrel8rBrain)(nil)

func NewBrain(client *Client, evidence k8s.EvidenceReader, attachmentResource func(context.Context) (dynamic.ResourceInterface, error)) *Korrel8rBrain {
	return &Korrel8rBrain{client: client, evidence: evidence, attachmentResource: attachmentResource}
}

func (b *Korrel8rBrain) ForDiscoveryPass() core.Brain[k8s.K8sKey] {
	return &discoveryPass{Korrel8rBrain: b}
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
	return b.ForDiscoveryPass().Related(ctx, key)
}

func (b *discoveryPass) Related(ctx context.Context, key k8s.K8sKey) ([]k8s.K8sKey, error) {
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
	bound, err := b.bound(ctx, key, evidence, false)
	if err != nil || bound == nil {
		return nil, err
	}
	return []k8s.K8sKey{relatedKey(bound)}, nil
}

var errUnverifiedTarget = errors.New("unverified relationship target")

func (b *Korrel8rBrain) bound(ctx context.Context, key k8s.K8sKey, evidence k8s.Evidence, requireUID bool) (*unstructured.Unstructured, error) {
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
			return nil, fmt.Errorf("existing %s %s has no verified %s relationship: %w", r.kind.Kind, r.name, r.rule, errUnverifiedTarget)
		}
	}
	if len(results) == 0 {
		return nil, nil
	}
	var match *unstructured.Unstructured
	for i := range results {
		if !matchesTarget(key, r, &results[i], requireUID || evidence.Deleted || len(results) > 1) {
			continue
		}
		if match != nil && match.GetUID() != results[i].GetUID() {
			return nil, fmt.Errorf("multiple %s targets match UID %s", r.rule, key.UID)
		}
		match = &results[i]
	}
	if match == nil {
		return nil, fmt.Errorf("Korrel8r returned an unverified %s target for %s: %w", r.rule, key.Name, errUnverifiedTarget)
	}
	return match, nil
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
)

func relatedKey(item *unstructured.Unstructured) k8s.K8sKey {
	return k8s.K8sKey{GVK: item.GroupVersionKind(), Namespace: item.GetNamespace(), Name: item.GetName(), UID: item.GetUID()}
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

func (b *Korrel8rBrain) podVolume(ctx context.Context, namespace, name string) (*unstructured.Unstructured, error) {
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

func (b *Korrel8rBrain) claimVolume(ctx context.Context, claim k8s.Evidence, requireUID bool) (*unstructured.Unstructured, error) {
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
