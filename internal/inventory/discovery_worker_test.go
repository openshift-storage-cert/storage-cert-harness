package inventory

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

type discoveryFunc func(context.Context, core.Resource) (DiscoveryResult, error)

func (f discoveryFunc) FindRelated(ctx context.Context, r core.Resource, _ ResourceReader) (DiscoveryResult, error) {
	return f(ctx, r)
}

func testExecution(t *testing.T, ledger *Ledger) *ExecutionInventory {
	t.Helper()
	coord := newCoordinator(t.Context(), ledger)
	t.Cleanup(coord.Close)
	return &ExecutionInventory{coordinator: coord, id: ledger.ExecutionID()}
}

func TestPeriodicDiscoveryCoalescesEventsAndRevisitsDependencies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		execution := testExecution(t, New("attempt"))
		c := execution.coordinator
		disk := core.Resource{Source: "external", Kind: "Disk", Name: "data", UID: "disk"}
		binding := Observation{ExecutionID: "attempt", ResourceMetadata: ResourceMetadata{
			Resource: core.Resource{Source: "external", Kind: "Binding", Name: "binding", UID: "binding"},
		}}
		var batches, calls atomic.Int32
		reconcile := func(history, changed []Record) []DiscoveryRequest {
			batch := batches.Add(1)
			if len(history) != 1 || len(changed) != 1 || changed[0].UID != "binding" {
				t.Errorf("unexpected batch: history=%v changed=%v", history, changed)
				return nil
			}
			if batch == 1 && changed[0].ResourceVersion != "3" {
				t.Error("batch missed the latest version")
			}
			return []DiscoveryRequest{{Resource: disk, Version: "unchanged", Revisit: changed[0].Deleted}}
		}
		discovery := discoveryFunc(func(_ context.Context, target core.Resource) (DiscoveryResult, error) {
			if target != disk {
				t.Errorf("queried %v, want %v", target, disk)
			}
			calls.Add(1)
			return DiscoveryResult{}, nil
		})
		c.call(func(s *executionState) { execution.startDiscovery(s, discovery, reconcile) })
		send := func(event ResourceEventType, version string) {
			binding.ResourceVersion = version
			if err := c.Observe(event, binding, false, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		tick := func(wantBatches, wantCalls int32) {
			time.Sleep(time.Second)
			synctest.Wait()
			if batches.Load() != wantBatches || calls.Load() != wantCalls {
				t.Fatalf("got %d batches, %d lookups, want %d and %d", batches.Load(), calls.Load(), wantBatches, wantCalls)
			}
		}
		send(ResourceAdded, "1")
		send(ResourceUpdated, "2")
		send(ResourceUpdated, "3")
		synctest.Wait()
		if batches.Load() != 0 || calls.Load() != 0 {
			t.Fatal("discovery ran before the first tick")
		}
		tick(1, 1)
		send(ResourceUpdated, "3")
		tick(1, 1)
		send(ResourceUpdated, "4")
		tick(2, 1)
		send(ResourceDeleted, "4")
		if execution.Done().Done {
			t.Fatal("completed before reconciling the deletion")
		}
		tick(3, 2)
		if !execution.Done().Done {
			t.Fatal("discovery did not drain")
		}
		tick(3, 2)
	})
}

func TestDiscoveryWorkerRetriesAndSignals(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls atomic.Int32
	first := make(chan struct{})
	release := make(chan struct{})
	worker := &discoveryWorker{pending: map[resourceID]core.Resource{}, seen: map[resourceID]string{}, wake: make(chan struct{}, 1)}
	worker.discovery = discoveryFunc(func(ctx context.Context, _ core.Resource) (DiscoveryResult, error) {
		n := calls.Add(1)
		if n == 1 {
			close(first)
			select {
			case <-release:
			case <-ctx.Done():
				return DiscoveryResult{}, ctx.Err()
			}
			return DiscoveryResult{}, errors.New("transient")
		}
		return DiscoveryResult{}, nil
	})
	done := make(chan struct{})
	go func() { worker.run(ctx); close(done) }()
	worker.enqueue(DiscoveryRequest{Resource: core.Resource{Source: "example", Kind: "Disk", Name: "data", UID: "uid"}, Version: "1"})
	<-first
	if !worker.busy() {
		t.Fatal("in-flight discovery was not reported busy")
	}
	close(release)
	deadline := time.After(4 * time.Second)
	for worker.busy() {
		select {
		case <-deadline:
			t.Fatal("retry did not finish")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("calls=%d, want 2", calls.Load())
	}
	if _, gaps := worker.status(); len(gaps) != 0 {
		t.Fatalf("recovered discovery remains unavailable: %v", gaps)
	}
	cancel()
	<-done
}

func TestDiscoveryRejectsUnattributedResources(t *testing.T) {
	ledger := New("attempt-1")
	execution := testExecution(t, ledger)
	unrelated := core.Resource{Source: kubernetesSource, APIVersion: "v1", Kind: "PersistentVolume", Name: "shared", UID: "shared-uid"}
	_, err := execution.RecordDiscovery(t.Context(), DiscoveryResult{Resources: []core.Resource{unrelated}})
	if err == nil {
		t.Fatal("unattributed resource was accepted")
	}
	if _, ok := ledger.GetByID(unrelated.Source, unrelated.UID); ok {
		t.Fatal("unrelated resource entered ledger")
	}
}

func TestDoneWaitsForPendingDiscovery(t *testing.T) {
	worker := &discoveryWorker{pending: map[resourceID]core.Resource{{uid: "uid"}: {UID: "uid"}}, seen: map[resourceID]string{}}
	execution := testExecution(t, New("attempt"))
	execution.coordinator.call(func(s *executionState) { s.discovery = worker })
	if execution.Done().Done {
		t.Fatal("done with pending discovery")
	}
	delete(worker.pending, resourceID{uid: "uid"})
	if !execution.Done().Done {
		t.Fatal("not done after discovery completes")
	}
}

func TestDiscoveryWorkerRetriesAfterPersistentError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls atomic.Int32
	worker := &discoveryWorker{pending: map[resourceID]core.Resource{}, seen: map[resourceID]string{}, wake: make(chan struct{}, 1), retryInterval: 50 * time.Millisecond}
	worker.discovery = discoveryFunc(func(context.Context, core.Resource) (DiscoveryResult, error) {
		if calls.Add(1) <= 3 {
			return DiscoveryResult{}, errors.New("temporary outage")
		}
		return DiscoveryResult{}, nil
	})
	done := make(chan struct{})
	go func() { worker.run(ctx); close(done) }()
	worker.enqueue(DiscoveryRequest{Resource: core.Resource{Source: "example", Kind: "Disk", Name: "data", UID: "uid"}, Version: "1"})
	deadline := time.After(5 * time.Second)
	for calls.Load() < 4 {
		select {
		case <-deadline:
			t.Fatal("discovery was not retried")
		case <-time.After(10 * time.Millisecond):
		}
	}
	for worker.busy() {
		select {
		case <-deadline:
			t.Fatal("retry did not finish")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if _, gaps := worker.status(); len(gaps) != 0 {
		t.Fatal("recovery did not clear discovery gap")
	}
	cancel()
	<-done
}

func TestDiscoveryRejectsConflictingTargetIdentity(t *testing.T) {
	ledger := New("attempt")
	start := core.Resource{Source: kubernetesSource, APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: "work", Name: "actual", UID: "claim"}
	if err := ledger.Observe(ResourceAdded, Observation{ResourceMetadata: ResourceMetadata{Resource: start}, ExecutionID: "attempt"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	incorrect := start
	incorrect.Name = "different"
	pv := core.Resource{Source: kubernetesSource, APIVersion: "v1", Kind: "PersistentVolume", Name: "pv", UID: "pv"}
	execution := testExecution(t, ledger)
	_, err := execution.RecordDiscovery(t.Context(), DiscoveryResult{Resources: []core.Resource{pv}, Relationships: []DiscoveredRelationship{{From: pv, To: incorrect, Attribution: true}}})
	if err == nil {
		t.Fatal("conflicting target identity was accepted")
	}
	if _, ok := ledger.GetByID(kubernetesSource, "pv"); ok {
		t.Fatal("resource was recorded despite invalid relationship")
	}
}

func TestDiscoveryRecordsGenericResources(t *testing.T) {
	ledger := New("attempt")
	start := core.Resource{Source: "external", Kind: "Volume", Name: "data", UID: "shared-id"}
	if err := ledger.Observe(ResourceAdded, Observation{ResourceMetadata: ResourceMetadata{Resource: start}, ExecutionID: "attempt"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	related := core.Resource{Source: "another-source", Kind: "Snapshot", Namespace: "work", Name: "snap", UID: start.UID}
	execution := testExecution(t, ledger)
	links := []DiscoveredRelationship{{From: related, To: start, Attribution: true}}
	if _, err := execution.RecordDiscovery(t.Context(), DiscoveryResult{Resources: []core.Resource{related}, Relationships: links}); err != nil {
		t.Fatal(err)
	}
	if got := execution.Inventory(); len(got.History) != 2 || len(got.Gaps) != 0 {
		t.Fatalf("discovery inventory = %+v", got)
	}
}

func TestDiscoveryRejectsConflictingResourcesAndMissingTargets(t *testing.T) {
	ledger := New("attempt")
	start := core.Resource{Source: "external", Kind: "Volume", Name: "data", UID: "volume"}
	if err := ledger.Observe(ResourceAdded, Observation{ResourceMetadata: ResourceMetadata{Resource: start}, ExecutionID: "attempt"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	related := core.Resource{Source: "external", Kind: "Snapshot", Name: "snap", UID: "snapshot"}
	duplicate := related
	duplicate.Name = "different-name"
	execution := testExecution(t, ledger)
	for _, result := range []DiscoveryResult{
		{Resources: []core.Resource{related, duplicate}, Relationships: []DiscoveredRelationship{{From: related, To: start, Attribution: true}}},
		{Relationships: []DiscoveredRelationship{{From: start, To: related, Consumption: true}}},
	} {
		if _, err := execution.RecordDiscovery(t.Context(), result); err == nil {
			t.Fatalf("accepted invalid discovery result: %+v", result)
		}
		if got := execution.Inventory(); len(got.History) != 1 || len(got.History[0].Relationships) != 0 {
			t.Fatalf("recorded part of invalid discovery result: %+v", got)
		}
	}
}

type discoveryRecorderFunc func(context.Context, DiscoveryResult) error

func (f discoveryRecorderFunc) RecordDiscovery(ctx context.Context, result DiscoveryResult) ([]core.Resource, error) {
	return result.Resources, f(ctx, result)
}

type resourceTrackerFunc func(context.Context, core.Resource) error

func (f resourceTrackerFunc) Track(ctx context.Context, ref core.Resource) error {
	return f(ctx, ref)
}

func TestDiscoveryTracksConfirmedResourcesDespiteCoverageError(t *testing.T) {
	resource := core.Resource{Source: kubernetesSource, Kind: "VolumeAttachment", Name: "va-a", UID: "uid-a"}
	coverageErr := errors.New("attachment for PV b is missing")
	recorded, tracked := false, false
	worker := discoveryWorker{
		discovery: discoveryFunc(func(context.Context, core.Resource) (DiscoveryResult, error) {
			return DiscoveryResult{Resources: []core.Resource{resource}}, coverageErr
		}),
		recorder: discoveryRecorderFunc(func(_ context.Context, result DiscoveryResult) error {
			recorded = len(result.Resources) == 1 && result.Resources[0] == resource
			return nil
		}),
		tracker: resourceTrackerFunc(func(_ context.Context, found core.Resource) error {
			tracked = found == resource
			return nil
		}),
	}
	err := worker.discoverOnce(t.Context(), core.Resource{})
	if !recorded || !tracked || !errors.Is(err, coverageErr) {
		t.Fatalf("recorded=%v tracked=%v error=%v", recorded, tracked, err)
	}
}

func TestCleanupDeadlineDoesNotWaitForBackgroundRefresh(t *testing.T) {
	ledger := New("attempt")
	survivor := core.Resource{Source: kubernetesSource, Kind: "PersistentVolume", Name: "disk", UID: "disk"}
	if err := ledger.Observe(ResourceAdded, Observation{
		ResourceMetadata: ResourceMetadata{Resource: survivor},
		ExecutionID:      "attempt",
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	execution := testExecution(t, ledger)
	session, err := (&Tracker{}).NewSession(t.Context(), kubernetesTranslator{execution.coordinator})
	if err != nil {
		t.Fatal(err)
	}
	execution.coordinator.session = session
	tracker := session.(*Session).tracker
	tracker.serial.Lock()
	defer tracker.serial.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		inventory, err := execution.WaitForDeletion(ctx)
		if len(inventory.Survivors) != 1 {
			err = errors.New("deadline inventory lost the surviving PV")
		}
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("waiting for cleanup: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cleanup deadline blocked on the background refresh")
	}
}

func (w *discoveryWorker) busy() bool { busy, _ := w.status(); return busy }

func TestPeriodicDiscoveryIncludesDeletionBeforeFirstTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		execution := testExecution(t, New("attempt"))
		c := execution.coordinator
		var lookups atomic.Int32
		discovery := readerDiscovery(func(_ context.Context, src core.Resource, reader ResourceReader) (DiscoveryResult, error) {
			r, ok := reader.GetByID(src.Source, src.UID)
			if !ok || !r.Deleted || r.UID != "short-lived" {
				t.Errorf("expected deleted record, got %+v", r)
			}
			lookups.Add(1)
			return DiscoveryResult{}, nil
		})
		c.call(func(s *executionState) {
			execution.startDiscovery(s, discovery, func(history, changed []Record) []DiscoveryRequest {
				return kubernetesDiscoveryRequests(history, changed, nil)
			})
		})
		item := Observation{ExecutionID: "attempt", ResourceMetadata: ResourceMetadata{
			Resource: core.Resource{Source: "example", Kind: "Disk", Name: "disk", UID: "short-lived"}, ResourceVersion: "1",
		}}
		if err := c.Observe(ResourceAdded, item, false, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := c.Missing(item.Resource(), time.Now()); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		inv, err := execution.WaitForDeletion(ctx)
		if !errors.Is(err, context.DeadlineExceeded) || len(inv.Survivors) != 0 || len(inv.Gaps) != 1 || lookups.Load() != 0 {
			t.Fatalf("pending batch: inventory=%+v, lookups=%d, err=%v", inv, lookups.Load(), err)
		}
		ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
		defer stop()
		inv, err = execution.WaitForDeletion(ctx)
		if err != nil || len(inv.History) != 1 || len(inv.Gaps) != 0 || lookups.Load() != 1 {
			t.Fatalf("completed batch: inventory=%+v, lookups=%d, err=%v", inv, lookups.Load(), err)
		}
	})
}
