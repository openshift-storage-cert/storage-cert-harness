package k8s

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/pager"
)

type observation struct {
	item            core.Item[K8sKey]
	resourceVersion string
	evidence        Evidence
	originUnknown   bool
}

type observations map[K8sKey]observation

// Snapshot refreshes observations for registered scopes without marking unobserved UIDs deleted.
func (t *K8sTracker) Snapshot(ctx context.Context) ([]core.Event[K8sKey], map[K8sKey]error) {
	t.mu.Lock()
	scopes := slices.Collect(maps.Values(t.targets))
	t.mu.Unlock()
	results := make(chan scopeSnapshot, len(scopes))
	for _, scope := range scopes {
		go func() {
			at := time.Now()
			objects, _, err := t.list(ctx, scope)
			if scope.baselineUnknown {
				for key, object := range objects {
					object.originUnknown = true
					objects[key] = object
				}
			}
			results <- scopeSnapshot{key: scope.key, objects: objects, started: at, err: err}
		}()
	}
	var events []core.Event[K8sKey]
	failures := make(map[K8sKey]error)
	for range scopes {
		result := <-results
		if result.err != nil {
			failures[result.key] = result.err
			continue
		}
		for _, object := range result.objects {
			event, recorded := t.rememberObservation(core.EventUpsert, object, false, result.started)
			if recorded {
				events = append(events, event)
			}
		}
	}
	return events, failures
}

type scopeSnapshot struct {
	key     K8sKey
	objects observations
	started time.Time
	err     error
}

func (t *K8sTracker) list(ctx context.Context, s target) (observations, string, error) {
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
			observed := t.projectObservation(item)
			objects[observed.item.Key] = observed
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
			if err := t.readInitial(ctx, scope, current); err != nil {
				historyLost = t.lookupFailed(ctx, &scope, err, historyLost)
				retry(ctx)
				continue
			}
			firstRead = false
		}
		if version == "" {
			next, rv, err := t.relist(ctx, scope, current)
			if err != nil {
				historyLost = t.lookupFailed(ctx, &scope, err, historyLost)
				retry(ctx)
				continue
			}
			current, version = next, rv
			scope.baseline = false
			scope.baselineUnknown = false
			t.setBaselineUnknown(scope.key, false)
		}
		err := t.watch(ctx, scope, current, &version, historyLost)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if apierrors.IsResourceExpired(err) || apierrors.IsGone(err) || errors.Is(err, errInvalidEvent) {
				historyLost = true
				version = ""
			}
			t.gap(ctx, scope, err, historyLost)
		}
		retry(ctx)
	}
}

func (t *K8sTracker) readInitial(ctx context.Context, scope target, current observations) error {
	item, found, err := read(ctx, scope)
	if err != nil {
		return err
	}
	if found {
		observed := t.projectObservation(item)
		observed.originUnknown = scope.baselineUnknown
		t.observeProjected(ctx, core.EventUpsert, observed, scope.baseline)
		current[observed.item.Key] = observed
	} else if scope.key.UID != "" {
		t.emit(ctx, core.Event[K8sKey]{Type: core.EventDelete, Key: scope.key, Item: core.Item[K8sKey]{Key: scope.key, State: core.StateDeleted}})
	}
	return nil
}

func (t *K8sTracker) relist(ctx context.Context, scope target, current observations) (observations, string, error) {
	next, version, err := t.list(ctx, scope)
	if err != nil {
		return nil, "", err
	}
	for key, item := range current {
		if _, found := next[key]; !found {
			t.observeProjected(ctx, core.EventDelete, item, false)
		}
	}
	for key, item := range next {
		item.originUnknown = scope.baselineUnknown
		previous, exists := current[key]
		if !exists || previous.resourceVersion != item.resourceVersion {
			t.observeProjected(ctx, core.EventUpsert, item, scope.baseline)
		}
	}
	return next, version, nil
}

func (t *K8sTracker) lookupFailed(ctx context.Context, scope *target, err error, historyLost bool) bool {
	if scope.baseline {
		historyLost = true
		scope.baseline = false
		scope.baselineUnknown = true
		t.setBaselineUnknown(scope.key, true)
	}
	t.gap(ctx, *scope, err, historyLost)
	return historyLost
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
		observed := t.projectObservation(item)
		current[key] = observed
		t.observeProjected(ctx, core.EventUpsert, observed, false)
	case watch.Deleted:
		delete(current, key)
		t.observe(ctx, core.EventDelete, item, false)
	default:
		return errInvalidEvent
	}
	return nil
}

func (t *K8sTracker) setBaselineUnknown(key K8sKey, unknown bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if scope, ok := t.targets[key]; ok {
		scope.baselineUnknown = unknown
		t.targets[key] = scope
	}
}

func (t *K8sTracker) gap(ctx context.Context, scope target, err error, historyLost bool) {
	t.emit(ctx, core.Event[K8sKey]{Type: core.EventGap, Key: scope.key, Diagnostic: fmt.Sprintf("%v: %v", scope.key, err), HistoryLost: historyLost})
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
