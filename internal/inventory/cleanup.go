package k8s

import (
	"context"
	"fmt"
	"slices"
)

// Each completion result describes only work accepted by the coordinator so far.
func (s *executionState) status(interrupted bool) CompletionStatus {
	inv := resolveInventory(s.resolver.ledger)
	inv.Gaps = append(inv.Gaps, s.pipeline.Gaps()...)
	busy := false
	if s.discovery != nil {
		var gaps []string
		busy, gaps = s.discovery.status()
		busy = busy || len(s.dirty) > 0
		inv.Gaps = append(inv.Gaps, gaps...)
	}
	if interrupted {
		if busy {
			inv.Gaps = append(inv.Gaps, "Discovery still in progress when cleanup observation ended")
		}
		for _, target := range s.pipeline.PendingLookups() {
			scope := target.scope
			if scope == "" {
				scope = target.GVK.Kind + " " + target.Name
			}
			inv.Gaps = append(inv.Gaps, fmt.Sprintf("%s: initial lookup still pending", scope))
		}
	}
	slices.Sort(inv.Gaps)
	return CompletionStatus{Done: len(inv.PendingDeletion()) == 0 && !busy && s.pipeline.IsSettled() && len(inv.Gaps) == 0, Inventory: inv}
}

func (e *ExecutionInventory) Done() (result CompletionStatus) {
	e.coordinator.read(func(s *executionState) { result = s.status(false) })
	return
}

func (e *ExecutionInventory) interruptedInventory() (inv Inventory) {
	e.coordinator.read(func(s *executionState) { inv = s.status(true).Inventory })
	return
}

// WaitForDeletion subscribes to changes in the same command that checks completion.
func (e *ExecutionInventory) WaitForDeletion(ctx context.Context) (Inventory, error) {
	c := e.coordinator
	for {
		var status CompletionStatus
		var changed <-chan struct{}
		if !c.call(func(s *executionState) {
			status = s.status(false)
			if s.changed == nil {
				s.changed = make(chan struct{})
			}
			changed = s.changed
		}) {
			return e.interruptedInventory(), c.ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			return e.interruptedInventory(), err
		}
		if status.Done {
			return status.Inventory, nil
		}
		select {
		case <-ctx.Done():
			return e.interruptedInventory(), ctx.Err()
		case <-c.stopped:
			return e.interruptedInventory(), c.ctx.Err()
		case <-changed:
		}
	}
}
