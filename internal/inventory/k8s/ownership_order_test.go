package k8s

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type testDiscoveryFactory struct {
	kind    schema.GroupVersionKind
	resolve discoveryPassFunc
}

func (f testDiscoveryFactory) Projector() RelationshipProjector { return nil }

func (f testDiscoveryFactory) WatchRules() map[schema.GroupVersionKind]ParentReference { return nil }

func (f testDiscoveryFactory) Brain(EvidenceReader, ObjectReader) BrainFactory { return f }

func (f testDiscoveryFactory) Supports(kind schema.GroupVersionKind) bool { return f.kind == kind }

func (f testDiscoveryFactory) Pass() DiscoveryPass { return f.resolve }

func TestDiscoveryDispatchUsesResolverKinds(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	kind := schema.GroupVersionKind{Group: "test.example", Version: "v1", Kind: "TestSource"}
	supported := K8sKey{GVK: kind, Namespace: "work", Name: "supported", UID: "supported-uid"}
	unsupported := K8sKey{GVK: claimKind, Namespace: "work", Name: "unsupported", UID: "unsupported-uid"}
	calls := make(chan K8sKey, 2)
	factory := testDiscoveryFactory{
		kind: kind,
		resolve: func(_ context.Context, key K8sKey) (DiscoveryResult, error) {
			calls <- key
			return DiscoveryResult{}, nil
		},
	}
	tracker := NewTracker(nil, nil, nil, nil)
	e, err := beginExecution(ctx, tracker, "attempt", []string{"work"}, factory, "", WorkloadDiscovery{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	queued, ok := request(e, ctx, func(l *executionLoop) bool {
		for _, key := range []K8sKey{unsupported, supported} {
			l.observe(observation{item: core.Item[K8sKey]{Key: key}, created: l.cutoff}, false)
		}
		return l.outstanding[jobKey{kind: jobDiscover, key: unsupported}]
	})
	if !ok || queued {
		t.Fatalf("unsupported kind queued=%t, ledger responded=%t", queued, ok)
	}
	select {
	case got := <-calls:
		if got != supported {
			t.Fatalf("dispatched %v, want %v", got, supported)
		}
	case <-ctx.Done():
		t.Fatal("resolver did not receive the supported kind")
	}
}

func ledgerLoop() *executionLoop {
	return &executionLoop{
		ExecutionInventory: &ExecutionInventory{id: "attempt", logger: slog.Default()},
		cutoff:             time.Now().Truncate(time.Second), workload: map[string]bool{"work": true},
		ledger: newExecutionLedger(), gaps: make(map[string]struct{}), outstanding: make(map[jobKey]bool),
		failures:          make(map[jobKey]jobFailure),
		supportsDiscovery: func(schema.GroupVersionKind) bool { return false },
	}
}

func TestCutoffAndReplacement(t *testing.T) {
	l := ledgerLoop()
	key := K8sKey{GVK: claimKind, Namespace: "work", Name: "data", UID: "old"}
	old := observation{item: core.Item[K8sKey]{Key: key}, created: l.cutoff.Add(-time.Second), resourceVersion: "12"}
	l.observe(old, false)
	if l.ledger.resources[key].owned {
		t.Fatal("update of a pre-cutoff PVC was attributed")
	}
	current := old
	current.item.Key.UID = "current"
	current.created = l.cutoff
	current.resourceVersion = "13"
	l.observe(current, false)
	if !l.ledger.resources[current.item.Key].owned {
		t.Fatal("post-cutoff PVC was not attributed before Namespace observation")
	}
	l.observe(observation{item: core.Item[K8sKey]{Key: K8sKey{GVK: namespaceKind, Name: "work", UID: "ns"}}}, false)
	if len(l.gaps) != 1 {
		t.Fatalf("missing creation timestamp did not produce a gap: %v", l.gaps)
	}
}

func TestLateWorkerResultCannotRestoreDeletedUID(t *testing.T) {
	l := ledgerLoop()
	source := K8sKey{GVK: claimKind, Namespace: "work", Name: "data", UID: "claim"}
	l.observe(observation{item: core.Item[K8sKey]{Key: source}, created: l.cutoff}, false)
	key := K8sKey{GVK: schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolume"}, Name: "pv", UID: "disk"}
	item := observation{item: core.Item[K8sKey]{Key: key}, resourceVersion: "40"}
	l.observe(item, true)
	deleted := item
	deleted.item.State = core.StateDeleted
	l.observe(deleted, false)
	l.apply(jobResult{
		job:     inventoryJob{jobKey: jobKey{kind: jobDiscover, key: source}, revision: 1},
		targets: []observation{item},
	})
	if l.ledger.resources[key].item.State != core.StateDeleted {
		t.Fatal("late worker result restored a deleted object")
	}
}

func TestInboxOverflowKeepsSeparateCoverageSignal(t *testing.T) {
	e := &ExecutionInventory{ctx: t.Context(), inbox: make(chan func(*executionLoop), 1), losses: make(map[scopeLoss]struct{})}
	l := ledgerLoop()
	l.ExecutionInventory = e
	l.recovery = make(map[K8sKey]bool)
	scope := K8sKey{GVK: claimKind, Namespace: "work"}
	for range 10 {
		e.deliver(observation{}, scope)
	}
	l.takeLosses()
	if len(e.inbox) != 1 || len(l.gaps) != 1 || len(l.snapshotQueue) != 1 || !l.recovery[scope] {
		t.Fatalf("overflow was not coalesced and recorded: gaps %v, snapshot queue %v", l.gaps, l.snapshotQueue)
	}
}

func TestOutstandingJobsAreDeduplicatedByUIDAndKind(t *testing.T) {
	l := ledgerLoop()
	work := jobKey{kind: jobDiscover, key: K8sKey{GVK: claimKind, Namespace: "work", Name: "data", UID: "first"}}
	for range 4096 {
		l.enqueue(work)
	}
	lifecycle := work
	lifecycle.kind = jobLifecycle
	l.enqueue(lifecycle)
	replacement := work
	replacement.key.UID = "second"
	l.enqueue(replacement)
	if len(l.outstanding) != 3 || len(l.discoveryQueue) != 2 || len(l.lifecycleQueue) != 1 {
		t.Fatalf("queue grew with repeated events: outstanding=%d discovery=%d lifecycle=%d", len(l.outstanding), len(l.discoveryQueue), len(l.lifecycleQueue))
	}
}

func TestLifecycleResponseCannotSupersedeNewerEvidence(t *testing.T) {
	l := ledgerLoop()
	key := K8sKey{GVK: schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolume"}, Name: "pv", UID: "disk"}
	item := observation{item: core.Item[K8sKey]{Key: key}, resourceVersion: "20"}
	l.observe(item, true)
	job := l.nextJob(jobKey{kind: jobLifecycle, key: key})
	item.resourceVersion = "21"
	l.observe(item, true)
	l.apply(jobResult{job: job})
	record := l.ledger.resources[key]
	if record.item.State == core.StateDeleted || record.resourceVersion != "21" {
		t.Fatalf("late absence replaced newer evidence: %+v", record)
	}
}

func TestCleanupSnapshotDistinguishesAbsenceFromHistoryCoverage(t *testing.T) {
	l := ledgerLoop()
	l.scopes = map[K8sKey]bool{{GVK: claimKind, Namespace: "work"}: true}
	key := K8sKey{GVK: claimKind, Namespace: "work", Name: "data", UID: "claim"}
	l.observe(observation{item: core.Item[K8sKey]{Key: key}, created: l.cutoff, resourceVersion: "12"}, false)
	l.fences = map[schema.GroupVersionKind]scopeSnapshot{
		claimKind: {scopes: []K8sKey{key.collection()}, version: "20"},
	}
	result := l.cleanupResult(true)
	if len(result.Gaps) == 0 || len(result.NotDeleted) != 0 {
		t.Fatalf("snapshot proved absence but historical coverage was unverified: %+v", result)
	}
	if l.ledger.resources[key].item.State == core.StateDeleted {
		t.Fatal("unfenced snapshot closed ledger history to delayed events")
	}
}
