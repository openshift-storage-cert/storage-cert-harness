package k8s

import (
	"context"
	"fmt"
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
	current := make(observations)
	if err := tracker.applyWatchEvent(t.Context(), target{key: key}, current, watch.Added, secret); err != nil {
		t.Fatal(err)
	}
	if observed := current[keyFor(secret)]; observed.evidence.Relationship != nil || strings.Contains(fmt.Sprintf("%+v", observed), "sensitive-secret") {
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
		if lists.Add(1) == 1 {
			_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaimList","metadata":{"resourceVersion":"2"},"items":[{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"namespace":"work","name":"disk","uid":"uid-1","resourceVersion":"2"},"field":"relationship"}]}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaimList","metadata":{"resourceVersion":"3"},"items":[]}`)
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
	added := receive(t, ctx, events, core.EventUpsert)
	receive(t, ctx, events, core.EventGap)
	deleted := receive(t, ctx, events, core.EventDelete)
	if deleted.Item.Key != added.Item.Key || deleted.Item.State != core.StateDeleted {
		t.Fatalf("unexpected deletion: %+v", deleted)
	}
	evidence, ok := tracker.Evidence(added.Item.Key)
	if !ok || !evidence.Deleted || !evidence.Baseline || evidence.Relationship == nil || evidence.Relationship.Object["field"] != "relationship" {
		t.Fatalf("lost relationship evidence: %+v", evidence)
	}
}

func TestSnapshotDoesNotOverwriteNewerWatch(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
		close(started)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaimList","metadata":{"resourceVersion":"2"},"items":[{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"namespace":"work","name":"disk","uid":"uid-1","resourceVersion":"2"},"field":"stale"}]}`)
	})
	tracker.projector = testProjector{}
	if err := tracker.TrackRule(t.Context(), K8sRule{Namespace: "work", GVKs: []schema.GroupVersionKind{claimKind}}); err != nil {
		t.Fatal(err)
	}
	done := make(chan []core.Event[K8sKey], 1)
	go func() {
		events, _ := tracker.Snapshot(t.Context())
		done <- events
	}()
	<-started
	newer := &unstructured.Unstructured{Object: map[string]any{"field": "newer"}}
	newer.SetGroupVersionKind(claimKind)
	newer.SetNamespace("work")
	newer.SetName("disk")
	newer.SetUID("uid-1")
	newer.SetResourceVersion("3")
	tracker.rememberObservation(core.EventUpsert, tracker.projectObservation(newer), false, time.Time{})
	close(release)
	if events := <-done; len(events) != 0 {
		t.Fatalf("stale snapshot emitted events: %+v", events)
	}
	evidence, ok := tracker.Evidence(keyFor(newer))
	if !ok || evidence.Relationship.Object["field"] != "newer" {
		t.Fatalf("newer observation was overwritten: %+v", evidence)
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
	item := receive(t, ctx, events, core.EventUpsert).Item
	evidence, ok := tracker.Evidence(item.Key)
	if !ok || evidence.Baseline || !evidence.OriginUnknown {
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
	item := receive(t, ctx, events, core.EventUpsert).Item
	evidence, ok := tracker.Evidence(item.Key)
	if !ok || evidence.Baseline || !evidence.OriginUnknown {
		t.Fatalf("retry did not preserve unknown origin: %+v", evidence)
	}
}
