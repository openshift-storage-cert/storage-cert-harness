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
	if item.Key.UID != "uid-1" {
		t.Fatalf("unexpected tracked item: %+v", item)
	}
	receive(t, ctx, events, core.EventLookupDone)
	if gets.Load() != 1 {
		t.Fatalf("named tracking requests=%d", gets.Load())
	}
	close(deleted)
	receive(t, ctx, events, core.EventDelete)
	evidence, ok := tracker.Evidence(item.Key)
	if !ok || !evidence.Deleted || evidence.Relationship != nil {
		t.Fatalf("deletion/evidence result %+v", evidence)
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
	fio := receive(t, ctx, events, core.EventUpsert).Key
	receive(t, ctx, events, core.EventLookupDone)
	virtbench := receive(t, ctx, events, core.EventUpsert).Key
	for _, expected := range []struct {
		key   K8sKey
		name  string
		label string
	}{{fio, "data-fio", "fio"}, {virtbench, "data-vb", "virtbench"}} {
		evidence, ok := tracker.Evidence(expected.key)
		if expected.key.Name != expected.name || !ok || evidence.Labels["app"] != expected.label {
			t.Fatalf("expected %s with app=%s, got %v with evidence %+v", expected.name, expected.label, expected.key, evidence)
		}
	}
	close(labelChanged)
	updated := receive(t, ctx, events, core.EventUpsert).Key
	evidence, ok := tracker.Evidence(updated)
	if updated != fio || !ok || evidence.Deleted || evidence.Labels["app"] != "other" {
		t.Fatalf("expected PVC %v to remain observed with app=other, got %v with evidence %+v", fio, updated, evidence)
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
	receive(t, ctx, events, core.EventUpsert)
	receive(t, ctx, events, core.EventGap)
}

func receive(t *testing.T, ctx context.Context, events <-chan core.Event[K8sKey], kind core.EventType) core.Event[K8sKey] {
	t.Helper()
	select {
	case event, ok := <-events:
		if !ok || event.Type != kind {
			t.Fatalf("received %+v, want event %d", event, kind)
		}
		return event
	case <-ctx.Done():
		t.Fatal("waiting for Kubernetes event:", ctx.Err())
		return core.Event[K8sKey]{}
	}
}
