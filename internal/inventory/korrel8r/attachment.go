package korrel8r

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/pager"
)

var attachmentResource = attachmentKind.GroupVersion().WithResource("volumeattachments")

type discoveryPass struct {
	*Korrel8rBrain
	open          sync.Once
	resource      dynamic.ResourceInterface
	resourceErr   error
	index         sync.Once
	attachments   map[string][]*unstructured.Unstructured
	attachmentErr error
}

func (b *discoveryPass) attachmentClient(ctx context.Context) (dynamic.ResourceInterface, error) {
	b.open.Do(func() {
		if b.attachmentResource != nil {
			b.resource, b.resourceErr = b.attachmentResource(ctx)
		}
		if b.resource == nil && b.resourceErr == nil {
			b.resourceErr = fmt.Errorf("no Kubernetes VolumeAttachment client available")
		}
	})
	return b.resource, b.resourceErr
}

func (b *discoveryPass) attachmentsFor(ctx context.Context, pv string) ([]*unstructured.Unstructured, error) {
	b.index.Do(func() {
		client, err := b.attachmentClient(ctx)
		if err != nil {
			b.attachmentErr = err
			return
		}
		index := make(map[string][]*unstructured.Unstructured)
		pages := pager.New(func(ctx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
			return client.List(ctx, opts)
		})
		pages.FullListIfExpired = false
		b.attachmentErr = pages.EachListItem(ctx, metav1.ListOptions{Limit: 250}, func(object runtime.Object) error {
			item, ok := object.(*unstructured.Unstructured)
			if !ok {
				return fmt.Errorf("unexpected VolumeAttachment list item %T", object)
			}
			name, _, _ := unstructured.NestedString(item.Object, "spec", "source", "persistentVolumeName")
			if name != "" && item.GroupVersionKind() == attachmentKind {
				index[name] = append(index[name], (RelationshipProjector{}).Project(item))
			}
			return nil
		})
		if b.attachmentErr == nil {
			b.attachments = index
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
	client, err := b.attachmentClient(ctx)
	if err != nil {
		return nil, err
	}
	item, err := client.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get VolumeAttachment %s: %w", name, err)
	}
	if item.GetName() != name || !matchesAttachment(item, pv, driver, node) {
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
