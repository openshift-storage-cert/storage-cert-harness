package core

import (
	"context"
	"errors"
	"testing"
	"time"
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

type alertBrain struct{ next promKey }

func (b alertBrain) Related(context.Context, promKey) ([]promKey, error) {
	return []promKey{b.next}, errors.New("another alert query failed")
}

var _ Tracker[promKey] = (*alertTracker)(nil)
var _ Brain[promKey] = alertBrain{}
var _ Ledger[promKey] = (*MemoryLedger[promKey])(nil)

func TestMemoryLedgerDeletionIsTerminal(t *testing.T) {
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

func TestMemoryLedgerCopiesItemData(t *testing.T) {
	want := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	at := want
	item := Item[string]{Key: "pvc-1", Diagnostics: []string{"pvc-protection"}, DeletionTimestamp: &at}
	ledger := NewMemoryLedger[string]()
	ledger.Upsert(item)

	item.Diagnostics[0] = "changed input"
	*item.DeletionTimestamp = at.Add(time.Hour)
	snapshot := ledger.Snapshot()
	if len(snapshot) != 1 || len(snapshot[0].Diagnostics) != 1 || snapshot[0].Diagnostics[0] != "pvc-protection" || snapshot[0].DeletionTimestamp == nil || !snapshot[0].DeletionTimestamp.Equal(want) {
		t.Fatalf("input mutation changed ledger: %+v", snapshot)
	}

	snapshot[0].Diagnostics[0] = "changed snapshot"
	*snapshot[0].DeletionTimestamp = at.Add(time.Hour)
	again := ledger.Snapshot()
	if len(again) != 1 || len(again[0].Diagnostics) != 1 || again[0].Diagnostics[0] != "pvc-protection" || again[0].DeletionTimestamp == nil || !again[0].DeletionTimestamp.Equal(want) {
		t.Fatalf("snapshot mutation changed ledger: %+v", again)
	}
}
