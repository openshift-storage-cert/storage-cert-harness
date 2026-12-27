package k8s

import (
	"context"
	"errors"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

type failingTracker struct{ err error }

type emptyDiscovery struct{}

func (emptyDiscovery) Projector() RelationshipProjector        { return nil }
func (emptyDiscovery) Brain(EvidenceReader) core.Brain[K8sKey] { return nil }
func (emptyDiscovery) Close(context.Context) error             { return nil }

func (*failingTracker) Start(context.Context) (<-chan Observation, error) { return nil, nil }
func (t *failingTracker) TrackObject(context.Context, K8sKey) error       { return t.err }
func (*failingTracker) TrackRule(context.Context, K8sRule) error          { return nil }
func (*failingTracker) Confirm(context.Context) confirmation {
	return confirmation{}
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
	execution := &ExecutionInventory{tracker: tracker, ledger: newExecutionLedger()}
	if execution.ledger.track(t.Context(), tracker, key) == nil || len(execution.ledger.gaps()) != 1 {
		t.Fatal("tracking failure did not record a gap")
	}
	tracker.err = nil
	if err := execution.ledger.track(t.Context(), tracker, key); err != nil || !execution.ledger.blocked() {
		t.Fatalf("tracking retry: %v", err)
	}
	execution.ledger.status(core.Event[K8sKey]{Type: core.EventLookupDone, Key: key})
	if execution.ledger.blocked() || len(execution.ledger.gaps()) != 0 {
		t.Fatal("successful lookup did not resolve the gap")
	}
	item := core.Item[K8sKey]{Key: key}
	execution.ledger.observe(resourceEvent(key, core.EventUpsert, observation{item: item}))
	execution.ledger.observe(resourceEvent(key, core.EventDelete, observation{item: item}))
	execution.ledger.observe(resourceEvent(key, core.EventUpsert, observation{item: item}))
	if record := execution.ledger.resources[key]; !record.observed || record.item.State != core.StateDeleted {
		t.Fatalf("deletion history: %+v", record)
	}
}
