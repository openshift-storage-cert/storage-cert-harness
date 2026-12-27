package k8s

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

type edgeTracker struct {
	err     error
	tracked chan K8sKey
	check   confirmation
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

func (t *edgeTracker) Confirm(context.Context) confirmation {
	return t.check
}

type partialEdgeBrain struct {
	target K8sKey
}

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

func TestFilteredListDoesNotProveDeletion(t *testing.T) {
	scope := K8sKey{GVK: claimKind, Namespace: "work"}
	key := K8sKey{GVK: claimKind, Namespace: "work", Name: "disk", UID: "uid"}
	execution := &ExecutionInventory{id: "attempt", ledger: newExecutionLedger()}
	item := observation{item: core.Item[K8sKey]{Key: key}, resourceVersion: "100"}
	execution.applyList(Observation{Scope: scope, ResourceVersion: "100", list: &scopeList{filtered: true, items: []observation{item}}})
	execution.applyList(Observation{Scope: scope, ResourceVersion: "110", list: &scopeList{filtered: true}})
	if record := execution.ledger.resources[key]; record.item.State == core.StateDeleted {
		t.Fatalf("filtered list tombstoned a resource that may still exist: %+v", record)
	}
}

func TestPreTeardownTimeoutDoesNotAffectFinalCleanup(t *testing.T) {
	key := K8sKey{GVK: claimKind, Namespace: "work", Name: "disk", UID: "uid"}
	tracker := &edgeTracker{check: confirmation{versions: map[K8sKey]string{key: "110"}}}
	execution := &ExecutionInventory{
		id: "attempt", ctx: t.Context(), tracker: tracker, ledger: newExecutionLedger(), changed: make(chan struct{}),
	}
	deadline, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if err := execution.Refresh(deadline); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "waiting for fresh watch observations") {
		t.Fatalf("unexpected pre-teardown confirmation result: %v", err)
	}
	execution.observe(resourceEvent(key, core.EventUpsert, observation{
		item: core.Item[K8sKey]{Key: key}, resourceVersion: "110", evidence: Evidence{Labels: map[string]string{"storage-cert.openshift.io/execution-id": "attempt"}},
	}))
	execution.observe(resourceEvent(key, core.EventDelete, observation{item: core.Item[K8sKey]{Key: key}, resourceVersion: "111"}))
	execution.discoveryDirty = false
	tracker.check = confirmation{}
	result, err := execution.WaitClean(t.Context())
	if err != nil || len(result.Gaps) != 0 || len(result.NotDeleted) != 0 {
		t.Fatalf("pre-teardown timeout affected final cleanup: %+v, %v", result, err)
	}
}

func TestFinalConfirmationFailureIsReported(t *testing.T) {
	scope := K8sKey{GVK: claimKind, Namespace: "work"}
	tracker := &edgeTracker{check: confirmation{failures: map[K8sKey]error{scope: errors.New("API unavailable")}}}
	execution := &ExecutionInventory{
		ctx: t.Context(), tracker: tracker, ledger: newExecutionLedger(), changed: make(chan struct{}),
	}
	deadline, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	result, err := execution.WaitClean(deadline)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(strings.Join(result.Gaps, " "), "API unavailable") {
		t.Fatalf("failed final confirmation did not block cleanup: %+v, %v", result, err)
	}
}
