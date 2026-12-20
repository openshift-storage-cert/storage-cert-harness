package inventory

import (
	"context"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
)

func (e *ExecutionInventory) trackObject(ctx context.Context, key k8s.K8sKey) error {
	e.trackingMu.Lock()
	if _, exists := e.registered[key]; exists {
		e.trackingMu.Unlock()
		return nil
	}
	e.registered[key] = struct{}{}
	e.pending[key] = struct{}{}
	e.trackingMu.Unlock()
	if err := e.tracker.TrackObject(ctx, key); err != nil {
		e.trackingMu.Lock()
		delete(e.registered, key)
		delete(e.pending, key)
		e.gaps[key] = err.Error()
		e.trackingMu.Unlock()
		return err
	}
	return nil
}
func (e *ExecutionInventory) expectLookup(key k8s.K8sKey) {
	e.trackingMu.Lock()
	defer e.trackingMu.Unlock()
	e.pending[key] = struct{}{}
}
func (e *ExecutionInventory) apply(event core.Event[k8s.K8sKey]) {
	e.trackingMu.Lock()
	defer e.trackingMu.Unlock()
	switch event.Type {
	case core.EventUpsert:
		e.ledger.Upsert(event.Item)
	case core.EventDelete:
		event.Item.State = core.StateDeleted
		e.ledger.Upsert(event.Item)
	case core.EventLookupDone:
		delete(e.pending, event.Key)
		delete(e.gaps, event.Key)
	case core.EventGap:
		delete(e.pending, event.Key)
		e.gaps[event.Key] = event.Diagnostic
	}
}
func (e *ExecutionInventory) coverageGaps() []string {
	e.trackingMu.Lock()
	defer e.trackingMu.Unlock()
	var result []string
	for _, gap := range e.gaps {
		result = append(result, gap)
	}
	return result
}
func (e *ExecutionInventory) hasPendingLookups() bool {
	e.trackingMu.Lock()
	defer e.trackingMu.Unlock()
	return len(e.pending) != 0
}
