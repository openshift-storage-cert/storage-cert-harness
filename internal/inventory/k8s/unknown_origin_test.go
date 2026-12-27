package k8s

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
)

func TestUnknownOwnershipDoesNotDelayCleanup(t *testing.T) {
	old := K8sKey{Namespace: "work", Name: "old", UID: "old-uid"}
	owned := K8sKey{Namespace: "work", Name: "owned", UID: "owned-uid"}
	scope := K8sKey{Namespace: "work"}
	evidence := map[K8sKey]Evidence{
		old:   {OriginUnknown: true},
		owned: {OriginUnknown: true, Labels: map[string]string{kube.ExecutionLabel: "attempt"}},
	}
	e := &ExecutionInventory{
		id: "attempt", ctx: t.Context(), tracker: &failingTracker{},
		ledger: newExecutionLedger(), changed: make(chan struct{}),
	}
	e.ledger.status(core.Event[K8sKey]{Type: core.EventGap, Key: scope, Diagnostic: "initial list failed", HistoryLost: true})
	e.ledger.status(core.Event[K8sKey]{Type: core.EventLookupDone, Key: scope})
	e.observe(resourceEvent(scope, core.EventUpsert, observation{item: core.Item[K8sKey]{Key: old}, evidence: evidence[old]}))
	e.observe(resourceEvent(scope, core.EventUpsert, observation{item: core.Item[K8sKey]{Key: owned}, evidence: evidence[owned]}))
	e.discoveryDirty = false
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	blocked, err := e.WaitClean(ctx)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("owned resource did not block cleanup: %v", err)
	}
	if len(blocked.NotDeleted) != 1 || blocked.NotDeleted[0].UID != string(owned.UID) {
		t.Fatalf("cleanup blockers = %+v, want %s", blocked.NotDeleted, owned.UID)
	}
	e.observe(resourceEvent(scope, core.EventDelete, observation{item: core.Item[K8sKey]{Key: owned}}))
	e.discoveryDirty = false
	result, err := e.WaitClean(t.Context())
	if err != nil || len(result.NotDeleted) != 0 || len(result.Gaps) != 2 || !strings.Contains(strings.Join(result.Gaps, " "), "old-uid") {
		t.Fatalf("unknown ownership was not reported: result=%+v err=%v", result, err)
	}
}

func TestVerifiedRelationshipClaimsUnknownObject(t *testing.T) {
	key := K8sKey{Namespace: "work", Name: "disk", UID: "uid"}
	e := &ExecutionInventory{id: "attempt", ledger: newExecutionLedger()}
	e.observe(resourceEvent(K8sKey{}, core.EventUpsert, observation{
		item: core.Item[K8sKey]{Key: key}, evidence: Evidence{OriginUnknown: true},
	}))
	if e.ledger.resources[key].owned {
		t.Fatal("unknown object was claimed without evidence")
	}
	e.ledger.verify(key)
	e.reconcileOwnership()
	if !e.ledger.resources[key].owned {
		t.Fatal("verified object was not claimed")
	}
}
