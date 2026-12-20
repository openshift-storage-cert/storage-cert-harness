package core

import (
	"context"
	"errors"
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
	Type       EventType
	Key        K
	Item       Item[K]
	Diagnostic string
}

type Tracker[K comparable] interface {
	// Start emits events for configured rules and tracked objects.
	Start(ctx context.Context) (<-chan Event[K], error)
	// TrackObject follows one object from its initial read onward.
	TrackObject(ctx context.Context, key K) error
	// Get reads a point-in-time snapshot without registering a watch.
	Get(ctx context.Context, key K) (Item[K], bool, error)
}

type Brain[K comparable] interface {
	Related(context.Context, K) ([]K, error)
}

type Ledger[K comparable] interface {
	Upsert(Item[K])
	Remove(K)
	Has(K) bool
	Snapshot() []Item[K]
	IsClean() bool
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

func (l *MemoryLedger[K]) Remove(key K) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.items, key)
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

func (l *MemoryLedger[K]) IsClean() bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	for _, item := range l.items {
		if item.State != StateDeleted {
			return false
		}
	}
	return true
}

// Orchestrator applies events and accounts for lookups and observation gaps.
type Orchestrator[K comparable] struct {
	tracker Tracker[K]
	brain   Brain[K]
	ledger  Ledger[K]

	mu         sync.Mutex
	registered map[K]struct{}
	pending    map[K]struct{}
	gaps       map[K]string
}

func NewOrchestrator[K comparable](tracker Tracker[K], brain Brain[K], ledger Ledger[K]) *Orchestrator[K] {
	return &Orchestrator[K]{
		tracker: tracker, brain: brain, ledger: ledger,
		registered: make(map[K]struct{}), pending: make(map[K]struct{}), gaps: make(map[K]string),
	}
}

func (o *Orchestrator[K]) Start(ctx context.Context) (<-chan Event[K], error) {
	return o.tracker.Start(ctx)
}

// Spread submits valid related targets even when discovery returns a partial error.
func (o *Orchestrator[K]) Spread(ctx context.Context, key K) error {
	if o.brain == nil {
		return nil
	}
	targets, err := o.brain.Related(ctx, key)
	for _, target := range targets {
		err = errors.Join(err, o.TrackObject(ctx, target))
	}
	return err
}

// TrackObject registers the first check before the tracker can emit a result.
func (o *Orchestrator[K]) TrackObject(ctx context.Context, key K) error {
	o.mu.Lock()
	if _, exists := o.registered[key]; exists {
		o.mu.Unlock()
		return nil
	}
	o.registered[key] = struct{}{}
	o.pending[key] = struct{}{}
	o.mu.Unlock()

	if err := o.tracker.TrackObject(ctx, key); err != nil {
		o.mu.Lock()
		delete(o.registered, key)
		delete(o.pending, key)
		o.gaps[key] = err.Error()
		o.mu.Unlock()
		return err
	}
	return nil
}

// ExpectLookup registers initial coverage for a scope configured directly on the tracker.
func (o *Orchestrator[K]) ExpectLookup(key K) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.pending[key] = struct{}{}
}

func (o *Orchestrator[K]) Apply(event Event[K]) {
	o.mu.Lock()
	defer o.mu.Unlock()
	switch event.Type {
	case EventUpsert:
		o.ledger.Upsert(event.Item)
	case EventDelete:
		event.Item.State = StateDeleted
		o.ledger.Upsert(event.Item)
	case EventLookupDone:
		delete(o.pending, event.Key)
		delete(o.gaps, event.Key)
	case EventGap:
		delete(o.pending, event.Key)
		o.gaps[event.Key] = event.Diagnostic
	}
}

func (o *Orchestrator[K]) Gaps() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	gaps := make([]string, 0, len(o.gaps))
	for _, gap := range o.gaps {
		gaps = append(gaps, gap)
	}
	return gaps
}

func (o *Orchestrator[K]) IsClean() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.pending) == 0 && len(o.gaps) == 0 && o.ledger.IsClean()
}
