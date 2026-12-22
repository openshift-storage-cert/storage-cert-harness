package k8s

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	skipCleanupWaitLabel        = "storage-cert.openshift.io/skip-cleanup-wait"   // #nosec G101 -- Kubernetes label key, not a credential.
	cleanupWaitReasonAnnotation = "storage-cert.openshift.io/cleanup-wait-reason" // #nosec G101 -- Kubernetes annotation key, not a credential.
)

type Evidence struct {
	Key           K8sKey
	Relationship  *unstructured.Unstructured
	Finalizers    []string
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
	e.Finalizers = slices.Clone(e.Finalizers)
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

func (t *K8sTracker) Evidence(key K8sKey) (Evidence, bool) {
	t.evidenceMu.RLock()
	defer t.evidenceMu.RUnlock()
	evidence, ok := t.evidence[key]
	if ok {
		evidence = evidence.DeepCopy()
	}
	return evidence, ok
}

func (t *K8sTracker) FindEvidence(gvk schema.GroupVersionKind, namespace, name string) []Evidence {
	t.evidenceMu.RLock()
	defer t.evidenceMu.RUnlock()
	var matches []Evidence
	for key, value := range t.evidence {
		if key.GVK == gvk && key.Namespace == namespace && key.Name == name {
			value = value.DeepCopy()
			matches = append(matches, value)
		}
	}
	return matches
}

func (t *K8sTracker) observe(ctx context.Context, kind core.EventType, object *unstructured.Unstructured, baseline bool) {
	t.observeProjected(ctx, kind, t.projectObservation(object), baseline)
}

func (t *K8sTracker) observeProjected(ctx context.Context, kind core.EventType, observed observation, baseline bool) {
	event, recorded := t.rememberObservation(kind, observed, baseline, time.Time{})
	if recorded {
		t.emit(ctx, event)
	}
}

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
	evidence := Evidence{Key: item.Key, Finalizers: slices.Clone(object.GetFinalizers()), Labels: labels, Annotations: annotations}
	if t.projector != nil {
		t.evidenceMu.Lock()
		evidence.Relationship = t.projector.Project(object)
		t.evidenceMu.Unlock()
	}
	return observation{item: item, resourceVersion: object.GetResourceVersion(), evidence: evidence}
}

func (t *K8sTracker) rememberObservation(kind core.EventType, observed observation, baseline bool, listStarted time.Time) (core.Event[K8sKey], bool) {
	item, evidence := observed.item, observed.evidence
	t.evidenceMu.Lock()
	defer t.evidenceMu.Unlock()
	previous, hadPrevious := t.evidence[item.Key]
	if previous.Deleted || (!listStarted.IsZero() && previous.LastSeen.After(listStarted)) {
		return core.Event[K8sKey]{}, false
	}
	evidence.Deleted = kind == core.EventDelete
	evidence.Baseline = baseline || previous.Baseline
	evidence.OriginUnknown = previous.OriginUnknown || (!hadPrevious && observed.originUnknown)
	evidence.LastSeen = time.Now()
	if evidence.Deleted {
		item.State = core.StateDeleted
		if hadPrevious {
			evidence.Relationship = previous.Relationship
		}
	}
	t.evidence[item.Key] = evidence
	return core.Event[K8sKey]{Type: kind, Key: item.Key, Item: item}, true
}
