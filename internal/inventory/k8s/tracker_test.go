package k8s

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

var claimKind = schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}

const claim = `{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"namespace":"work","name":"disk","uid":"uid-1","resourceVersion":"2"},"spec":{"volumeName":"volume"},"data":{"private":"discard-me"}}`

func fixtureTracker(t *testing.T, handler http.HandlerFunc) *K8sTracker {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Version: "v1"}})
	mapper.Add(claimKind, meta.RESTScopeNamespace)
	return NewTracker(client, nil, mapper, nil)
}

func TestNamedTracking(t *testing.T) {
	closeWatch := make(chan struct{})
	deleted := make(chan struct{})
	tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		query := req.URL.Query()
		if query.Get("watch") == "true" {
			if query.Get("sendInitialEvents") == "true" {
				// Old-server emulation: initial-events parameters are rejected.
				http.Error(w, "initial events unsupported", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			select {
			case <-deleted:
				_, _ = fmt.Fprintf(w, "{\"type\":\"DELETED\",\"object\":%s}\n", claim)
				w.(http.Flusher).Flush()
			case <-req.Context().Done():
				return
			}
			select {
			case <-closeWatch:
			case <-req.Context().Done():
			}
			return
		}
		_, _ = fmt.Fprintf(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaimList","metadata":{"resourceVersion":"2"},"items":[%s]}`, claim)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	defer close(closeWatch)
	key := K8sKey{GVK: claimKind, Namespace: "work", Name: "disk"}
	events, err := tracker.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tracker.TrackObject(ctx, key); err != nil {
		t.Fatal(err)
	}
	listed := receiveList(t, ctx, events)
	if len(listed.list.items) != 1 || listed.list.items[0].item.Key.UID != "uid-1" {
		t.Fatalf("unexpected tracked item: %+v", listed)
	}
	receive(t, ctx, events, core.EventLookupDone)
	close(deleted)
	deletedEvent := receive(t, ctx, events, core.EventDelete)
	if deletedEvent.Key.Name != "disk" || deletedEvent.Key.UID != "uid-1" {
		t.Fatalf("deleted event = %+v", deletedEvent)
	}
}

func TestCollectionTracksPVCsAcrossLabelValues(t *testing.T) {
	const pvc = `{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"namespace":"work","name":%q,"uid":%q,"resourceVersion":%q,"labels":{"app":%q}}}`
	labelChanged := make(chan struct{})
	tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
		query := req.URL.Query()
		if query.Has("labelSelector") {
			t.Errorf("unexpected label selector in %s", req.URL.RawQuery)
			http.Error(w, "unexpected label selector", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if query.Get("watch") != "true" {
			fio := fmt.Sprintf(pvc, "data-fio", "uid-fio", "2", "fio")
			_, _ = fmt.Fprintf(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaimList","metadata":{"resourceVersion":"2"},"items":[%s]}`, fio)
			return
		}
		if query.Get("sendInitialEvents") == "true" {
			// Old-server emulation: initial-events parameters are rejected.
			http.Error(w, "initial events unsupported", http.StatusBadRequest)
			return
		}
		virtbench := fmt.Sprintf(pvc, "data-vb", "uid-vb", "3", "virtbench")
		_, _ = fmt.Fprintf(w, "{\"type\":\"ADDED\",\"object\":%s}\n", virtbench)
		w.(http.Flusher).Flush()
		select {
		case <-labelChanged:
		case <-req.Context().Done():
			return
		}
		relabelled := fmt.Sprintf(pvc, "data-fio", "uid-fio", "4", "other")
		_, _ = fmt.Fprintf(w, "{\"type\":\"MODIFIED\",\"object\":%s}\n", relabelled)
		w.(http.Flusher).Flush()
		<-req.Context().Done()
	})
	tracker.labels = []string{"app"}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := tracker.TrackRule(ctx, K8sRule{Namespace: "work", GVKs: []schema.GroupVersionKind{claimKind}}); err != nil {
		t.Fatal(err)
	}
	events, err := tracker.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	listed := receiveList(t, ctx, events)
	if len(listed.list.items) != 1 {
		t.Fatalf("unexpected list: %+v", listed)
	}
	fio := resourceEvent(K8sKey{}, core.EventUpsert, listed.list.items[0])
	receive(t, ctx, events, core.EventLookupDone)
	virtbench := receive(t, ctx, events, core.EventUpsert)
	for _, expected := range []struct {
		event Observation
		name  string
		label string
	}{{fio, "data-fio", "fio"}, {virtbench, "data-vb", "virtbench"}} {
		if expected.event.Key.Name != expected.name || expected.event.Evidence.Labels["app"] != expected.label {
			t.Fatalf("expected %s with app=%s, got %+v", expected.name, expected.label, expected.event)
		}
	}
	close(labelChanged)
	updated := receive(t, ctx, events, core.EventUpsert)
	if updated.Key != fio.Key || updated.Evidence.Labels["app"] != "other" {
		t.Fatalf("expected PVC %v to remain observed with app=other, got %+v", fio.Key, updated)
	}
}

func TestRuleBaselineAndExpiredWatchGap(t *testing.T) {
	tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Query().Get("watch") == "true" {
			// The watch opens, then reports the expired resource version:
			// readiness requires a live watch, so the snapshot only counts
			// once the stream is up.
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "{\"type\":\"ERROR\",\"object\":{\"apiVersion\":\"v1\",\"kind\":\"Status\",\"status\":\"Failure\",\"reason\":\"Expired\",\"code\":410}}\n")
			return
		}
		_, _ = fmt.Fprintf(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaimList","metadata":{"resourceVersion":"2"},"items":[%s]}`, claim)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	rule := K8sRule{Namespace: "work", GVKs: []schema.GroupVersionKind{claimKind}}
	if err := tracker.TrackRule(ctx, rule); err != nil {
		t.Fatal(err)
	}
	events, err := tracker.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	receiveList(t, ctx, events)
	receive(t, ctx, events, core.EventLookupDone)
	receive(t, ctx, events, core.EventGap)
}

func receive(t *testing.T, ctx context.Context, events <-chan Observation, kind core.EventType) Observation {
	t.Helper()
	select {
	case event, ok := <-events:
		if !ok || event.list != nil || event.Type != kind {
			t.Fatalf("received %+v, want event %d", event, kind)
		}
		return event
	case <-ctx.Done():
		t.Fatal("waiting for Kubernetes event:", ctx.Err())
		return Observation{}
	}
}

func receiveList(t *testing.T, ctx context.Context, events <-chan Observation) Observation {
	t.Helper()
	select {
	case event := <-events:
		if event.list == nil {
			t.Fatalf("received %+v, want a complete list", event)
		}
		return event
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return Observation{}
	}
}
