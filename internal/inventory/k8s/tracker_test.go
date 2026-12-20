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
	return NewTracker(client, mapper)
}

func TestNamedTrackingAndOneShotRead(t *testing.T) {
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
	item, found, err := tracker.Get(ctx, key)
	if err != nil || !found || item.Key.UID != "uid-1" {
		t.Fatalf("GET returned %+v, found=%v, err=%v", item, found, err)
	}
	events, err := tracker.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-events:
		t.Fatalf("one-shot read emitted %+v", event)
	default:
	}
	if _, ok := tracker.Evidence(item.Key); ok {
		t.Fatal("one-shot read retained relationship evidence")
	}
	ledger := core.NewMemoryLedger[K8sKey]()
	orch := core.NewOrchestrator(tracker, nil, ledger)
	if err := orch.TrackObject(ctx, key); err != nil {
		t.Fatal(err)
	}
	first := receive(t, ctx, events, core.EventUpsert)
	orch.Apply(first)
	orch.Apply(receive(t, ctx, events, core.EventLookupDone))
	if gets.Load() != 2 || orch.IsClean() {
		t.Fatalf("named tracking requests=%d, clean=%v", gets.Load(), orch.IsClean())
	}
	close(deleted)
	orch.Apply(receive(t, ctx, events, core.EventDelete))
	evidence, ok := tracker.Evidence(item.Key)
	if !ok || !evidence.Deleted || evidence.Object.Object["data"] != nil || !orch.IsClean() {
		t.Fatalf("deletion/evidence result %+v, clean=%v", evidence, orch.IsClean())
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
	ledger := core.NewMemoryLedger[K8sKey]()
	orch := core.NewOrchestrator(tracker, nil, ledger)
	orch.ExpectLookup(K8sKey{GVK: claimKind, Namespace: "work"})
	events, err := orch.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	orch.Apply(receive(t, ctx, events, core.EventUpsert))
	orch.Apply(receive(t, ctx, events, core.EventGap))
	if len(orch.Gaps()) != 1 || orch.IsClean() {
		t.Fatal("failed watch reported complete coverage")
	}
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
