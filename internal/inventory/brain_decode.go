package inventory

import (
	"encoding/json"
	"fmt"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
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
