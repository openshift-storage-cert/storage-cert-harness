package inventory

import (
	"context"
)

// FirstExecution returns the execution whose baseline was captured at startup.
func (o *Observer) FirstExecution() *ExecutionInventory { return o.first }

// Done reports whether the currently known objects are deleted.
func (e *ExecutionInventory) Done() CompletionStatus {
	inventory := e.Inventory()
	return CompletionStatus{
		Done:      len(inventory.Survivors) == 0,
		Inventory: inventory,
	}
}

// WaitForDeletion keeps terminating UIDs in scope until the API reports deletion.
func (e *ExecutionInventory) WaitForDeletion(ctx context.Context) (Inventory, error) {
	o := e.observer
	for {
		if o.tracker != nil && ctx.Err() == nil {
			o.tracker.refresh(ctx)
		}
		o.mu.Lock()
		if o.changed == nil {
			o.changed = make(chan struct{})
		}
		changed := o.changed
		s := e.inventoryLocked()
		o.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return s, err
		}
		if len(s.Survivors) == 0 {
			return s, nil
		}
		select {
		case <-ctx.Done():
			return s, ctx.Err()
		case <-o.ctx.Done():
			return s, o.ctx.Err()
		case <-changed:
		}
	}
}
