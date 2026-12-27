package k8s

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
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

type confirmation struct {
	versions map[K8sKey]string
	failures map[K8sKey]error
}

func (t *K8sTracker) Confirm(ctx context.Context) confirmation {
	t.mu.Lock()
	scopes := slices.Collect(maps.Values(t.targets))
	scopes = slices.DeleteFunc(scopes, func(scope target) bool {
		collection := K8sKey{GVK: scope.key.GVK, Namespace: scope.key.Namespace}
		_, exists := t.targets[collection]
		return scope.key.Name != "" && exists
	})
	t.mu.Unlock()
	type result struct {
		scope K8sKey
		items []observation
		err   error
	}
	results := make(chan result, len(scopes))
	for _, scope := range scopes {
		go func() {
			items, _, err := t.list(ctx, scope, false)
			results <- result{scope.key, items, err}
		}()
	}
	check := confirmation{versions: make(map[K8sKey]string), failures: make(map[K8sKey]error)}
	for range scopes {
		result := <-results
		if result.err != nil {
			check.failures[result.scope] = result.err
			continue
		}
		for _, item := range result.items {
			previous := check.versions[item.item.Key]
			if previous == "" || olderVersion(previous, item.resourceVersion) {
				check.versions[item.item.Key] = item.resourceVersion
			}
		}
	}
	return check
}

func (t *K8sTracker) list(ctx context.Context, s target, project bool) ([]observation, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var version string
	var objects []observation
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
		if project {
			objects = append(objects, t.projectObservation(item))
		} else {
			objects = append(objects, observation{item: core.Item[K8sKey]{Key: keyFor(item)}, resourceVersion: item.GetResourceVersion()})
		}
		return nil
	})
	if err == nil && version == "" {
		err = fmt.Errorf("missing resource version for %v", s.key)
	}
	return objects, version, err
}

func (s target) matches(item *unstructured.Unstructured) (bool, error) {
	key := keyFor(item)
	if key.GVK != s.key.GVK || key.Namespace != s.key.Namespace || key.UID == "" || key.Name == "" || item.GetResourceVersion() == "" {
		return false, fmt.Errorf("invalid Kubernetes observation for %v", s.key)
	}
	return (s.key.Name == "" || s.key.Name == key.Name) && (s.key.UID == "" || s.key.UID == key.UID), nil
}

func (t *K8sTracker) follow(ctx context.Context, scope target) {
	version := ""
	firstRead := scope.key.Name != ""
	initialized := false
	for ctx.Err() == nil {
		if firstRead {
			if err := t.readInitial(ctx, scope); err != nil {
				t.initialLookupFailed(ctx, &scope, err)
				retry(ctx)
				continue
			}
			firstRead = false
		}
		if version == "" {
			rv, err := t.relist(ctx, scope)
			if err != nil {
				if !initialized {
					t.initialLookupFailed(ctx, &scope, err)
				} else {
					t.gap(ctx, scope, err, false)
				}
				retry(ctx)
				continue
			}
			version = rv
			initialized = true
			scope.baseline, scope.baselineUnknown = false, false
		}
		err := t.watch(ctx, scope, &version)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			historyLost := apierrors.IsResourceExpired(err) || apierrors.IsGone(err) || errors.Is(err, errInvalidEvent)
			if historyLost {
				version = ""
				scope.baselineUnknown = true
			}
			t.gap(ctx, scope, err, historyLost)
		}
		retry(ctx)
	}
}

func (t *K8sTracker) readInitial(ctx context.Context, scope target) error {
	item, found, err := read(ctx, scope)
	if err != nil {
		return err
	}
	if found {
		observed := t.projectObservation(item)
		observed.evidence.OriginUnknown = scope.baselineUnknown
		observed.evidence.Baseline = scope.baseline
		t.emit(ctx, resourceEvent(scope.key, core.EventUpsert, observed))
	} else if scope.key.UID != "" {
		t.emit(ctx, resourceEvent(scope.key, core.EventDelete, observation{item: core.Item[K8sKey]{Key: scope.key}}))
	}
	return nil
}

func (t *K8sTracker) relist(ctx context.Context, scope target) (string, error) {
	items, version, err := t.list(ctx, scope, true)
	if err != nil {
		return "", err
	}
	for i := range items {
		items[i].evidence.Baseline = scope.baseline
		items[i].evidence.OriginUnknown = scope.baselineUnknown
	}
	if !t.emit(ctx, Observation{Scope: scope.key, ResourceVersion: version, list: &scopeList{items: items}}) {
		return "", ctx.Err()
	}
	return version, nil
}

func (t *K8sTracker) initialLookupFailed(ctx context.Context, scope *target, err error) {
	scope.baseline, scope.baselineUnknown = false, true
	t.gap(ctx, *scope, err, true)
}

var errInvalidEvent = errors.New("invalid watch observation")

func (t *K8sTracker) watch(ctx context.Context, scope target, version *string) error {
	timeout := int64(90)
	stream, err := scope.client.Watch(ctx, metav1.ListOptions{
		FieldSelector: scope.selector, ResourceVersion: *version, AllowWatchBookmarks: true, TimeoutSeconds: &timeout,
	})
	if err != nil {
		return err
	}
	defer stream.Stop()
	t.emit(ctx, Observation{Event: core.Event[K8sKey]{Type: core.EventLookupDone, Key: scope.key}, Scope: scope.key})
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
			rv := item.GetResourceVersion()
			if olderVersion(rv, *version) {
				t.logger.Warn("inventory: dropped stale watch event", "scope", scope.key, "incomingVersion", rv, "cursor", *version)
				continue
			}
			if event.Type != watch.Bookmark {
				if err := t.applyWatchEvent(ctx, scope, event.Type, item); err != nil {
					return err
				}
			}
			*version = rv
		}
	}
}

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

func (t *K8sTracker) applyWatchEvent(ctx context.Context, scope target, kind watch.EventType, item *unstructured.Unstructured) error {
	matches, err := scope.matches(item)
	if err != nil {
		return fmt.Errorf("%w: %v", errInvalidEvent, err)
	}
	if !matches {
		return nil
	}
	var eventType core.EventType
	switch kind {
	case watch.Added, watch.Modified:
		eventType = core.EventUpsert
	case watch.Deleted:
		eventType = core.EventDelete
	default:
		return errInvalidEvent
	}
	if !t.emit(ctx, resourceEvent(scope.key, eventType, t.projectObservation(item))) {
		return ctx.Err()
	}
	return nil
}

func resourceEvent(scope K8sKey, kind core.EventType, item observation) Observation {
	return Observation{
		Event: core.Event[K8sKey]{Type: kind, Key: item.item.Key, Item: item.item},
		Scope: scope, ResourceVersion: item.resourceVersion, Evidence: item.evidence,
	}
}

func (t *K8sTracker) gap(ctx context.Context, scope target, err error, historyLost bool) {
	t.emit(ctx, Observation{Event: core.Event[K8sKey]{Type: core.EventGap, Key: scope.key, Diagnostic: fmt.Sprintf("%v: %v", scope.key, err), HistoryLost: historyLost}, Scope: scope.key})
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
