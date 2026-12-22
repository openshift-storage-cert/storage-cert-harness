package inventory

import (
	"context"
	"sync"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

type Tracking[K comparable] struct {
	mu          sync.Mutex
	tracker     core.Tracker[K]
	ledger      core.Ledger[K]
	registered  map[K]struct{}
	pending     map[K]struct{}
	gaps        map[K]string
	historyLost map[K]bool
}

func NewTracking[K comparable](tracker core.Tracker[K], ledger core.Ledger[K]) *Tracking[K] {
	return &Tracking[K]{tracker: tracker, ledger: ledger, registered: make(map[K]struct{}), pending: make(map[K]struct{}), gaps: make(map[K]string), historyLost: make(map[K]bool)}
}

func (t *Tracking[K]) TrackObject(ctx context.Context, key K) error {
	t.mu.Lock()
	if _, exists := t.registered[key]; exists {
		t.mu.Unlock()
		return nil
	}
	t.registered[key] = struct{}{}
	t.pending[key] = struct{}{}
	t.mu.Unlock()
	if err := t.tracker.TrackObject(ctx, key); err != nil {
		t.mu.Lock()
		delete(t.registered, key)
		delete(t.pending, key)
		t.gaps[key] = err.Error()
		t.mu.Unlock()
		return err
	}
	return nil
}

func (t *Tracking[K]) ExpectLookup(key K) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pending[key] = struct{}{}
}

func (t *Tracking[K]) Apply(event core.Event[K]) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch event.Type {
	case core.EventUpsert:
		t.ledger.Upsert(event.Item)
	case core.EventDelete:
		event.Item.State = core.StateDeleted
		t.ledger.Upsert(event.Item)
	case core.EventLookupDone:
		delete(t.pending, event.Key)
		delete(t.gaps, event.Key)
	case core.EventGap:
		delete(t.pending, event.Key)
		t.gaps[event.Key] = event.Diagnostic
		if event.HistoryLost {
			t.historyLost[event.Key] = true
		}
	}
}

func (t *Tracking[K]) HasBlockingGaps() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key := range t.gaps {
		if !t.historyLost[key] {
			return true
		}
	}
	return false
}

func (t *Tracking[K]) HasBlockingConfirmation(failures map[K]error) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key := range failures {
		if !t.historyLost[key] {
			return true
		}
	}
	return false
}

func (t *Tracking[K]) CoverageGaps() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var result []string
	for _, gap := range t.gaps {
		result = append(result, gap)
	}
	return result
}

func (t *Tracking[K]) HasPendingLookups() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.pending) != 0
}
