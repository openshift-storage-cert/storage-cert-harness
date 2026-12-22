package k8s

import (
	"context"
	"errors"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
)

type failingTracker struct{ err error }

type emptyDiscovery struct{}

func (emptyDiscovery) Projector() RelationshipProjector        { return nil }
func (emptyDiscovery) Brain(EvidenceReader) core.Brain[K8sKey] { return nil }
func (emptyDiscovery) Close(context.Context) error             { return nil }

func (*failingTracker) Start(context.Context) (<-chan core.Event[K8sKey], error) { return nil, nil }
func (t *failingTracker) TrackObject(context.Context, K8sKey) error              { return t.err }
func (*failingTracker) TrackRule(context.Context, K8sRule) error                 { return nil }
func (*failingTracker) Snapshot(context.Context) ([]core.Event[K8sKey], map[K8sKey]error) {
	return nil, nil
}

func TestBeginExecutionRejectsNilTracker(t *testing.T) {
	var tracker *K8sTracker
	if _, err := BeginExecution(t.Context(), tracker, "attempt", []string{"work"}, emptyDiscovery{}, ""); err == nil {
		t.Fatal("expected an error for a nil tracker")
	}
}

func TestTrackingGapsAndRetry(t *testing.T) {
	key := K8sKey{Name: "volume"}
	tracker := &failingTracker{err: errors.New("unavailable")}
	execution := &ExecutionInventory{tracker: tracker, ledger: core.NewMemoryLedger[K8sKey]()}
	execution.tracking = inventory.NewTracking[K8sKey](tracker, execution.ledger)
	if execution.tracking.TrackObject(t.Context(), key) == nil || len(execution.tracking.CoverageGaps()) != 1 {
		t.Fatal("tracking failure did not record a gap")
	}
	tracker.err = nil
	if err := execution.tracking.TrackObject(t.Context(), key); err != nil || !execution.tracking.HasPendingLookups() {
		t.Fatalf("tracking retry: %v", err)
	}
	execution.tracking.Apply(core.Event[K8sKey]{Type: core.EventLookupDone, Key: key})
	if execution.tracking.HasPendingLookups() || len(execution.tracking.CoverageGaps()) != 0 {
		t.Fatal("successful lookup did not resolve the gap")
	}
	item := core.Item[K8sKey]{Key: key}
	execution.tracking.Apply(core.Event[K8sKey]{Type: core.EventUpsert, Item: item})
	execution.tracking.Apply(core.Event[K8sKey]{Type: core.EventDelete, Item: item})
	execution.tracking.Apply(core.Event[K8sKey]{Type: core.EventUpsert, Item: item})
	if items := execution.ledger.Snapshot(); len(items) != 1 || items[0].State != core.StateDeleted {
		t.Fatalf("deletion history: %+v", items)
	}
}
