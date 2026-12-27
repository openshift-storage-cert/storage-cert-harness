package k8s

import (
	"context"
	"errors"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

const discoveryRetryInterval = 10 * time.Second

func (e *ExecutionInventory) discover() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var retryAfter time.Time
	for {
		select {
		case <-e.ctx.Done():
			return
		case now := <-ticker.C:
			e.mu.Lock()
			if !e.discoveryDirty && (now.Before(retryAfter) || len(e.ledger.discoveryErrors()) == 0) {
				e.mu.Unlock()
				continue
			}
			e.discoveryBusy = true
			e.discoveryDirty = false
			keys := e.ledger.discoveryKeys()
			e.mu.Unlock()
			brain := e.brain
			if batched, ok := brain.(interface{ ForDiscoveryPass() core.Brain[K8sKey] }); ok {
				brain = batched.ForDiscoveryPass()
			}
			for _, key := range keys {
				ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
				targets, err := brain.Related(ctx, key)
				e.mu.Lock()
				for _, target := range targets {
					if target.UID != "" {
						e.ledger.verify(target)
					}
					err = errors.Join(err, e.ledger.track(ctx, e.tracker, target))
				}
				e.reconcileOwnership()
				record := e.ledger.resources[key]
				record.discoveryError = ""
				if err != nil {
					record.discoveryError = err.Error()
				}
				e.ledger.resources[key] = record
				e.mu.Unlock()
				cancel()
			}
			e.mu.Lock()
			e.discoveryBusy = false
			retryAfter = time.Now().Add(discoveryRetryInterval)
			e.signal()
			e.mu.Unlock()
		}
	}
}
