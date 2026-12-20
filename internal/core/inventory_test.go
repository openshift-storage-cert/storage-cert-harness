package core

import (
	"context"
	"errors"
	"slices"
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

func TestTypedInventoryEvents(t *testing.T) {
	alert, related := promKey{"alert"}, promKey{"related"}
	watcher := &alertTracker{events: make(chan Event[promKey], 1)}
	ledger := NewMemoryLedger[promKey]()
	orch := NewOrchestrator(watcher, alertBrain{next: related}, ledger)
	stream, err := orch.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if err := orch.TrackObject(t.Context(), related); err != nil {
		t.Fatal(err)
	}
	if orch.IsClean() {
		t.Fatal("pending lookup reported clean")
	}
	if err := orch.Spread(t.Context(), alert); err == nil || !slices.Equal(watcher.keys, []promKey{related}) {
		t.Fatalf("partial discovery registered %v and returned %v", watcher.keys, err)
	}

	events := []Event[promKey]{
		{Type: EventGap, Key: related, Diagnostic: "read failed"},
		{Type: EventLookupDone, Key: alert},
		{Type: EventUpsert, Item: Item[promKey]{Key: alert, State: StateTerminating}},
		{Type: EventLookupDone, Key: related},
	}
	for _, event := range events {
		watcher.events <- event
		orch.Apply(<-stream)
		if orch.IsClean() {
			t.Fatalf("reported clean after %+v", event)
		}
	}
	orch.Apply(Event[promKey]{Type: EventDelete, Item: Item[promKey]{Key: alert}})
	orch.Apply(Event[promKey]{Type: EventUpsert, Item: Item[promKey]{Key: alert}})
	items := ledger.Snapshot()
	if len(items) != 1 || items[0].State != StateDeleted || !orch.IsClean() {
		t.Fatalf("deletion was not retained: %+v; gaps %v", items, orch.Gaps())
	}
}
