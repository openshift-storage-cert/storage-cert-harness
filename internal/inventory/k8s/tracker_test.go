package k8s

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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
	return NewTracker(client, mapper, nil)
}

func TestNamedTracking(t *testing.T) {
	closeWatch := make(chan struct{})
	deleted := make(chan struct{})
	var gets atomic.Int32
	tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(req.URL.Path, "/disk") {
			gets.Add(1)
			_, _ = fmt.Fprint(w, claim)
			return
		}
		if req.URL.Query().Get("fieldSelector") != "metadata.name=disk" {
			t.Errorf("unexpected selector %q", req.URL.RawQuery)
			http.Error(w, "invalid scope", http.StatusBadRequest)
			return
		}
		if req.URL.Query().Get("watch") == "true" {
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
	item := receive(t, ctx, events, core.EventUpsert).Item
	receiveList(t, ctx, events)
	if item.Key.UID != "uid-1" {
		t.Fatalf("unexpected tracked item: %+v", item)
	}
	receive(t, ctx, events, core.EventLookupDone)
	if gets.Load() != 1 {
		t.Fatalf("named tracking requests=%d", gets.Load())
	}
	close(deleted)
	deletedEvent := receive(t, ctx, events, core.EventDelete)
	if deletedEvent.Key != item.Key {
		t.Fatalf("deleted event = %+v", deletedEvent)
	}
}

func TestRuleBaselineAndExpiredWatchGap(t *testing.T) {
	tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Query().Get("watch") == "true" {
			status := map[string]any{"apiVersion": "v1", "kind": "Status", "status": "Failure", "reason": "Expired", "code": 410}
			w.WriteHeader(http.StatusGone)
			_ = json.NewEncoder(w).Encode(status)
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
