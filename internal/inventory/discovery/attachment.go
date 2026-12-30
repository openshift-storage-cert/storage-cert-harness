package discovery

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type discoveryPass struct {
	*Brain
	index         sync.Once
	attachments   map[string][]*unstructured.Unstructured
	attachmentErr error
}

// attachmentsFor buckets VolumeAttachment candidates by PV name. Registered
// attachments come from the name-filtered stream's evidence; the LIST
// fallback covers enumeration cases that cannot compute a name (RWX
// multi-attach) — one LIST per pass, bounded by the client budget.
func (b *discoveryPass) attachmentsFor(ctx context.Context, pv string) ([]*unstructured.Unstructured, error) {
	b.index.Do(func() {
		b.attachments = make(map[string][]*unstructured.Unstructured)
		for _, evidence := range b.evidence.FindEvidence(attachmentKind, "", "") {
			if evidence.Deleted || evidence.Relationship == nil {
				continue
			}
			item := evidence.Relationship
			name, _, _ := unstructured.NestedString(item.Object, "spec", "source", "persistentVolumeName")
			if name != "" && item.GroupVersionKind() == attachmentKind {
				b.attachments[name] = append(b.attachments[name], item)
			}
		}
		if len(b.attachments) > 0 {
			return // registered targets answer from evidence
		}
		items, err := b.objects.ListObjects(ctx, attachmentKind, "")
		if err != nil {
			b.attachmentErr = err
			return
		}
		for _, item := range items {
			name, _, _ := unstructured.NestedString(item.Object, "spec", "source", "persistentVolumeName")
			if name != "" && item.GroupVersionKind() == attachmentKind {
				b.attachments[name] = append(b.attachments[name], item)
			}
		}
	})
	return b.attachments[pv], b.attachmentErr
}

func (b *discoveryPass) attachment(ctx context.Context, pv *unstructured.Unstructured, node string) ([]k8s.K8sKey, error) {
	driver, _, _ := unstructured.NestedString(pv.Object, "spec", "csi", "driver")
	modes, _, _ := unstructured.NestedStringSlice(pv.Object, "spec", "accessModes")
	multiAttach := slices.Contains(modes, "ReadWriteMany")
	if driver == "" || (node == "" && !multiAttach) {
		return nil, nil
	}

	var name string
	var targets []k8s.K8sKey
	var fastErr error
	if node != "" {
		handle, _, _ := unstructured.NestedString(pv.Object, "spec", "csi", "volumeHandle")
		if handle == "" {
			return nil, fmt.Errorf("volume %s has no CSI handle", pv.GetName())
		}
		// Standard CSI attachment names are derived from handle, driver, and node.
		name = fmt.Sprintf("csi-%x", sha256.Sum256([]byte(handle+driver+node)))
		target, err := b.namedAttachment(ctx, name, pv.GetName(), driver, node)
		fastErr = err
		if target != nil {
			targets = append(targets, relatedKey(target))
		}
		if !multiAttach && (len(targets) != 0 || fastErr != nil) {
			return targets, fastErr
		}
	}

	if !multiAttach {
		optional, err := b.attachmentOptional(ctx, driver)
		if err != nil || optional {
			return nil, err
		}
	}

	candidates, err := b.attachmentsFor(ctx, pv.GetName())
	if err != nil {
		return targets, errors.Join(fastErr, fmt.Errorf("list VolumeAttachments for PV %s: %w", pv.GetName(), err))
	}
	matchNode := node
	if multiAttach {
		matchNode = ""
	}
	seen := make(map[k8s.K8sKey]struct{}, len(targets)+len(candidates))
	for _, target := range targets {
		seen[target] = struct{}{}
	}
	for _, candidate := range candidates {
		if !matchesAttachment(candidate, pv.GetName(), driver, matchNode) {
			continue
		}
		key := relatedKey(candidate)
		if _, exists := seen[key]; !exists {
			targets = append(targets, key)
			seen[key] = struct{}{}
		}
	}
	if len(targets) == 0 && name != "" && fastErr == nil {
		if multiAttach {
			optional, err := b.attachmentOptional(ctx, driver)
			if err != nil || optional {
				return nil, err
			}
		}
		for _, item := range b.evidence.FindEvidence(attachmentKind, "", name) {
			if !item.Baseline && matchesAttachment(item.Relationship, pv.GetName(), driver, node) {
				targets = append(targets, relatedKey(item.Relationship))
			}
		}
		if len(targets) == 0 {
			// Keep watching the expected name while a required attachment is absent.
			targets = append(targets, k8s.K8sKey{GVK: attachmentKind, Name: name})
		}
	}
	return targets, fastErr
}

func (b *discoveryPass) namedAttachment(ctx context.Context, name, pv, driver, node string) (*unstructured.Unstructured, error) {
	// Prefer the admit-all stream's evidence over a per-pass GET: a live,
	// matching attachment record answers directly, and only its absence
	// falls through to the API.
	for _, evidence := range b.evidence.FindEvidence(attachmentKind, "", name) {
		if evidence.Baseline || evidence.Deleted || evidence.Relationship == nil {
			continue
		}
		if matchesAttachment(evidence.Relationship, pv, driver, node) && evidence.Relationship.GetName() == name {
			return evidence.Relationship, nil
		}
	}
	item, found, err := b.objects.GetObject(ctx, k8s.K8sKey{GVK: attachmentKind, Name: name})
	if err != nil {
		return nil, fmt.Errorf("get VolumeAttachment %s: %w", name, err)
	}
	if !found {
		return nil, nil
	}
	if !matchesAttachment(item, pv, driver, node) || item.GetName() != name {
		return nil, fmt.Errorf("unverified VolumeAttachment %s", name)
	}
	return item, nil
}

func matchesAttachment(item *unstructured.Unstructured, pv, driver, node string) bool {
	if item == nil {
		return false
	}
	ref, _, _ := unstructured.NestedString(item.Object, "spec", "source", "persistentVolumeName")
	attacher, _, _ := unstructured.NestedString(item.Object, "spec", "attacher")
	placement, _, _ := unstructured.NestedString(item.Object, "spec", "nodeName")
	return item.GroupVersionKind() == attachmentKind && item.GetName() != "" && item.GetUID() != "" &&
		item.GetNamespace() == "" && ref == pv && attacher == driver && placement != "" && (node == "" || placement == node)
}

func (b *Brain) attachmentOptional(ctx context.Context, driver string) (bool, error) {
	// Driver attach-required policy is effectively constant: retain one
	// fetch per driver name instead of one GET per pod per discovery pass.
	if optional, ok := b.driverOptionality[driver]; ok {
		return optional, nil
	}
	item, found, err := b.objects.GetObject(ctx, k8s.K8sKey{GVK: driverKind, Name: driver})
	if err != nil || !found {
		return false, err
	}
	if item.GroupVersionKind() != driverKind || item.GetName() != driver {
		return false, fmt.Errorf("unverified CSI driver %s", driver)
	}
	required, found, err := unstructured.NestedBool(item.Object, "spec", "attachRequired")
	optional := found && !required
	if err == nil {
		b.driverOptionality[driver] = optional
	}
	return optional, err
}
