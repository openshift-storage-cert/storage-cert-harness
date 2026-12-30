package core

import (
	"context"
	"errors"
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

type Brain[K comparable] interface {
	// Related returns only resources individually verified for cleanup attribution, even when it also returns an error.
	Related(context.Context, K) ([]K, error)
}

// ErrTargetGone signals that a tracked target is confirmed absent: the
// caller should record it as deleted rather than as a discovery failure.
var ErrTargetGone = errors.New("target confirmed absent")
