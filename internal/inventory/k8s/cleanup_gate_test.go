package k8s_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/watch"
)

// A cleanup gate can only settle when its job queue is momentarily idle, but the
// loop relaunches a full discovery pass every reconcile interval. When one pass
// takes longer than that interval, the refill lands in the same loop iteration
// that drained the queue, so the gate can never observe the idle moment and
// times out reporting "inventory verification still pending" even with zero
// surviving objects. Records whose discovery already resolved their current
// content are stamped and skipped during cleanup, which lets the queue drain
// and the gate settle.
func TestCleanupSettlesWhenDiscoveryPassOutlastsReconcile(t *testing.T) {
	gate := make(chan struct{})
	close(gate)
	api := newKubeFixture(t, gate)
	execution := beginFixtureAttempt(t, openFixtureCluster(t, api), "starve", "work")

	const count = 100
	var uids []string
	var claims, volumes []*unstructured.Unstructured
	for i := range count {
		name := fmt.Sprintf("chain-%d", i)
		claims = append(claims, kubeObject("PersistentVolumeClaim", "work", name, name+"-claim",
			map[string]any{"volumeName": name + "-pv"}))
		volumes = append(volumes, kubeObject("PersistentVolume", "", name+"-pv", name+"-pv", map[string]any{
			"claimRef": map[string]any{"namespace": "work", "name": name, "uid": name + "-claim"},
		}))
		uids = append(uids, name+"-claim", name+"-pv")
	}
	for _, pv := range volumes {
		api.publish(watch.Added, pv)
	}
	for _, claim := range claims {
		api.publish(watch.Added, claim)
	}
	waitForUIDs(t, execution, uids...)
	for _, pv := range volumes {
		api.publish(watch.Deleted, pv)
	}
	for _, claim := range claims {
		api.publish(watch.Deleted, claim)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	result, err := execution.WaitClean(ctx)
	if err != nil || len(result.Gaps) != 0 || len(result.NotDeleted) != 0 {
		t.Fatalf("fast cleanup did not settle: %+v, %v", result, err)
	}

	// Slow every GET beyond the 10s reconcile interval: a full discovery pass
	// over the ledger now outlasts the tick that refills it.
	api.getDelay.Store(int64(500 * time.Millisecond))
	time.Sleep(11 * time.Second) // let a tick launch the first slow pass

	slow, cancelSlow := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancelSlow()
	result, err = execution.WaitClean(slow)
	if err != nil {
		t.Fatalf("slow cleanup wait failed: %v", err)
	}
	if strings.Contains(strings.Join(result.Gaps, ";"), "inventory verification still pending") {
		t.Fatalf("cleanup starved on repeated discovery passes: %+v", result.Gaps)
	}
	if len(result.Gaps) != 0 || len(result.NotDeleted) != 0 {
		t.Fatalf("cleanup did not settle: %+v", result)
	}
}

// Skipping stamped records during cleanup must not hide records that change
// mid-gate: a re-bound claim invalidates its stamp, the next pass resolves the
// new target, and the gate waits for that target's deletion.
func TestCleanupRediscoversChangedRecordsWhileSkippingStamped(t *testing.T) {
	gate := make(chan struct{})
	close(gate)
	api := newKubeFixture(t, gate)
	execution := beginFixtureAttempt(t, openFixtureCluster(t, api), "rebind", "work")

	claim := kubeObject("PersistentVolumeClaim", "work", "data", "claim-uid", map[string]any{"volumeName": "pv-a"})
	volumeA := kubeObject("PersistentVolume", "", "pv-a", "pv-a-uid", map[string]any{
		"claimRef": map[string]any{"namespace": "work", "name": "data", "uid": "claim-uid"},
	})
	api.publish(watch.Added, volumeA)
	api.publish(watch.Added, claim)
	waitForUIDs(t, execution, "claim-uid", "pv-a-uid")

	// Open the cleanup gate; live survivors keep it busy while reconciles run.
	wait, cancelWait := context.WithTimeout(t.Context(), 200*time.Millisecond)
	_, _ = execution.WaitClean(wait)
	cancelWait()

	volumeB := kubeObject("PersistentVolume", "", "pv-b", "pv-b-uid", map[string]any{
		"claimRef": map[string]any{"namespace": "work", "name": "data", "uid": "claim-uid"},
	})
	api.publish(watch.Added, volumeB)
	claim.Object["spec"] = map[string]any{"volumeName": "pv-b"}
	api.publish(watch.Modified, claim)
	waitForUIDs(t, execution, "pv-b-uid")

	for _, item := range []*unstructured.Unstructured{volumeA, volumeB, claim} {
		api.publish(watch.Deleted, item)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	result, err := execution.WaitClean(ctx)
	if err != nil || len(result.Gaps) != 0 || len(result.NotDeleted) != 0 {
		t.Fatalf("cleanup did not settle after rebind: %+v, %v", result, err)
	}
}

// A discovery job that fails must never count as resolved: the record stays
// unstamped, so cleanup keeps retrying it on every reconcile pass.
func TestCleanupRetriesUnresolvedDiscoveryWhileCleaning(t *testing.T) {
	gate := make(chan struct{})
	close(gate)
	api := newKubeFixture(t, gate)
	execution := beginFixtureAttempt(t, openFixtureCluster(t, api), "unresolved", "work")

	claim := kubeObject("PersistentVolumeClaim", "work", "data", "claim-uid", map[string]any{"volumeName": "ghost-pv"})
	api.publish(watch.Added, claim)
	api.publish(watch.Deleted, claim)
	waitForUIDs(t, execution, "claim-uid")

	wait, cancelWait := context.WithTimeout(t.Context(), 200*time.Millisecond)
	_, _ = execution.WaitClean(wait) // open the cleanup gate
	cancelWait()

	gets := api.reqGet.Load()
	time.Sleep(12 * time.Second) // at least one reconcile retry during cleanup

	inventory := execution.Inventory()
	if !strings.Contains(strings.Join(inventory.Gaps, ";"), "expected PersistentVolume ghost-pv") {
		t.Fatalf("unresolved discovery gap missing: %v", inventory.Gaps)
	}
	if retried := api.reqGet.Load() - gets; retried < 1 {
		t.Fatalf("failed discovery was not retried during cleanup: %d retries", retried)
	}
}

// Un-watched owned records (cluster-scoped discovery targets like PVs) must be
// liveness-polled during the run, not only after the cleanup gate opens;
// otherwise a target deleted mid-run stays a phantom survivor until cleanup.
func TestUnwatchedTargetsAreLivenessCheckedDuringRun(t *testing.T) {
	gate := make(chan struct{})
	close(gate)
	api := newKubeFixture(t, gate)
	execution := beginFixtureAttempt(t, openFixtureCluster(t, api), "liveness", "work")

	claim := kubeObject("PersistentVolumeClaim", "work", "data", "claim-uid", map[string]any{"volumeName": "disk"})
	volume := kubeObject("PersistentVolume", "", "disk", "pv-uid", map[string]any{
		"claimRef": map[string]any{"namespace": "work", "name": "data", "uid": "claim-uid"},
	})
	api.publish(watch.Added, volume)
	api.publish(watch.Added, claim)
	waitForUIDs(t, execution, "claim-uid", "pv-uid")

	// Both vanish mid-run; the PV has no watch, so only tick polling can see it.
	api.publish(watch.Deleted, claim)
	api.publish(watch.Deleted, volume)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	snapshot, err := waitForInventory(ctx, execution, func(inventory k8s.Inventory) bool {
		return slices.ContainsFunc(inventory.History, func(record k8s.Record) bool {
			return record.Item.Key.UID == "pv-uid" && record.Item.State == core.StateDeleted
		})
	})
	if err != nil {
		t.Fatalf("phantom PV survived the run: %+v", snapshot.History)
	}
}
