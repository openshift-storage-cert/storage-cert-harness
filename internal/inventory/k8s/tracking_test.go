package k8s

import (
	"context"
	"errors"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type failingTracker struct {
	err   error
	calls int
}

type emptyDiscovery struct{}

func (emptyDiscovery) Projector() RelationshipProjector                      { return nil }
func (emptyDiscovery) Brain(EvidenceReader, ObjectReader) core.Brain[K8sKey] { return nil }

func (*failingTracker) Start(context.Context) (<-chan Observation, error) { return nil, nil }
func (t *failingTracker) TrackObject(context.Context, K8sKey) error {
	t.calls++
	return t.err
}
func (*failingTracker) TrackRule(context.Context, K8sRule) error { return nil }

func (*failingTracker) GetObject(context.Context, K8sKey) (*unstructured.Unstructured, bool, error) {
	return nil, false, nil
}

func (*failingTracker) ListObjects(context.Context, schema.GroupVersionKind, string) ([]*unstructured.Unstructured, error) {
	return nil, nil
}

func TestBeginExecutionRejectsNilTracker(t *testing.T) {
	var tracker *K8sTracker
	if _, err := BeginExecution(t.Context(), tracker, "attempt", []string{"work"}, emptyDiscovery{}, ""); err == nil {
		t.Fatal("expected an error for a nil tracker")
	}
}

func TestBeginExecutionRejectsNilDiscovery(t *testing.T) {
	var discovery *emptyDiscovery
	if _, err := BeginExecution(t.Context(), &failingTracker{}, "attempt", []string{"work"}, discovery, ""); err == nil {
		t.Fatal("expected an error for a nil discovery factory")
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
	if err := execution.ledger.track(t.Context(), tracker, key); err != nil || !execution.ledger.blocked() || tracker.calls != 2 {
		t.Fatalf("tracking retry: %v (tracker calls: %d)", err, tracker.calls)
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
