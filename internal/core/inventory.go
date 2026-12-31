package core

import "time"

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
