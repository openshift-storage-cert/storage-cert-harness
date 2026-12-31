package k8s

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type blockedDiscovery struct{ entered chan struct{} }

func (b blockedDiscovery) Supports(kind schema.GroupVersionKind) bool { return kind == claimKind }

func (b blockedDiscovery) Pass() DiscoveryPass { return b }

func (b blockedDiscovery) Related(ctx context.Context, _ K8sKey) (DiscoveryResult, error) {
	close(b.entered)
	<-ctx.Done()
	return DiscoveryResult{}, ctx.Err()
}

func TestCleanupRechecksWhileDiscoveryAndAnotherLifecycleReadAreBlocked(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	heldStarted := make(chan struct{})
	recheckStarted := make(chan struct{})
	releaseRecheck := make(chan struct{})
	var diskReads atomic.Int32
	var diskGone atomic.Bool
	tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/api/v1/persistentvolumes/held":
			close(heldStarted)
			<-req.Context().Done()
		case "/api/v1/persistentvolumes/disk":
			if diskReads.Add(1) == 2 {
				close(recheckStarted)
				select {
				case <-releaseRecheck:
				case <-req.Context().Done():
					return
				}
			}
			if diskGone.Load() {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"NotFound","code":404,"details":{"name":"disk"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"PersistentVolume","metadata":{"name":"disk","uid":"disk-uid","resourceVersion":"11"}}`)
		default:
			t.Errorf("unexpected API request: %s", req.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	})

	e := &ExecutionInventory{
		ctx: ctx, cancel: cancel, id: "attempt", tracker: tracker, logger: slog.Default(),
		inbox: make(chan func(*executionLoop), 16), discoveryJobs: make(chan inventoryJob), lifecycleJobs: make(chan inventoryJob),
	}
	l := ledgerLoop()
	l.ExecutionInventory = e
	l.passPending = make(map[jobKey]bool)
	brain := blockedDiscovery{entered: make(chan struct{})}
	pod := K8sKey{GVK: schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, Namespace: "work", Name: "pod", UID: "pod"}
	l.enqueue(jobKey{kind: jobDiscover, key: pod})
	kind := schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolume"}
	held := K8sKey{GVK: kind, Name: "held", UID: "held-uid"}
	l.observe(observation{item: core.Item[K8sKey]{Key: held}}, true)
	e.workers.Go(func() { l.run(20 * time.Millisecond) })
	e.workers.Go(func() { e.workDiscovery(brain) })
	for range lifecycleWorkerCount {
		e.workers.Go(func() { e.workReads(e.lifecycleJobs, e.readJob) })
	}
	defer e.Close()

	wait := func(ch <-chan struct{}, name string) {
		t.Helper()
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", name)
		}
	}
	wait(brain.entered, "blocked discovery")
	e.submit(ctx, (*executionLoop).startCleanup)
	wait(heldStarted, "first PV's blocked lifecycle read")

	disk := K8sKey{GVK: kind, Name: "disk", UID: "disk-uid"}
	e.submit(ctx, func(l *executionLoop) {
		l.observe(observation{item: core.Item[K8sKey]{Key: disk}, resourceVersion: "10"}, true)
	})
	wait(recheckStarted, "second PV's cleanup recheck")

	diskGone.Store(true)
	select {
	case <-time.After(60 * time.Millisecond):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got := diskReads.Load(); got != 2 {
		t.Fatalf("cleanup ticks duplicated the in-flight read: got %d reads, want 2", got)
	}
	close(releaseRecheck)

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		evidence, found := e.Evidence(disk)
		if found && evidence.Deleted {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("ledger did not confirm the deletion while both other jobs were blocked")
		case <-ticker.C:
		}
	}
}

func TestCleanupSnapshotRetriesWhileDiscoveryIsBlocked(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var lists atomic.Int32
	tracker := fixtureTracker(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet || req.URL.Path != "/api/v1/namespaces/work/persistentvolumeclaims" {
			t.Errorf("unexpected API request: %s %s", req.Method, req.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		if lists.Add(1) == 1 {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"Forbidden","code":403}`)
			return
		}
		_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaimList","metadata":{"resourceVersion":"20"},"items":[]}`)
	})
	stream, err := tracker.newStream(claimKind)
	if err != nil {
		t.Fatal(err)
	}
	stream.cursor = "20"
	tracker.streams[claimKind] = stream

	e := &ExecutionInventory{
		ctx: ctx, cancel: cancel, id: "attempt", tracker: tracker, logger: slog.Default(),
		inbox: make(chan func(*executionLoop), 16), discoveryJobs: make(chan inventoryJob), snapshotJobs: make(chan inventoryJob),
	}
	scope := K8sKey{GVK: claimKind, Namespace: "work"}
	l := ledgerLoop()
	l.ExecutionInventory = e
	l.scopes = map[K8sKey]bool{scope: true}
	l.fences = make(map[schema.GroupVersionKind]scopeSnapshot)
	l.covered = make(map[K8sKey]bool)
	l.passPending = make(map[jobKey]bool)
	job := jobKey{kind: jobDiscover, key: K8sKey{GVK: claimKind, Namespace: "work", Name: "disk", UID: "uid-1"}}
	l.enqueue(job)
	brain := blockedDiscovery{entered: make(chan struct{})}
	e.workers.Go(func() { l.run(20 * time.Millisecond) })
	e.workers.Go(func() { e.workDiscovery(brain) })
	e.workers.Go(func() { e.workReads(e.snapshotJobs, e.snapshotJob) })
	defer e.Close()

	select {
	case <-brain.entered:
	case <-ctx.Done():
		t.Fatal("discovery did not start")
	}
	e.submit(ctx, (*executionLoop).startCleanup)

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for range ticker.C {
		covered, ok := request(e, ctx, func(l *executionLoop) bool {
			return l.covered[scope] && l.outstanding[job]
		})
		if !ok {
			t.Fatal("cleanup coverage did not complete while discovery was blocked")
		}
		if covered {
			break
		}
	}
	if got := lists.Load(); got != 2 {
		t.Fatalf("expected one failed LIST and one retry, got %d", got)
	}
}
