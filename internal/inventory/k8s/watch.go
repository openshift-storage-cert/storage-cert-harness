package k8s

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type observation struct {
	item            core.Item[K8sKey]
	resourceVersion string
	evidence        Evidence
}

// Observation carries one watch event or a complete initial list or relist.
type Observation struct {
	core.Event[K8sKey]
	Scope           K8sKey
	ResourceVersion string
	Evidence        Evidence
	list            *scopeList
}

type scopeList struct {
	items []observation
}

// list projects one scoped, paginated snapshot; used by direct reads.
func (t *K8sTracker) list(ctx context.Context, s target) ([]observation, string, error) {
	var objects []observation
	version, err := listObjects(ctx, s, func(item *unstructured.Unstructured) error {
		objects = append(objects, t.projectObservation(item))
		return nil
	})
	return objects, version, err
}

func (s target) matches(item *unstructured.Unstructured) (bool, error) {
	key := keyFor(item)
	if key.GVK != s.key.GVK || key.Namespace != s.key.Namespace || key.UID == "" || key.Name == "" || item.GetResourceVersion() == "" {
		return false, fmt.Errorf("invalid Kubernetes observation for %v", s.key)
	}
	return (s.key.Name == "" || s.key.Name == key.Name) && (s.key.UID == "" || s.key.UID == key.UID), nil
}

var errInvalidEvent = errors.New("invalid watch observation")

func olderVersion(incoming, current string) bool {
	if !decimalVersion(incoming) || !decimalVersion(current) {
		return false
	}
	incoming, current = strings.TrimLeft(incoming, "0"), strings.TrimLeft(current, "0")
	return len(incoming) < len(current) || (len(incoming) == len(current) && incoming < current)
}

func decimalVersion(version string) bool {
	return version != "" && strings.IndexFunc(version, func(r rune) bool { return r < '0' || r > '9' }) == -1
}

func resourceEvent(scope K8sKey, kind core.EventType, item observation) Observation {
	return Observation{
		Event: core.Event[K8sKey]{Type: kind, Key: item.item.Key, Item: item.item},
		Scope: scope, ResourceVersion: item.resourceVersion, Evidence: item.evidence,
	}
}

func (t *K8sTracker) emit(ctx context.Context, event Observation) bool {
	select {
	case t.events <- event:
		return true
	case <-ctx.Done():
		return false
	}
}

func retry(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
	}
}
