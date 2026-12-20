package k8s

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/pager"
)

type observations map[K8sKey]*unstructured.Unstructured

func (s target) list(ctx context.Context) (observations, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var version string
	objects := make(observations)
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
	err := pages.EachListItem(ctx, metav1.ListOptions{Limit: 250, FieldSelector: s.selector}, func(raw runtime.Object) error {
		item, ok := raw.(*unstructured.Unstructured)
		if !ok {
			return fmt.Errorf("unexpected Kubernetes list item %T", raw)
		}
		matches, err := s.matches(item)
		if matches {
			objects[keyFor(item)] = item
		}
		return err
	})
	if err == nil && version == "" {
		err = fmt.Errorf("missing resource version for %v", s.key)
	}
	return objects, version, err
}

func (s target) matches(item *unstructured.Unstructured) (bool, error) {
	key := keyFor(item)
	if key.GVK != s.key.GVK || key.Namespace != s.key.Namespace || key.UID == "" || key.Name == "" {
		return false, fmt.Errorf("invalid Kubernetes observation for %v", s.key)
	}
	return (s.key.Name == "" || s.key.Name == key.Name) && (s.key.UID == "" || s.key.UID == key.UID), nil
}

func (t *K8sTracker) follow(ctx context.Context, scope target) {
	current := make(observations)
	version := ""
	firstRead := scope.key.Name != ""
	historyLost := false
	for ctx.Err() == nil {
		if firstRead {
			item, found, err := read(ctx, scope)
			if err != nil {
				t.gap(ctx, scope, err)
				retry(ctx)
				continue
			}
			if found {
				t.observe(ctx, core.EventUpsert, item)
				current[keyFor(item)] = item
			}
			firstRead = false
		}
		if version == "" {
			next, rv, err := scope.list(ctx)
			if err != nil {
				t.gap(ctx, scope, err)
				retry(ctx)
				continue
			}
			for key, item := range current {
				if _, found := next[key]; !found {
					t.observe(ctx, core.EventDelete, item)
				}
			}
			for key, item := range next {
				if previous := current[key]; previous == nil || previous.GetResourceVersion() != item.GetResourceVersion() {
					t.observe(ctx, core.EventUpsert, item)
				}
			}
			current, version = next, rv
		}
		err := t.watch(ctx, scope, current, &version, historyLost)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			t.gap(ctx, scope, err)
			if apierrors.IsResourceExpired(err) || apierrors.IsGone(err) || errors.Is(err, errInvalidEvent) {
				historyLost = true
				version = ""
			}
		}
		retry(ctx)
	}
}

var errInvalidEvent = errors.New("invalid watch observation")

func (t *K8sTracker) watch(ctx context.Context, scope target, current observations, version *string, historyLost bool) error {
	timeout := int64(90)
	stream, err := scope.client.Watch(ctx, metav1.ListOptions{
		FieldSelector: scope.selector, ResourceVersion: *version, AllowWatchBookmarks: true, TimeoutSeconds: &timeout,
	})
	if err != nil {
		return err
	}
	defer stream.Stop()
	if !historyLost {
		t.emit(ctx, core.Event[K8sKey]{Type: core.EventLookupDone, Key: scope.key})
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, open := <-stream.ResultChan():
			if !open {
				return nil
			}
			if event.Type == watch.Error {
				return apierrors.FromObject(event.Object)
			}
			item, ok := event.Object.(*unstructured.Unstructured)
			if !ok || item.GetResourceVersion() == "" {
				return errInvalidEvent
			}
			if event.Type != watch.Bookmark {
				if err := t.applyWatchEvent(ctx, scope, current, event.Type, item); err != nil {
					return err
				}
			}
			*version = item.GetResourceVersion()
		}
	}
}

func (t *K8sTracker) applyWatchEvent(ctx context.Context, scope target, current observations, kind watch.EventType, item *unstructured.Unstructured) error {
	matches, err := scope.matches(item)
	if err != nil {
		return fmt.Errorf("%w: %v", errInvalidEvent, err)
	}
	if !matches {
		return nil
	}
	key := keyFor(item)
	switch kind {
	case watch.Added, watch.Modified:
		current[key] = item
		t.observe(ctx, core.EventUpsert, item)
	case watch.Deleted:
		delete(current, key)
		t.observe(ctx, core.EventDelete, item)
	default:
		return errInvalidEvent
	}
	return nil
}

func (t *K8sTracker) gap(ctx context.Context, scope target, err error) {
	t.emit(ctx, core.Event[K8sKey]{Type: core.EventGap, Key: scope.key, Diagnostic: fmt.Sprintf("%v: %v", scope.key, err)})
}

func (t *K8sTracker) emit(ctx context.Context, event core.Event[K8sKey]) {
	select {
	case t.events <- event:
	case <-ctx.Done():
	}
}

func retry(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
	}
}
