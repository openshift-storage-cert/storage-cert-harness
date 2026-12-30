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
	stream, err := tracker.streamFor(secretKind)
	if err != nil {
		t.Fatal(err)
	}
	stream.addNamespace(t.Context(), "work")
	if err := stream.applyLive(t.Context(), watch.Event{Type: watch.Added, Object: secret}); err != nil {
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
			// The watch opens, then reports the expired resource version;
			// readiness requires a live watch before the snapshot counts.
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "{\"type\":\"ERROR\",\"object\":{\"apiVersion\":\"v1\",\"kind\":\"Status\",\"status\":\"Failure\",\"reason\":\"Expired\",\"code\":410}}\n")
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
	receive(t, ctx, events, core.EventLookupDone)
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
		if req.URL.Query().Get("sendInitialEvents") == "true" {
			// Old-server emulation: initial-events parameters are rejected.
			http.Error(w, "initial events unsupported", http.StatusBadRequest)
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

func TestStartupSyncFailureRetriesSilently(t *testing.T) {
	var lists atomic.Int32
	tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		query := req.URL.Query()
		if query.Get("watch") == "true" {
			if query.Get("sendInitialEvents") == "true" {
				// Old-server emulation: initial-events parameters are rejected.
				http.Error(w, "initial events unsupported", http.StatusBadRequest)
				return
			}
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
	listed := receiveList(t, ctx, events)
	// The tightened gate: startup failures retry silently (no gap may
	// satisfy readiness) and the successful retry yields a clean baseline.
	if evidence := listed.list.items[0].evidence; !evidence.Baseline || evidence.OriginUnknown {
		t.Fatalf("retry did not produce a clean baseline: %+v", evidence)
	}
	receive(t, ctx, events, core.EventLookupDone)
}

// startupFactory is a no-op discovery factory for in-package tests; the real
// factory lives in internal/inventory/discovery, which imports this package.
type startupFactory struct{}

func (startupFactory) Projector() RelationshipProjector { return nil }
func (startupFactory) Brain(EvidenceReader, ObjectReader) BrainFactory {
	return startupBrain{}
}

type startupBrain struct{}

func (startupBrain) Pass() core.Brain[K8sKey] { return startupPass{} }

type startupPass struct{}

func (startupPass) Related(context.Context, K8sKey) ([]K8sKey, error) { return nil, nil }

// TestStartupDeadlineFailsAttempt pins ADR-0024: a kind whose API stays
// unavailable fails the attempt with the pending scopes named, instead of
// blocking the readiness gate forever.
func TestStartupDeadlineFailsAttempt(t *testing.T) {
	previous := startupSyncTimeout
	startupSyncTimeout = 300 * time.Millisecond
	t.Cleanup(func() { startupSyncTimeout = previous })
	tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		http.Error(w, "denied", http.StatusForbidden)
	})
	tracker.mapper.(*meta.DefaultRESTMapper).Add(namespaceKind, meta.RESTScopeRoot)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := tracker.TrackRule(ctx, K8sRule{Namespace: "work", GVKs: []schema.GroupVersionKind{claimKind}}); err != nil {
		t.Fatal(err)
	}
	discovered := WorkloadDiscovery{Kinds: []schema.GroupVersionKind{claimKind}}
	_, err := BeginExecution(ctx, tracker, "attempt", []string{"work"}, startupFactory{}, "", discovered)
	if err == nil {
		t.Fatal("expected the startup deadline to fail the attempt")
	}
	if !strings.Contains(err.Error(), "pending scopes") ||
		!strings.Contains(err.Error(), "Namespace//work") ||
		!strings.Contains(err.Error(), "PersistentVolumeClaim/work/") {
		t.Fatalf("expected pending scopes in the error, got: %v", err)
	}
}

// TestStartupRequiresLiveWatch pins review-round-2 P1-1: a cluster whose
// LIST works but whose WATCH is forbidden must never open the readiness
// gate — the snapshot is only published once the watch is live.
func TestStartupRequiresLiveWatch(t *testing.T) {
	previous := startupSyncTimeout
	startupSyncTimeout = 300 * time.Millisecond
	t.Cleanup(func() { startupSyncTimeout = previous })
	tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Query().Get("watch") == "true" {
			http.Error(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Forbidden","message":"persistentvolumeclaims is forbidden","code":403}`, http.StatusForbidden)
			return
		}
		_, _ = fmt.Fprintf(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaimList","metadata":{"resourceVersion":"2"},"items":[%s]}`, claim)
	})
	tracker.mapper.(*meta.DefaultRESTMapper).Add(namespaceKind, meta.RESTScopeRoot)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := tracker.TrackRule(ctx, K8sRule{Namespace: "work", GVKs: []schema.GroupVersionKind{claimKind}}); err != nil {
		t.Fatal(err)
	}
	discovered := WorkloadDiscovery{Kinds: []schema.GroupVersionKind{claimKind}}
	execution, err := BeginExecution(ctx, tracker, "attempt", []string{"work"}, startupFactory{}, "", discovered)
	if err == nil {
		execution.Close()
		t.Fatal("expected the forbidden watch to block startup")
	}
	if !strings.Contains(err.Error(), "Forbidden") {
		t.Fatalf("expected the watch error in the startup message, got: %v", err)
	}
}

// TestRelistDoesNotReapplyBaseline pins review-round-2 P1-2: baseline is a
// one-time decision. A resource first seen on a LATER relist (here after a
// history-lost gap) is live evidence, not pre-existing, even though its
// scope was registered before startup.
func TestRelistDoesNotReapplyBaseline(t *testing.T) {
	var lists atomic.Int32
	tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Query().Get("watch") == "true" {
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "{\"type\":\"ERROR\",\"object\":{\"apiVersion\":\"v1\",\"kind\":\"Status\",\"status\":\"Failure\",\"reason\":\"Expired\",\"message\":\"resource version expired\",\"code\":410}}\n")
			return
		}
		// The initial snapshot is empty; the claim only appears later.
		if lists.Add(1) == 1 {
			_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaimList","metadata":{"resourceVersion":"2"},"items":[]}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaimList","metadata":{"resourceVersion":"4"},"items":[%s]}`, claim)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := tracker.TrackRule(ctx, K8sRule{Namespace: "work", GVKs: []schema.GroupVersionKind{claimKind}}); err != nil {
		t.Fatal(err)
	}
	events, err := tracker.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	first := receiveList(t, ctx, events)
	if evidence := first.list.items; len(evidence) != 0 {
		t.Fatalf("expected an empty initial snapshot, got %+v", evidence)
	}
	// The scope registered before Start: the first snapshot consumed its
	// baseline. The relist below sees the claim for the first time — it
	// must be live evidence (OriginUnknown, from the expired watch), never
	// baseline, or cleanup would silently skip it.
	for {
		var event Observation
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case event = <-events:
		}
		if event.list == nil || len(event.list.items) == 0 {
			continue // lookup-done and gap events flow between snapshots
		}
		evidence := event.list.items[0].evidence
		if evidence.Baseline {
			t.Fatal("relist marked a newly seen resource as baseline")
		}
		if !evidence.OriginUnknown {
			t.Fatal("expected origin-unknown on a history-lost relist")
		}
		return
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
		if req.URL.Query().Get("sendInitialEvents") == "true" {
			// Old-server emulation: initial-events parameters are rejected.
			http.Error(w, "initial events unsupported", http.StatusBadRequest)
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
