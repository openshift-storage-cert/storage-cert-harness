package inventory

import (
	"encoding/json"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
)

// Decode reads a serialized object from its collection.
func Decode(kind schema.GroupVersionKind, data []byte, executionLabels ...string) (Object, error) {
	source := newSource(kind)
	if err := json.Unmarshal(data, source); err != nil {
		return Object{}, err
	}
	if got := source.GetObjectKind().GroupVersionKind(); got != kind {
		return Object{}, fmt.Errorf("expected %s, received %s", kind, got)
	}
	obj, err := fromTyped(kind, source, executionLabels...)
	if err == nil {
		err = interpretFields(&obj)
	}
	return obj, err
}

// FromObject captures inventory from a typed or unstructured object using its collection kind.
func FromObject(kind schema.GroupVersionKind, source runtime.Object, executionLabels ...string) (Object, error) {
	obj, err := observeObject(kind, source, executionLabels...)
	if err == nil {
		err = interpretFields(&obj)
	}
	return obj, err
}

// kubernetesTranslator adapts tracker callbacks before they enter the execution queue.
type kubernetesTranslator struct{ *Coordinator }

func (t kubernetesTranslator) Observe(event watch.EventType, item Object, baseline bool, at time.Time) error {
	if err := interpretFields(&item); err != nil {
		return err
	}
	return t.Coordinator.Observe(ResourceEventType(event), item.LedgerData(), baseline, at)
}

func (t kubernetesTranslator) Missing(ref corev1.ObjectReference, at time.Time) error {
	return t.Coordinator.Missing(featureResource(ref), at)
}

func (t kubernetesTranslator) MarkGap(kind schema.GroupVersionKind, reason string) {
	t.Coordinator.MarkGap(kubernetesKind(kind), reason)
}

func (t kubernetesTranslator) AcceptLookup(target TrackedLookup, item Object, baseline bool, previous types.UID) (Object, bool, error) {
	data, accepted, err := t.acceptLookup(target.Token, item.LedgerData(), baseline, string(previous))
	if !accepted || err != nil {
		return Object{}, false, err
	}
	item.Relationships = data.Relationships
	return item, true, nil
}
