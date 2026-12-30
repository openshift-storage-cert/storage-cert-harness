package k8s

import (
	"context"
	"errors"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// discoveryRetryInterval is how often failed discovery passes retry; a var
// for tests.
var discoveryRetryInterval = 10 * time.Second

// discoveryFailureLimit is how many consecutive failed passes a discovery
// error survives before it promotes to gap evidence: an unresolvable
// relation (e.g. an ambiguous claim→PV match) must surface as "unverified",
// not block the cleanup gate until the deadline.
const discoveryFailureLimit = 5

func (e *ExecutionInventory) discover() {
	e.discoverWith(e.ctx)
}

// hasStream reports whether the kind has an active watch stream; targets
// without one are lazy-GET and need observation from the discovery pass.
func (t *K8sTracker) hasStream(gvk schema.GroupVersionKind) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, exists := t.streams[gvk]
	return exists
}

// observeLazyTarget GETs a streamless owned target and records the obser-
// vation so state (finalizers, deletion timestamp) stays current. A 404
// marks the target deleted; a failed GET is a discovery error, not silent.
// Stream-watched targets are skipped (their events already observe them).
func (e *ExecutionInventory) observeLazyTarget(ctx context.Context, key K8sKey) {
	tracker, ok := e.tracker.(*K8sTracker)
	if !ok || tracker.hasStream(key.GVK) {
		return
	}
	item, found, err := tracker.GetObject(ctx, key)
	e.mu.Lock()
	defer e.mu.Unlock()
	record := e.ledger.resources[key]
	if err != nil {
		record.discoveryError = err.Error()
		e.ledger.put(key, record)
		return
	}
	if !found {
		record.item.State = core.StateDeleted
		record.observed = true
		e.ledger.put(key, record)
		return
	}
	record.observation = tracker.projectObservation(item)
	record.observed = true
	e.ledger.put(key, record)
}

func (e *ExecutionInventory) discoverWith(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var retryAfter time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			e.mu.Lock()
			if !e.discoveryDirty && (now.Before(retryAfter) || (len(e.ledger.discoveryErrors()) == 0 && !e.ledger.hasDiscoveryGaps())) {
				e.mu.Unlock()
				continue
			}
			e.discoveryBusy = true
			e.discoveryDirty = false
			keys := e.ledger.discoveryKeys()
			e.mu.Unlock()
			pass := e.brain.Pass()
			for _, key := range keys {
				ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
				targets, err := pass.Related(ctx, key)
				e.mu.Lock()
				for _, target := range targets {
					if target.UID != "" {
						e.ledger.verify(target)
					}
					err = errors.Join(err, e.ledger.track(ctx, e.tracker, target))
				}
			record := e.ledger.resources[key]
			record.discoveryError = ""
			if errors.Is(err, core.ErrTargetGone) {
				// Lazy-GET liveness: a 404 on an owned cluster-scoped
				// target is confirmed absence, not a discovery failure.
				record.item.State = core.StateDeleted
				record.observed = true
				record.discoveryFailures = 0
				record.discoveryGap = ""
				err = nil
			} else if err != nil {
				record.discoveryFailures++
				if record.discoveryFailures >= discoveryFailureLimit {
					record.discoveryGap = err.Error()
				} else {
					record.discoveryError = err.Error()
				}
			} else {
				record.discoveryFailures = 0
				record.discoveryGap = ""
			}
			e.ledger.put(key, record)
			// Targets without a stream never receive observation events:
			// the GET that verified them IS the observation. Re-observe
			// each pass so state (finalizers, deletion timestamp) stays
			// current and deletions are detected without a watcher.
			if err == nil && record.owned {
				e.observeLazyTarget(ctx, key)
			}
				e.mu.Unlock()
				cancel()
			}
			// Reconcile once per pass: verify() flips above are picked up
			// here or by the next tick; per-key scans are quadratic at scale.
			e.mu.Lock()
			e.reconcileOwnership()
			e.discoveryBusy = false
			retryAfter = time.Now().Add(discoveryRetryInterval)
			e.signal()
			e.mu.Unlock()
		}
	}
}
