package k8s

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
)

func TestListRetainsOnlyFilteredSecretObservation(t *testing.T) {
	secretKind := schema.GroupVersionKind{Version: "v1", Kind: "Secret"}
	tracker := fixtureTracker(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"SecretList","metadata":{"resourceVersion":"3"},"items":[{"apiVersion":"v1","kind":"Secret","metadata":{"namespace":"work","name":"secret","uid":"secret-uid","resourceVersion":"2","labels":{"selected":"yes","ignored":"no"}},"data":{"password":"sensitive-secret"}}]}`)
	})
	tracker.mapper.(*meta.DefaultRESTMapper).Add(secretKind, meta.RESTScopeNamespace)
	tracker.projector = testProjector{}
	tracker.labels = []string{"selected"}
	key := K8sKey{GVK: secretKind, Namespace: "work"}
	client, err := tracker.resource(key)
	if err != nil {
		t.Fatal(err)
	}
	items, version, err := tracker.list(t.Context(), target{key: key, client: client})
	if err != nil || version != "3" || len(items) != 1 {
		t.Fatalf("list: version=%q items=%v err=%v", version, items, err)
	}
	for _, item := range items {
		if item.item.Key.Name != "secret" || item.resourceVersion != "2" || item.evidence.Relationship != nil || len(item.evidence.Labels) != 1 || item.evidence.Labels["selected"] != "yes" {
			t.Fatalf("unexpected filtered observation: %+v", item)
		}
		if strings.Contains(fmt.Sprintf("%+v", item), "sensitive-secret") {
			t.Fatal("secret payload retained in list state")
		}
	}
	secret := &unstructured.Unstructured{Object: map[string]any{"data": map[string]any{"password": "sensitive-secret"}}}
	secret.SetGroupVersionKind(secretKind)
	secret.SetNamespace("work")
	secret.SetName("secret")
	secret.SetUID("secret-uid")
	secret.SetResourceVersion("4")
	if err := tracker.applyWatchEvent(t.Context(), target{key: key}, watch.Added, secret); err != nil {
		t.Fatal(err)
	}
	if observed := receive(t, t.Context(), tracker.events, core.EventUpsert); observed.Evidence.Relationship != nil || strings.Contains(fmt.Sprintf("%+v", observed), "sensitive-secret") {
		t.Fatalf("secret payload retained in watch state: %+v", observed)
	}
}

func TestRelistDeletionPreservesEvidence(t *testing.T) {
	var lists atomic.Int32
	tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Query().Get("watch") == "true" {
			http.Error(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Expired","code":410}`, http.StatusGone)
			return
		}
		if req.URL.Query().Get("continue") == "unfinished" {
			http.Error(w, `{"apiVersion":"v1","kind":"Status","reason":"InternalError","code":500}`, http.StatusInternalServerError)
			return
		}
		switch lists.Add(1) {
		case 1:
			_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaimList","metadata":{"resourceVersion":"2"},"items":[{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"namespace":"work","name":"disk","uid":"uid-1","resourceVersion":"2"},"field":"relationship"}]}`)
		case 2:
			_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaimList","metadata":{"resourceVersion":"3","continue":"unfinished"},"items":[]}`)
		default:
			_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaimList","metadata":{"resourceVersion":"4"},"items":[{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"namespace":"work","name":"new","uid":"uid-2","resourceVersion":"4"}}]}`)
		}
	})
	tracker.projector = testProjector{}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := tracker.TrackRule(ctx, K8sRule{Namespace: "work", GVKs: []schema.GroupVersionKind{claimKind}}); err != nil {
		t.Fatal(err)
	}
	events, err := tracker.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	execution := &ExecutionInventory{id: "attempt", ledger: newExecutionLedger()}
	first := receiveList(t, ctx, events)
	execution.applyList(first)
	receive(t, ctx, events, core.EventGap)
	receive(t, ctx, events, core.EventGap)
	if record := execution.ledger.resources[first.list.items[0].item.Key]; record.item.State == core.StateDeleted {
		t.Fatal("incomplete relist changed the ledger")
	}
	relist := receiveList(t, ctx, events)
	if len(relist.list.items) != 1 || !relist.list.items[0].evidence.OriginUnknown {
		t.Fatalf("relist attributed an object created during lost history: %+v", relist)
	}
	execution.applyList(relist)
	record := execution.ledger.resources[first.list.items[0].item.Key]
	if record.item.State != core.StateDeleted || !record.evidence.Baseline || record.evidence.Relationship == nil ||
		record.evidence.Relationship.Object["field"] != "relationship" {
		t.Fatalf("lost relationship evidence: %+v", record)
	}
}

func TestWatchDropsAndLogsStaleEventThenResumes(t *testing.T) {
	var watches atomic.Int32
	var logs bytes.Buffer
	tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Query().Get("watch") != "true" {
			_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaimList","metadata":{"resourceVersion":"100"},"items":[]}`)
			return
		}
		if watches.Add(1) == 1 {
			if rv := req.URL.Query().Get("resourceVersion"); rv != "100" {
				t.Errorf("first watch from %q, want 100", rv)
			}
			for _, rv := range []string{"110", "105"} {
				_, _ = fmt.Fprintf(w, "{\"type\":\"MODIFIED\",\"object\":%s}\n", strings.Replace(claim, `"resourceVersion":"2"`, `"resourceVersion":"`+rv+`"`, 1))
			}
			return
		}
		if rv := req.URL.Query().Get("resourceVersion"); rv != "110" {
			t.Errorf("resumed watch from %q, want 110", rv)
		}
		_, _ = fmt.Fprintf(w, "{\"type\":\"MODIFIED\",\"object\":%s}\n", strings.Replace(claim, `"resourceVersion":"2"`, `"resourceVersion":"112"`, 1))
		w.(http.Flusher).Flush()
		<-req.Context().Done()
	})
	tracker.logger = slog.New(slog.NewTextHandler(&logs, nil))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := tracker.TrackRule(ctx, K8sRule{Namespace: "work", GVKs: []schema.GroupVersionKind{claimKind}}); err != nil {
		t.Fatal(err)
	}
	events, err := tracker.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	receiveList(t, ctx, events)
	receive(t, ctx, events, core.EventLookupDone)
	if event := receive(t, ctx, events, core.EventUpsert); event.ResourceVersion != "110" {
		t.Fatalf("first event = %+v", event)
	}
	receive(t, ctx, events, core.EventLookupDone)
	if event := receive(t, ctx, events, core.EventUpsert); event.ResourceVersion != "112" {
		t.Fatalf("resumed event = %+v", event)
	}
	cancel()
	for range events {
	}
	if log := logs.String(); !strings.Contains(log, "level=WARN") || !strings.Contains(log, "incomingVersion=105 cursor=110") {
		t.Fatalf("no stale event warning: %s", log)
	}
}

func TestFailedInitialListMarksRetryObjectsUnknown(t *testing.T) {
	var lists atomic.Int32
	tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Query().Get("watch") == "true" {
			w.(http.Flusher).Flush()
			<-req.Context().Done()
			return
		}
		if lists.Add(1) == 1 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintf(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaimList","metadata":{"resourceVersion":"2"},"items":[%s]}`, claim)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := tracker.TrackRule(ctx, K8sRule{Namespace: "work", GVKs: []schema.GroupVersionKind{claimKind}}); err != nil {
		t.Fatal(err)
	}
	events, err := tracker.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if gap := receive(t, ctx, events, core.EventGap); !gap.HistoryLost {
		t.Fatalf("missing lost history: %+v", gap)
	}
	evidence := receiveList(t, ctx, events).list.items[0].evidence
	if evidence.Baseline || !evidence.OriginUnknown {
		t.Fatalf("retry did not preserve unknown origin: %+v", evidence)
	}
}

func TestFailedInitialReadMarksRetryObjectUnknown(t *testing.T) {
	var reads atomic.Int32
	tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(req.URL.Path, "/disk") {
			if reads.Add(1) == 1 {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, claim)
			return
		}
		if req.URL.Query().Get("watch") == "true" {
			w.(http.Flusher).Flush()
			<-req.Context().Done()
			return
		}
		_, _ = fmt.Fprintf(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaimList","metadata":{"resourceVersion":"2"},"items":[%s]}`, claim)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	key := K8sKey{GVK: claimKind, Namespace: "work", Name: "disk"}
	if err := tracker.TrackObject(ctx, key); err != nil {
		t.Fatal(err)
	}
	events, err := tracker.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if gap := receive(t, ctx, events, core.EventGap); !gap.HistoryLost {
		t.Fatalf("missing lost history: %+v", gap)
	}
	evidence := receive(t, ctx, events, core.EventUpsert).Evidence
	if evidence.Baseline || !evidence.OriginUnknown {
		t.Fatalf("retry did not preserve unknown origin: %+v", evidence)
	}
}

func TestOpaqueVersionsWarnOnceAndStillReachConsumers(t *testing.T) {
	var logs bytes.Buffer
	tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Query().Get("watch") != "true" {
			_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaimList","metadata":{"resourceVersion":"cursor-a"},"items":[]}`)
			return
		}
		for _, rv := range []string{"object-z", "object-a"} {
			_, _ = fmt.Fprintf(w, "{\"type\":\"MODIFIED\",\"object\":%s}\n", strings.Replace(claim, `"resourceVersion":"2"`, `"resourceVersion":"`+rv+`"`, 1))
		}
		w.(http.Flusher).Flush()
		<-req.Context().Done()
	})
	tracker.logger = slog.New(slog.NewTextHandler(&logs, nil))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := tracker.TrackRule(ctx, K8sRule{Namespace: "work", GVKs: []schema.GroupVersionKind{claimKind}}); err != nil {
		t.Fatal(err)
	}
	events, err := tracker.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	receiveList(t, ctx, events)
	receive(t, ctx, events, core.EventLookupDone)
	for _, rv := range []string{"object-z", "object-a"} {
		if event := receive(t, ctx, events, core.EventUpsert); event.ResourceVersion != rv {
			t.Fatalf("expected version %s, got %+v", rv, event)
		}
	}
	cancel()
	for range events {
	}
	log := logs.String()
	if strings.Count(log, "ordering guard disabled") != 1 || !strings.Contains(log, "rv=cursor-a") {
		t.Fatalf("expected one warning for the scope: %s", log)
	}
}
