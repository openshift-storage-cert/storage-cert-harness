package k8s

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

// failingBrain fails Related for one key forever and succeeds for the rest.
type failingBrain struct {
	mu     sync.Mutex
	calls  map[string]int
	fail   K8sKey
	succeed bool
}

func (b *failingBrain) Pass() core.Brain[K8sKey] { return b }

func (b *failingBrain) Related(_ context.Context, key K8sKey) ([]K8sKey, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.calls == nil {
		b.calls = map[string]int{}
	}
	b.calls[key.Name]++
	if key == b.fail && !b.succeed {
		return nil, errors.New("multiple PV targets match claim UIDs")
	}
	return nil, nil
}

// TestPersistentDiscoveryErrorBecomesGap pins the live-found dead-wait fix:
// an unresolvable discovery error must stop blocking readiness after
// discoveryFailureLimit consecutive passes, surface as gap evidence (status
// unverified), and clear when a later pass succeeds.
func TestPersistentDiscoveryErrorBecomesGap(t *testing.T) {
	previousRetry := discoveryRetryInterval
	discoveryRetryInterval = 50 * time.Millisecond
	t.Cleanup(func() { discoveryRetryInterval = previousRetry })

	failKey := K8sKey{GVK: claimKind, Namespace: "work", Name: "ambiguous", UID: "uid-a"}
	goodKey := K8sKey{GVK: claimKind, Namespace: "work", Name: "clear", UID: "uid-b"}
	brain := &failingBrain{fail: failKey}
	execution := &ExecutionInventory{
		ctx: t.Context(), brain: brain, ledger: newExecutionLedger(),
		initial: map[K8sKey]struct{}{}, changed: make(chan struct{}),
	}
	for _, key := range []K8sKey{failKey, goodKey} {
		execution.ledger.put(key, resourceRecord{
			observation: observation{item: core.Item[K8sKey]{Key: key}},
			observed:    true, owned: true,
		})
	}
	execution.discoveryDirty = true

	done := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { defer close(done); execution.discoverWith(ctx) }()

	// After the failure limit the gate must open (no blocking errors) and
	// the gap must appear in the inventory.
	deadline := time.After(10 * time.Second)
	for {
		inv := execution.Inventory()
		if !execution.ledger.blocked() && strings.Contains(strings.Join(inv.Gaps, ";"), "unresolved discovery") {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("persistent discovery error never promoted: blocked=%v gaps=%v",
				execution.ledger.blocked(), inv.Gaps)
		case <-time.After(10 * time.Millisecond):
		}
	}
	inv := execution.Inventory()
	if !strings.Contains(strings.Join(inv.Gaps, ";"), "multiple PV targets") {
		t.Fatalf("expected the discovery error text as a gap: %v", inv.Gaps)
	}

	// A later resolution clears the gap and stops the retries from gating.
	brain.mu.Lock()
	brain.succeed = true
	brain.mu.Unlock()
	execution.mu.Lock()
	execution.discoveryDirty = true
	execution.mu.Unlock()
	deadline = time.After(10 * time.Second)
	for {
		inv := execution.Inventory()
		if !strings.Contains(strings.Join(inv.Gaps, ";"), "unresolved discovery") {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("resolved discovery gap never cleared: %v", inv.Gaps)
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	<-done
}
