package k8s

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	skipCleanupWaitLabel        = "storage-cert.openshift.io/skip-cleanup-wait"   // #nosec G101 -- Kubernetes label key, not a credential.
	cleanupWaitReasonAnnotation = "storage-cert.openshift.io/cleanup-wait-reason" // #nosec G101 -- Kubernetes annotation key, not a credential.
)

type Evidence struct {
	Relationship  *unstructured.Unstructured
	Labels        map[string]string
	Annotations   map[string]string
	Deleted       bool
	Baseline      bool
	OriginUnknown bool
	LastSeen      time.Time
}

func (e Evidence) DeepCopy() Evidence {
	if e.Relationship != nil {
		e.Relationship = e.Relationship.DeepCopy()
	}
	e.Labels = maps.Clone(e.Labels)
	e.Annotations = maps.Clone(e.Annotations)
	return e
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

// projectObservation builds an observation from a full object.
func (t *K8sTracker) projectObservation(object *unstructured.Unstructured) observation {
	item := toItem(object)
	labels := make(map[string]string)
	for _, name := range append(slices.Clone(t.labels), skipCleanupWaitLabel) {
		if value := object.GetLabels()[name]; value != "" {
			labels[name] = value
		}
	}
	annotations := make(map[string]string)
	if value := object.GetAnnotations()[cleanupWaitReasonAnnotation]; value != "" {
		annotations[cleanupWaitReasonAnnotation] = value
	}
	relationship, _ := t.projectRelationship(object)
	evidence := Evidence{Labels: labels, Annotations: annotations, Relationship: relationship}
	return observation{item: item, resourceVersion: object.GetResourceVersion(), evidence: evidence}
}

// projectMeta builds an observation from PartialObjectMetadata: only
// allowlisted labels and annotations survive, and metadata kinds never
// contribute relationship payloads.
func (t *K8sTracker) projectMeta(gvk schema.GroupVersionKind, object metav1.Object) observation {
	key := K8sKey{GVK: gvk, Namespace: object.GetNamespace(), Name: object.GetName(), UID: object.GetUID()}
	item := core.Item[K8sKey]{Key: key, Diagnostics: object.GetFinalizers()}
	if deleted := object.GetDeletionTimestamp(); deleted != nil {
		item.State = core.StateTerminating
		at := deleted.Time
		item.DeletionTimestamp = &at
	}
	labels := make(map[string]string)
	for _, name := range append(slices.Clone(t.labels), skipCleanupWaitLabel) {
		if value := object.GetLabels()[name]; value != "" {
			labels[name] = value
		}
	}
	annotations := make(map[string]string)
	if value := object.GetAnnotations()[cleanupWaitReasonAnnotation]; value != "" {
		annotations[cleanupWaitReasonAnnotation] = value
	}
	return observation{item: item, resourceVersion: object.GetResourceVersion(), evidence: Evidence{Labels: labels, Annotations: annotations}}
}

func (t *K8sTracker) projectRelationship(object *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	if t.projector == nil || object.GroupVersionKind() == (schema.GroupVersionKind{Version: "v1", Kind: "Secret"}) {
		return nil, ErrUnprojectableObject
	}
	key := keyFor(object)
	t.projectMu.Lock()
	defer t.projectMu.Unlock()
	projected := t.projector.Project(object)
	if projected == nil {
		return nil, ErrUnprojectableObject
	}
	if keyFor(projected) != key {
		return nil, fmt.Errorf("projection changed the identity of %v", key)
	}
	return projected, nil
}
