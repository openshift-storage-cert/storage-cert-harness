package inventory

import (
	"context"
	"errors"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
)

type failingTracker struct{ err error }

func (*failingTracker) Start(context.Context) (<-chan core.Event[k8s.K8sKey], error) { return nil, nil }
func (t *failingTracker) TrackObject(context.Context, k8s.K8sKey) error              { return t.err }
func (*failingTracker) Get(context.Context, k8s.K8sKey) (core.Item[k8s.K8sKey], bool, error) {
	return core.Item[k8s.K8sKey]{}, false, nil
}
func (*failingTracker) TrackRule(context.Context, k8s.K8sRule) error { return nil }
func (*failingTracker) Snapshot(context.Context) ([]core.Event[k8s.K8sKey], map[k8s.K8sKey]error) {
	return nil, nil
}

func TestTrackingGapsAndRetry(t *testing.T) {
	key := k8s.K8sKey{Name: "volume"}
	tracker := &failingTracker{err: errors.New("unavailable")}
	execution := &ExecutionInventory{tracker: tracker, ledger: core.NewMemoryLedger[k8s.K8sKey](), registered: map[k8s.K8sKey]struct{}{}, pending: map[k8s.K8sKey]struct{}{}, gaps: map[k8s.K8sKey]string{}}
	if execution.trackObject(t.Context(), key) == nil || len(execution.coverageGaps()) != 1 {
		t.Fatal("tracking failure did not record a gap")
	}
	tracker.err = nil
	if err := execution.trackObject(t.Context(), key); err != nil || !execution.hasPendingLookups() {
		t.Fatalf("tracking retry: %v", err)
	}
	execution.apply(core.Event[k8s.K8sKey]{Type: core.EventLookupDone, Key: key})
	if execution.hasPendingLookups() || len(execution.coverageGaps()) != 0 {
		t.Fatal("successful lookup did not resolve the gap")
	}
	item := core.Item[k8s.K8sKey]{Key: key}
	execution.apply(core.Event[k8s.K8sKey]{Type: core.EventUpsert, Item: item})
	execution.apply(core.Event[k8s.K8sKey]{Type: core.EventDelete, Item: item})
	execution.apply(core.Event[k8s.K8sKey]{Type: core.EventUpsert, Item: item})
	if items := execution.ledger.Snapshot(); len(items) != 1 || items[0].State != core.StateDeleted {
		t.Fatalf("deletion history: %+v", items)
	}
}
