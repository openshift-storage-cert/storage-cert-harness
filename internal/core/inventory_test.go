package core

import (
	"context"
	"errors"
	"testing"
)

type promKey struct{ query string }

type alertTracker struct {
	events chan Event[promKey]
	keys   []promKey
}

func (w *alertTracker) Start(context.Context) (<-chan Event[promKey], error) {
	return w.events, nil
}

func (w *alertTracker) TrackObject(_ context.Context, key promKey) error {
	w.keys = append(w.keys, key)
	return nil
}

func (*alertTracker) Get(context.Context, promKey) (Item[promKey], bool, error) {
	return Item[promKey]{}, false, nil
}

type alertBrain struct{ next promKey }

func (b alertBrain) Related(context.Context, promKey) ([]promKey, error) {
	return []promKey{b.next}, errors.New("another alert query failed")
}

var _ Tracker[promKey] = (*alertTracker)(nil)
var _ Brain[promKey] = alertBrain{}
var _ Ledger[promKey] = (*MemoryLedger[promKey])(nil)

func TestTypedInventoryEvents(t *testing.T) {
	key := promKey{"alert"}
	ledger := NewMemoryLedger[promKey]()
	ledger.Upsert(Item[promKey]{Key: key, State: StateTerminating})
	ledger.Upsert(Item[promKey]{Key: key, State: StateDeleted})
	ledger.Upsert(Item[promKey]{Key: key, State: StateActive})
	items := ledger.Snapshot()
	if len(items) != 1 || items[0].State != StateDeleted {
		t.Fatalf("deletion was not retained: %+v", items)
	}
}
