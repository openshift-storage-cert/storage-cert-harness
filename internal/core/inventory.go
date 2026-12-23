package core

import (
	"context"
	"slices"
	"sync"
	"time"
)

type State uint8

const (
	StateActive State = iota
	StateTerminating
	StateDeleted
)

type Item[K comparable] struct {
	Key               K
	State             State
	DeletionTimestamp *time.Time
	Diagnostics       []string
}

type EventType uint8

const (
	EventUpsert EventType = iota
	EventDelete
	EventLookupDone
	EventGap
)

type Event[K comparable] struct {
	Type        EventType
	Key         K
	Item        Item[K]
	Diagnostic  string
	HistoryLost bool
}

type Tracker[K comparable] interface {
	// Start emits events for configured rules and tracked objects.
	Start(ctx context.Context) (<-chan Event[K], error)
	// TrackObject follows one object from its initial read onward.
	TrackObject(ctx context.Context, key K) error
}

type Brain[K comparable] interface {
	// Related returns only resources individually verified for cleanup attribution, even when it also returns an error.
	Related(context.Context, K) ([]K, error)
}

type Ledger[K comparable] interface {
	Upsert(Item[K])
	Has(K) bool
	Snapshot() []Item[K]
}

type MemoryLedger[K comparable] struct {
	mu    sync.RWMutex
	items map[K]Item[K]
}

func NewMemoryLedger[K comparable]() *MemoryLedger[K] {
	return &MemoryLedger[K]{items: make(map[K]Item[K])}
}

func cloneItem[K comparable](item Item[K]) Item[K] {
	item.Diagnostics = slices.Clone(item.Diagnostics)
	if item.DeletionTimestamp != nil {
		at := *item.DeletionTimestamp
		item.DeletionTimestamp = &at
	}
	return item
}

func (l *MemoryLedger[K]) Upsert(item Item[K]) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if old, ok := l.items[item.Key]; ok && old.State == StateDeleted && item.State != StateDeleted {
		return
	}
	if l.items == nil {
		l.items = make(map[K]Item[K])
	}
	l.items[item.Key] = cloneItem(item)
}

func (l *MemoryLedger[K]) Has(key K) bool {
	_, ok := l.Get(key)
	return ok
}

func (l *MemoryLedger[K]) Get(key K) (Item[K], bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	item, ok := l.items[key]
	return cloneItem(item), ok
}

func (l *MemoryLedger[K]) Snapshot() []Item[K] {
	l.mu.RLock()
	defer l.mu.RUnlock()
	items := make([]Item[K], 0, len(l.items))
	for _, item := range l.items {
		items = append(items, cloneItem(item))
	}
	return items
}
