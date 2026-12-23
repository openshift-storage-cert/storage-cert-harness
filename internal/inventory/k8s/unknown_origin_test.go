package k8s

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type unknownEvidence map[K8sKey]Evidence

func (e unknownEvidence) Evidence(key K8sKey) (Evidence, bool) {
	v, ok := e[key]
	return v, ok
}

func (unknownEvidence) FindEvidence(schema.GroupVersionKind, string, string) []Evidence {
	return nil
}

func TestUnknownOwnershipDoesNotDelayCleanup(t *testing.T) {
	old := K8sKey{Namespace: "work", Name: "old", UID: "old-uid"}
	owned := K8sKey{Namespace: "work", Name: "owned", UID: "owned-uid"}
	scope := K8sKey{Namespace: "work"}
	evidence := unknownEvidence{
		old:   {OriginUnknown: true},
		owned: {OriginUnknown: true, Labels: map[string]string{kube.ExecutionLabel: "attempt"}},
	}
	e := &ExecutionInventory{
		id: "attempt", ctx: t.Context(), tracker: &failingTracker{}, evidence: evidence,
		ledger: core.NewMemoryLedger[K8sKey](), unowned: map[K8sKey]core.Event[K8sKey]{},
		workload: map[string]struct{}{"work": {}}, namespaces: map[string]K8sKey{"work": {}},
		verified: map[K8sKey]struct{}{},
		changed:  make(chan struct{}),
	}
	e.tracking = inventory.NewTracking[K8sKey](e.tracker, e.ledger)
	e.tracking.Apply(core.Event[K8sKey]{Type: core.EventGap, Key: scope, Diagnostic: "initial list failed", HistoryLost: true})
	e.observe(core.Event[K8sKey]{Type: core.EventUpsert, Item: core.Item[K8sKey]{Key: old}})
	e.observe(core.Event[K8sKey]{Type: core.EventUpsert, Item: core.Item[K8sKey]{Key: owned}})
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
	e.observe(core.Event[K8sKey]{Type: core.EventDelete, Item: core.Item[K8sKey]{Key: owned}})
	e.discoveryDirty = false
	result, err := e.WaitClean(t.Context())
	if err != nil || len(result.NotDeleted) != 0 || len(result.Gaps) != 2 || !strings.Contains(strings.Join(result.Gaps, " "), "old-uid") {
		t.Fatalf("unknown ownership was not reported: result=%+v err=%v", result, err)
	}
}

func TestVerifiedRelationshipClaimsUnknownObject(t *testing.T) {
	key := K8sKey{Namespace: "work", Name: "disk", UID: "uid"}
	e := &ExecutionInventory{
		id: "attempt", evidence: unknownEvidence{key: {OriginUnknown: true}},
		ledger: core.NewMemoryLedger[K8sKey](), unowned: map[K8sKey]core.Event[K8sKey]{},
		verified: map[K8sKey]struct{}{},
	}
	e.tracking = inventory.NewTracking[K8sKey](e.tracker, e.ledger)
	e.observe(core.Event[K8sKey]{Type: core.EventUpsert, Item: core.Item[K8sKey]{Key: key}})
	if e.ledger.Has(key) {
		t.Fatal("unknown object was claimed without evidence")
	}
	e.verified[key] = struct{}{}
	e.reconcileOwnership()
	if !e.ledger.Has(key) || len(e.unowned) != 0 {
		t.Fatal("verified object was not claimed")
	}
}
