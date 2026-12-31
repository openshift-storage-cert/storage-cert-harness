package k8s

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/metadata"
)

type observation struct {
	item            core.Item[K8sKey]
	resourceVersion string
	created         time.Time
	evidence        Evidence
}

type scopeSnapshot struct {
	scopes  []K8sKey
	version string
	items   []observation
}

func (s *kindStream) snapshot(ctx context.Context, scopes []K8sKey) (scopeSnapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	snapshot := scopeSnapshot{scopes: scopes}
	filter := make(map[K8sKey]bool, len(scopes))
	for _, scope := range scopes {
		filter[scope] = true
	}
	opts := metav1.ListOptions{Limit: 250}
	var namespace string
	if len(scopes) == 1 {
		namespace = scopes[0].Namespace
		if scopes[0].Name != "" {
			opts.FieldSelector = "metadata.name=" + scopes[0].Name
		}
	}
	visit := func(object metav1.Object) error {
		key := K8sKey{GVK: s.gvk, Namespace: object.GetNamespace(), Name: object.GetName(), UID: object.GetUID()}
		if !filter[key.collection()] && !filter[key.nameKey()] {
			return nil
		}
		if key.Name == "" || key.UID == "" || object.GetResourceVersion() == "" {
			return fmt.Errorf("invalid snapshot item for %s", s.gvk)
		}
		if s.meta != nil {
			snapshot.items = append(snapshot.items, s.tracker.projectMeta(s.gvk, object))
		} else {
			full := object.(*unstructured.Unstructured)
			if full.GroupVersionKind() != s.gvk {
				return fmt.Errorf("invalid snapshot kind %s for %s", full.GroupVersionKind(), s.gvk)
			}
			snapshot.items = append(snapshot.items, s.tracker.projectObservation(full))
		}
		return nil
	}
	for {
		var version, next string
		if s.meta != nil {
			var client metadata.ResourceInterface = s.meta
			if namespace != "" {
				client = s.meta.Namespace(namespace)
			}
			list, err := client.List(ctx, opts)
			if err != nil {
				return scopeSnapshot{}, err
			}
			version, next = list.ResourceVersion, list.Continue
			for i := range list.Items {
				if err := visit(&list.Items[i]); err != nil {
					return scopeSnapshot{}, err
				}
			}
		} else {
			client := s.resource.Namespace(namespace)
			list, err := client.List(ctx, opts)
			if err != nil {
				return scopeSnapshot{}, err
			}
			version, next = list.GetResourceVersion(), list.GetContinue()
			for i := range list.Items {
				if err := visit(&list.Items[i]); err != nil {
					return scopeSnapshot{}, err
				}
			}
		}
		if version == "" || (snapshot.version != "" && snapshot.version != version) {
			return scopeSnapshot{}, fmt.Errorf("inconsistent snapshot resourceVersion for %s", s.gvk)
		}
		snapshot.version = version
		if next == "" {
			return snapshot, nil
		}
		opts.Continue = next
	}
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

func retry(ctx context.Context) {
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
