package inventory

import (
	"context"
	"errors"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

type testKey struct{ id string }

type testTracker struct {
	err   error
	calls int
}

func (*testTracker) Start(context.Context) (<-chan core.Event[testKey], error) { return nil, nil }
func (t *testTracker) TrackObject(context.Context, testKey) error {
	t.calls++
	return t.err
}

func TestTrackingWithNonKubernetesKey(t *testing.T) {
	key := testKey{id: "resource"}
	tracker := &testTracker{err: errors.New("lookup unavailable")}
	ledger := core.NewMemoryLedger[testKey]()
	tracking := NewTracking[testKey](tracker, ledger)
	if err := tracking.TrackObject(t.Context(), key); err == nil || !tracking.HasBlockingGaps() {
		t.Fatal("failed lookup did not produce a blocking gap")
	}
	tracker.err = nil
	if err := tracking.TrackObject(t.Context(), key); err != nil || !tracking.HasPendingLookups() {
		t.Fatalf("retry did not start: %v", err)
	}
	if err := tracking.TrackObject(t.Context(), key); err != nil || tracker.calls != 2 {
		t.Fatalf("duplicate lookup: calls=%d error=%v", tracker.calls, err)
	}
	tracking.Apply(core.Event[testKey]{Type: core.EventLookupDone, Key: key})
	if tracking.HasPendingLookups() || len(tracking.CoverageGaps()) != 0 {
		t.Fatal("successful lookup did not clear the pending lookup and gap")
	}
	tracking.Apply(core.Event[testKey]{Type: core.EventUpsert, Item: core.Item[testKey]{Key: key}})
	tracking.Apply(core.Event[testKey]{Type: core.EventDelete, Item: core.Item[testKey]{Key: key}})
	if item := ledger.Snapshot(); len(item) != 1 || item[0].State != core.StateDeleted {
		t.Fatalf("deletion was not recorded: %+v", item)
	}
	tracking.Apply(core.Event[testKey]{Type: core.EventGap, Key: key, Diagnostic: "history lost", HistoryLost: true})
	if tracking.HasBlockingGaps() || len(tracking.CoverageGaps()) != 1 {
		t.Fatal("lost history should be reported without blocking")
	}
}
