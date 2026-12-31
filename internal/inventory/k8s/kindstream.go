package k8s

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
)

var fullObjectKinds = map[schema.GroupVersionKind]bool{
	{Version: "v1", Kind: "PersistentVolumeClaim"}:                            true,
	{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshot"}: true,
}

type kindStream struct {
	tracker    *K8sTracker
	gvk        schema.GroupVersionKind
	namespaced bool
	gvr        schema.GroupVersionResource
	resource   dynamic.NamespaceableResourceInterface
	meta       metadata.Getter
	ready      chan struct{}
	parent     ParentReference

	// The tracker lock orders route delivery, coverage loss, and cursor publication.
	cursor    string
	lastError error
}

func (t *K8sTracker) newStream(gvk schema.GroupVersionKind) (*kindStream, error) {
	mapping, err := t.mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return nil, err
	}
	s := &kindStream{
		tracker: t, gvk: gvk, gvr: mapping.Resource, ready: make(chan struct{}),
		namespaced: mapping.Scope.Name() == meta.RESTScopeNameNamespace,
		resource:   t.client.Resource(mapping.Resource),
		parent:     t.watchRules[gvk],
	}
	if s.parent == nil && !fullObjectKinds[gvk] && t.meta != nil {
		s.meta = t.meta.Resource(mapping.Resource)
	}
	return s, nil
}

func (s *kindStream) follow(ctx context.Context) {
	var version string
	opened, lost := false, false
	for ctx.Err() == nil {
		if version == "" {
			var err error
			version, err = s.startingVersion(ctx)
			if err != nil {
				s.failed(err)
				retry(ctx)
				continue
			}
		}
		timeout := int64(1800 + rand.IntN(1500))
		opts := metav1.ListOptions{ResourceVersion: version, AllowWatchBookmarks: true, TimeoutSeconds: &timeout}
		stream, err := s.openWatch(ctx, opts)
		if err == nil {
			s.tracker.mu.Lock()
			if lost {
				s.signalLossLocked("watch history lost")
				lost = false
			}
			s.cursor = version
			if !opened {
				close(s.ready)
				opened = true
			}
			s.tracker.mu.Unlock()
			version, err = s.drain(ctx, stream, version)
		}
		if apierrors.IsResourceExpired(err) || apierrors.IsGone(err) || errors.Is(err, errInvalidEvent) {
			s.tracker.mu.Lock()
			s.signalLossLocked("watch history lost")
			s.cursor = ""
			s.tracker.mu.Unlock()
			version, lost = "", true
		}
		if err != nil && ctx.Err() == nil {
			s.failed(err)
			s.tracker.logger.Debug("inventory watch interrupted", "kind", s.gvk, "err", err)
		}
		retry(ctx)
	}
}

func (s *kindStream) failed(err error) {
	s.tracker.mu.Lock()
	s.lastError = err
	s.tracker.mu.Unlock()
}

func (s *kindStream) startingVersion(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	opts := metav1.ListOptions{Limit: 1}
	var version string
	if s.meta != nil {
		list, err := s.meta.List(ctx, opts)
		if err != nil {
			return "", err
		}
		version = list.ResourceVersion
	} else {
		list, err := s.resource.List(ctx, opts)
		if err != nil {
			return "", err
		}
		version = list.GetResourceVersion()
	}
	if version == "" || version == "0" {
		return "", fmt.Errorf("missing current resourceVersion for %s", s.gvk)
	}
	return version, nil
}

func (s *kindStream) openWatch(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
	if s.meta != nil {
		return s.meta.Watch(ctx, opts)
	}
	return s.resource.Watch(ctx, opts)
}

func (s *kindStream) drain(ctx context.Context, stream watch.Interface, version string) (string, error) {
	defer stream.Stop()
	for {
		select {
		case <-ctx.Done():
			return version, ctx.Err()
		case event, ok := <-stream.ResultChan():
			if !ok {
				return version, nil
			}
			if event.Type == watch.Error {
				return version, apierrors.FromObject(event.Object)
			}
			object, ok := event.Object.(metav1.Object)
			if !ok || object.GetResourceVersion() == "" {
				return version, errInvalidEvent
			}
			rv := object.GetResourceVersion()
			if olderVersion(rv, version) {
				continue
			}
			switch event.Type {
			case watch.Bookmark:
				s.tracker.mu.Lock()
				s.cursor = rv
				s.tracker.mu.Unlock()
			case watch.Added, watch.Modified, watch.Deleted:
				if err := s.deliver(object, event.Type == watch.Deleted); err != nil {
					return version, err
				}
			default:
				return version, errInvalidEvent
			}
			version = rv
		}
	}
}

func (s *kindStream) deliver(object metav1.Object, deleted bool) error {
	key := K8sKey{GVK: s.gvk, Namespace: object.GetNamespace(), Name: object.GetName(), UID: object.GetUID()}
	if key.Name == "" || key.UID == "" || s.namespaced != (key.Namespace != "") {
		return errInvalidEvent
	}
	full, fullObject := object.(*unstructured.Unstructured)
	if s.meta == nil && (!fullObject || full.GroupVersionKind() != s.gvk) {
		return errInvalidEvent
	}

	t := s.tracker
	var parent K8sKey
	if s.parent != nil {
		parent = s.parent(full)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	collection, named := t.routes[key.collection()], t.routes[key.nameKey()]
	related := parent.Name != "" && len(t.relatedAttempts) > 0
	if len(collection)+len(named) > 0 || related {
		item := t.projectMeta(s.gvk, object)
		if s.meta == nil {
			item = t.projectObservation(full)
		}
		if deleted {
			item.item.State = core.StateDeleted
		}
		for e := range collection {
			e.deliver(item, key.collection())
		}
		for e := range named {
			if _, duplicate := collection[e]; !duplicate {
				e.deliver(item, key.nameKey())
			}
		}
		if related {
			event := relatedEvent{parent: parent, item: item, expires: time.Now().Add(relatedEventLifetime)}
			for attempt := range t.relatedAttempts {
				select {
				case attempt.relatedEvents <- event:
				default:
				}
			}
		}
	}
	s.cursor = object.GetResourceVersion()
	return nil
}

func (s *kindStream) signalLossLocked(reason string) {
	if s.parent != nil {
		for attempt := range s.tracker.relatedAttempts {
			attempt.recordLoss(scopeLoss{scope: K8sKey{GVK: s.gvk}, reason: reason, watchOnly: true})
		}
	}
	for scope, attempts := range s.tracker.routes {
		if scope.GVK == s.gvk {
			for attempt := range attempts {
				attempt.coverageLoss(scope, reason)
			}
		}
	}
}

func (t *K8sTracker) covered(kind schema.GroupVersionKind, version string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	cursor := t.streams[kind].cursor
	return cursor == version || (decimalVersion(cursor) && decimalVersion(version) && !olderVersion(cursor, version))
}
