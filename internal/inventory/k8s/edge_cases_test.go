package k8s

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

type edgeTracker struct {
	err     error
	tracked chan K8sKey
}

func (*edgeTracker) Start(context.Context) (<-chan Observation, error) {
	return nil, nil
}

func (t *edgeTracker) TrackObject(_ context.Context, key K8sKey) error {
	if t.tracked != nil {
		t.tracked <- key
	}
	return t.err
}

func (*edgeTracker) Get(context.Context, K8sKey) (core.Item[K8sKey], bool, error) {
	return core.Item[K8sKey]{}, false, nil
}

func (*edgeTracker) TrackRule(context.Context, K8sRule) error { return nil }

type partialEdgeBrain struct {
	target K8sKey
}

func (b partialEdgeBrain) Pass() core.Brain[K8sKey] { return b }

func (b partialEdgeBrain) Related(context.Context, K8sKey) ([]K8sKey, error) {
	return []K8sKey{b.target}, errors.New("another relationship failed")
}

func TestEdgeWaitCleanRequiresSuccessfulLookup(t *testing.T) {
	key := K8sKey{Name: "volume"}
	tracker := &edgeTracker{err: errors.New("API unavailable")}
	execution := &ExecutionInventory{
		ctx: t.Context(), tracker: tracker, ledger: newExecutionLedger(),
		changed: make(chan struct{}),
	}
	if err := execution.ledger.track(t.Context(), tracker, key); err == nil {
		t.Fatal("expected initial tracking failure")
	}
	wait, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	result, err := execution.WaitClean(wait)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(strings.Join(result.Gaps, " "), "API unavailable") {
		t.Fatalf("failed lookup reported clean: result=%+v err=%v", result, err)
	}
	tracker.err = nil
	if err := execution.ledger.track(t.Context(), tracker, key); err != nil {
		t.Fatal(err)
	}
	wait, cancel = context.WithTimeout(t.Context(), 30*time.Millisecond)
	result, err = execution.WaitClean(wait)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) || len(result.Gaps) == 0 {
		t.Fatalf("pending lookup reported clean: result=%+v err=%v", result, err)
	}
	execution.ledger.status(core.Event[K8sKey]{Type: core.EventLookupDone, Key: key})
	if result, err = execution.WaitClean(t.Context()); err != nil || len(result.Gaps) != 0 {
		t.Fatalf("successful lookup did not clear the gap: result=%+v err=%v", result, err)
	}
}

func TestEdgeDiscoveryTracksPartialResultsAndRetainsGap(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	source := K8sKey{Name: "claim", UID: "claim-uid"}
	target := K8sKey{Name: "volume", UID: "volume-uid"}
	tracker := &edgeTracker{tracked: make(chan K8sKey, 4)}
	ledger := newExecutionLedger()
	ledger.resources[source] = resourceRecord{observation: observation{item: core.Item[K8sKey]{Key: source}}, observed: true, owned: true}
	execution := &ExecutionInventory{
		ctx: ctx, tracker: tracker, ledger: ledger, brain: partialEdgeBrain{target},
		discoveryDirty: true, changed: make(chan struct{}),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		execution.discover()
	}()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case got := <-tracker.tracked:
		if got != target {
			t.Fatalf("tracked %v, want %v", got, target)
		}
	case <-ctx.Done():
		t.Fatal("partial result was not tracked")
	}
	if err := execution.wait(ctx, func() bool {
		return execution.ledger.resources[source].discoveryError != "" && !execution.discoveryBusy
	}); err != nil {
		t.Fatalf("discovery error was not recorded: %v", err)
	}
	execution.mu.Lock()
	verified := execution.ledger.resources[target].verified
	gap := execution.ledger.resources[source].discoveryError
	execution.mu.Unlock()
	if !verified || !strings.Contains(gap, "another relationship failed") || !execution.ledger.blocked() {
		t.Fatalf("partial result lost: verified=%v gap=%q pending=%v", verified, gap, execution.ledger.blocked())
	}
}

func TestEdgeRecreatedObjectHasDistinctIdentity(t *testing.T) {
	old := K8sKey{Namespace: "test", Name: "disk", UID: "old-uid"}
	current := K8sKey{Namespace: "test", Name: "disk", UID: "new-uid"}
	ledger := newExecutionLedger()
	scope := K8sKey{Namespace: "test", Name: "disk"}
	ledger.observe(resourceEvent(scope, core.EventDelete, observation{item: core.Item[K8sKey]{Key: old}}))
	ledger.observe(resourceEvent(scope, core.EventUpsert, observation{item: core.Item[K8sKey]{Key: current}}))
	ledger.observe(resourceEvent(scope, core.EventUpsert, observation{item: core.Item[K8sKey]{Key: old}}))
	if len(ledger.resources) != 2 || ledger.resources[old].item.State != core.StateDeleted ||
		ledger.resources[current].item.State != core.StateActive {
		t.Fatalf("expected a live replacement and a separate tombstone: %+v", ledger.resources)
	}
}

func TestCollectionTakesAuthorityFromNamedWatch(t *testing.T) {
	scope := K8sKey{GVK: claimKind, Namespace: "work"}
	named := K8sKey{GVK: claimKind, Namespace: "work", Name: "disk"}
	key := named
	key.UID = "uid"
	execution := &ExecutionInventory{id: "attempt", ledger: newExecutionLedger()}
	item := observation{item: core.Item[K8sKey]{Key: key}, resourceVersion: "100"}
	execution.observe(resourceEvent(named, core.EventUpsert, item))
	item.resourceVersion = "110"
	execution.applyList(Observation{Scope: scope, ResourceVersion: "110", list: &scopeList{items: []observation{item}}})
	item.resourceVersion = "115"
	execution.observe(resourceEvent(named, core.EventDelete, item))
	if record := execution.ledger.resources[key]; record.scope != scope || record.item.State == core.StateDeleted {
		t.Fatalf("overlapping named watch changed the collection record: %+v", record)
	}
	execution.applyList(Observation{Scope: scope, ResourceVersion: "120", list: &scopeList{}})
	if record := execution.ledger.resources[key]; record.item.State != core.StateDeleted {
		t.Fatalf("authoritative collection did not reconcile deletion: %+v", record)
	}
}

func TestWaitCleanSucceedsAfterObservedDeletion(t *testing.T) {
	key := K8sKey{GVK: claimKind, Namespace: "work", Name: "disk", UID: "uid"}
	execution := &ExecutionInventory{
		id: "attempt", ctx: t.Context(), ledger: newExecutionLedger(), changed: make(chan struct{}),
	}
	execution.ledger.verify(key)
	execution.observe(resourceEvent(key, core.EventUpsert, observation{
		item: core.Item[K8sKey]{Key: key}, resourceVersion: "110",
	}))
	execution.discoveryDirty = false
	wait, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	blocked, err := execution.WaitClean(wait)
	if !errors.Is(err, context.DeadlineExceeded) || len(blocked.NotDeleted) != 1 || blocked.NotDeleted[0].UID != string(key.UID) {
		t.Fatalf("live resource did not block cleanup: %+v, %v", blocked, err)
	}
	execution.observe(resourceEvent(key, core.EventDelete, observation{item: core.Item[K8sKey]{Key: key}, resourceVersion: "111"}))
	execution.discoveryDirty = false
	result, err := execution.WaitClean(t.Context())
	if err != nil || len(result.Gaps) != 0 || len(result.NotDeleted) != 0 {
		t.Fatalf("observed deletion did not allow cleanup: %+v, %v", result, err)
	}
}

type failingDiscovery struct {
	calls chan struct{}
}

func (b failingDiscovery) Pass() core.Brain[K8sKey] { return b }

func (b failingDiscovery) Related(context.Context, K8sKey) ([]K8sKey, error) {
	b.calls <- struct{}{}
	return nil, errors.New("discovery unavailable")
}

func TestDiscoveryDoesNotRepeatFailedPassOnEveryTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		brain := failingDiscovery{calls: make(chan struct{}, 4)}
		execution := &ExecutionInventory{
			ctx: ctx, brain: brain, ledger: newExecutionLedger(),
			discoveryDirty: true, changed: make(chan struct{}),
		}
		execution.ledger.resources[K8sKey{UID: "uid"}] = resourceRecord{owned: true}
		go execution.discover()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if calls := len(brain.calls); calls != 1 {
			t.Fatalf("expected one failed discovery pass, got %d", calls)
		}
		time.Sleep(discoveryRetryInterval)
		synctest.Wait()
		if calls := len(brain.calls); calls != 2 {
			t.Fatalf("expected retry after the backoff, got %d passes", calls)
		}
	})
}
