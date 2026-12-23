package k8s

import (
	"context"
	"time"

	"errors"
)

func (e *ExecutionInventory) discover() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-ticker.C:
			e.mu.Lock()
			refresh := len(e.confirmation) != 0
			if !e.discoveryDirty && len(e.discoveryErrors) == 0 && !refresh {
				e.mu.Unlock()
				continue
			}
			e.discoveryBusy = true
			e.mu.Unlock()
			if refresh {
				ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
				e.Refresh(ctx)
				cancel()
			}
			e.mu.Lock()
			e.discoveryDirty = false
			keys := e.discoveryKeys()
			e.mu.Unlock()
			for _, key := range keys {
				ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
				targets, err := e.brain.Related(ctx, key)
				e.mu.Lock()
				for _, target := range targets {
					if target.UID != "" {
						e.verified[target] = struct{}{}
					}
				}
				e.reconcileOwnership()
				e.mu.Unlock()
				for _, target := range targets {
					err = errors.Join(err, e.tracking.TrackObject(ctx, target))
				}
				cancel()
				e.mu.Lock()
				if err != nil {
					e.discoveryErrors[key] = err.Error()
				} else {
					delete(e.discoveryErrors, key)
				}
				e.mu.Unlock()
			}
			e.mu.Lock()
			e.discoveryBusy = false
			e.signal()
			e.mu.Unlock()
		}
	}
}
