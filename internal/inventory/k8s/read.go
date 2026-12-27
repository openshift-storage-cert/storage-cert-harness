package k8s

import (
	"context"
	"errors"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/pager"
)

var ErrUnprojectableObject = errors.New("unprojectable Kubernetes object")

func (t *K8sTracker) GetObject(ctx context.Context, key K8sKey) (*unstructured.Unstructured, bool, error) {
	if key.Name == "" {
		return nil, false, fmt.Errorf("missing name for Kubernetes GET")
	}
	client, err := t.resource(key)
	if err != nil {
		return nil, false, err
	}
	item, found, err := read(ctx, target{key: key, client: client})
	if !found || err != nil {
		return nil, false, err
	}
	projected, err := t.projectRelationship(item)
	if err != nil {
		return nil, false, fmt.Errorf("project %s %s: %w", key.GVK.Kind, key.Name, err)
	}
	return projected, true, nil
}

func (t *K8sTracker) ListObjects(ctx context.Context, kind schema.GroupVersionKind, namespace string) ([]*unstructured.Unstructured, error) {
	key := K8sKey{GVK: kind, Namespace: namespace}
	client, err := t.resource(key)
	if err != nil {
		return nil, err
	}
	var objects []*unstructured.Unstructured
	_, err = listObjects(ctx, target{key: key, client: client}, func(item *unstructured.Unstructured) error {
		projected, err := t.projectRelationship(item)
		if err != nil {
			return fmt.Errorf("project %s %s: %w", kind.Kind, item.GetName(), err)
		}
		objects = append(objects, projected)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return objects, nil
}

func listObjects(ctx context.Context, s target, visit func(*unstructured.Unstructured) error) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var version string
	pages := pager.New(func(ctx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
		page, err := s.client.List(ctx, opts)
		if err != nil {
			return nil, err
		}
		rv := page.GetResourceVersion()
		if rv == "" || (version != "" && version != rv) {
			return nil, fmt.Errorf("inconsistent resource version for %v", s.key)
		}
		version = rv
		return page, nil
	})
	pages.FullListIfExpired = false
	err := pages.EachListItem(ctx, metav1.ListOptions{Limit: 250, FieldSelector: s.selector}, func(raw runtime.Object) error {
		item, ok := raw.(*unstructured.Unstructured)
		if !ok {
			return fmt.Errorf("unexpected Kubernetes list item %T", raw)
		}
		matches, err := s.matches(item)
		if !matches {
			return err
		}
		return visit(item)
	})
	return version, err
}
