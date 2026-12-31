package k8s_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/discovery"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/watch"
)

func openFixtureCluster(t *testing.T, api *kubeFixture) *k8s.Cluster {
	t.Helper()
	cfg, err := kube.Config(api.config)
	if err != nil {
		t.Fatal(err)
	}
	cfg.QPS, cfg.Burst = 500, 500
	cluster, err := k8s.OpenCluster(t.Context(), cfg, nil, discovery.Factory{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)
	return cluster
}

func beginFixtureAttempt(t *testing.T, cluster *k8s.Cluster, id string, names ...string) *k8s.ExecutionInventory {
	t.Helper()
	execution, err := cluster.BeginExecution(t.Context(), id, names, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(execution.Close)
	return execution.(*k8s.ExecutionInventory)
}

func waitForUIDs(t *testing.T, execution *k8s.ExecutionInventory, uids ...string) k8s.Inventory {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	result, err := waitForInventory(ctx, execution, func(inventory k8s.Inventory) bool {
		for _, uid := range uids {
			if !slices.ContainsFunc(inventory.History, func(record k8s.Record) bool {
				return string(record.Item.Key.UID) == uid
			}) {
				return false
			}
		}
		return true
	})
	if err != nil {
		t.Fatalf("missing ledger UIDs %v: %+v: %v", uids, execution.Inventory(), err)
	}
	return result
}

func TestDelayedWatchKeepsShortLivedClaimAndReplacement(t *testing.T) {
	gate := make(chan struct{})
	api := newKubeFixture(t, gate)
	cluster := openFixtureCluster(t, api)
	execution := beginFixtureAttempt(t, cluster, "attempt", "work")
	other := beginFixtureAttempt(t, cluster, "other", "other")
	other.Close()
	startupLists, _, initialWatches, _ := api.requestStats()
	if initialWatches < 2 || startupLists != initialWatches || api.watchOpen.Load() != initialWatches {
		t.Fatalf("startup lists=%d watches=%d active=%d", startupLists, initialWatches, api.watchOpen.Load())
	}

	claim := kubeObject("PersistentVolumeClaim", "work", "data", "short-lived", map[string]any{"volumeName": "retained"})
	retained := kubeObject("PersistentVolume", "", "retained", "pv-retained", map[string]any{
		"claimRef": map[string]any{"namespace": "work", "name": "data", "uid": "short-lived"},
	})
	replacement := kubeObject("PersistentVolumeClaim", "work", "data", "replacement", nil)
	foreign := kubeObject("PersistentVolumeClaim", "unregistered", "data", "foreign", nil)
	api.publish(watch.Modified, claim)
	api.publish(watch.Added, retained)
	api.publish(watch.Deleted, claim)
	api.publish(watch.Modified, replacement)
	api.publish(watch.Added, foreign)

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	out, err := execution.WaitClean(ctx)
	cancel()
	if err == nil || len(out.NotDeleted) != 1 || out.NotDeleted[0].UID != "replacement" || len(out.Gaps) == 0 {
		t.Fatalf("snapshot left a surviving PVC or watch history unaccounted for: %+v, %v", out, err)
	}
	close(gate)
	result := waitForUIDs(t, execution, "short-lived", "pv-retained", "replacement")
	if len(result.History) != 3 {
		t.Fatalf("unregistered object entered ledger: %+v", result.History)
	}
	api.publish(watch.Deleted, replacement)
	api.publish(watch.Deleted, retained)
	ctx, cancel = context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	out, err = execution.WaitClean(ctx)
	if err != nil || len(out.Gaps) != 0 || len(out.NotDeleted) != 0 {
		t.Fatalf("cleanup did not settle after delayed delivery: %+v, %v", out, err)
	}
	_, _, total, _ := api.requestStats()
	if total != initialWatches {
		t.Fatalf("attempts changed watch count: %d -> %d", initialWatches, total)
	}
}

func TestCleanupRequiresWatchProgressForDeletedObjects(t *testing.T) {
	gate := make(chan struct{})
	api := newKubeFixture(t, gate)
	execution := beginFixtureAttempt(t, openFixtureCluster(t, api), "coverage", "work")
	claim := kubeObject("PersistentVolumeClaim", "work", "data", "short-lived", nil)
	api.publish(watch.Added, claim)
	api.publish(watch.Deleted, claim)

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	result, err := execution.WaitClean(ctx)
	if err != nil || len(result.Gaps) == 0 || len(result.NotDeleted) != 0 {
		t.Fatalf("expected unverified historical coverage: %+v, %v", result, err)
	}
	close(gate)
	waitForUIDs(t, execution, "short-lived")
	result, err = execution.WaitClean(t.Context())
	if err != nil || len(result.Gaps) != 0 || len(result.NotDeleted) != 0 {
		t.Fatalf("coverage did not settle after watch progress: %+v, %v", result, err)
	}
}

func TestLateBindingAndAttachment(t *testing.T) {
	t.Parallel()
	gate := make(chan struct{})
	close(gate)
	api := newKubeFixture(t, gate)
	execution := beginFixtureAttempt(t, openFixtureCluster(t, api), "late-attachment", "work")
	claim := kubeObject("PersistentVolumeClaim", "work", "data", "claim", nil)
	pod := kubeObject("Pod", "work", "app", "pod", map[string]any{
		"volumes": []any{map[string]any{"persistentVolumeClaim": map[string]any{"claimName": "data"}}},
	})
	api.publish(watch.Added, claim)
	api.publish(watch.Added, pod)
	waitForUIDs(t, execution, "claim", "pod")

	pv := kubeObject("PersistentVolume", "", "pv", "pv", map[string]any{
		"claimRef": map[string]any{"namespace": "work", "name": "data", "uid": "claim"},
		"csi":      map[string]any{"driver": "storage.example", "volumeHandle": "disk"},
	})
	api.publish(watch.Added, pv)
	claim.Object["spec"] = map[string]any{"volumeName": "pv"}
	api.publish(watch.Modified, claim)
	waitForUIDs(t, execution, "pv")

	_ = unstructured.SetNestedField(pod.Object, "node-b", "spec", "nodeName")
	api.publish(watch.Modified, pod)
	attachment := kubeObject("VolumeAttachment", "", "custom", "va", map[string]any{
		"source": map[string]any{"persistentVolumeName": "pv"}, "nodeName": "node-b", "attacher": "storage.example",
	})
	attachment.SetAPIVersion("storage.k8s.io/v1")
	attachment.SetFinalizers([]string{"test/hold"})
	api.publish(watch.Added, attachment)
	result := waitForUIDs(t, execution, "va")
	for _, record := range result.History {
		if record.Item.Key.UID == "va" && !slices.Equal(record.Item.Diagnostics, []string{"test/hold"}) {
			t.Fatalf("attachment watch lost finalizers: %+v", record)
		}
	}
}

func TestStorageClassDiscoversProfile(t *testing.T) {
	gate := make(chan struct{})
	close(gate)
	api := newKubeFixture(t, gate)
	execution := beginFixtureAttempt(t, openFixtureCluster(t, api), "named", "work")
	class := kubeObject("StorageClass", "", "sc", "sc", nil)
	class.SetAPIVersion("storage.k8s.io/v1")
	class.SetLabels(map[string]string{kube.ExecutionLabel: "named"})
	profile := kubeObject("StorageProfile", "", "sc", "profile", nil)
	profile.SetAPIVersion("cdi.kubevirt.io/v1beta1")
	profile.Object["metadata"].(map[string]any)["ownerReferences"] = []any{map[string]any{
		"apiVersion": class.GetAPIVersion(), "kind": class.GetKind(), "name": class.GetName(), "uid": string(class.GetUID()),
	}}
	api.publish(watch.Added, class)
	api.publish(watch.Added, profile)
	if err := execution.TrackNamed(core.Resource{Source: "kubernetes", APIVersion: class.GetAPIVersion(), Kind: class.GetKind(), Name: class.GetName()}); err != nil {
		t.Fatal(err)
	}
	waitForUIDs(t, execution, "sc", "profile")
	for _, item := range []*unstructured.Unstructured{class, profile} {
		api.publish(watch.Deleted, item)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	result, err := execution.WaitClean(ctx)
	if err != nil || len(result.Gaps) != 0 || len(result.NotDeleted) != 0 {
		t.Fatalf("unwatched resources did not settle: %+v, %v", result, err)
	}
}

func TestExpiredWatchReconcilesCurrentScopeAndRetainsGap(t *testing.T) {
	gate := make(chan struct{})
	close(gate)
	expiry := make(chan struct{})
	api := newKubeFixture(t, gate)
	api.expirePVC = expiry
	execution := beginFixtureAttempt(t, openFixtureCluster(t, api), "recovery", "work")
	watches := api.reqWatch.Load()
	close(expiry)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := waitForInventory(ctx, execution, func(i k8s.Inventory) bool {
		return strings.Contains(strings.Join(i.Gaps, " "), "watch history lost")
	}); err != nil {
		t.Fatal("watch expiry did not produce a coverage gap", err)
	}
	claim := kubeObject("PersistentVolumeClaim", "work", "data", "recovered", nil)
	api.publish(watch.Added, claim)
	waitForUIDs(t, execution, "recovered")
	api.publish(watch.Deleted, claim)
	result, err := execution.WaitClean(ctx)
	if err != nil || len(result.Gaps) != 1 || !strings.Contains(result.Gaps[0], "watch history lost") || len(result.NotDeleted) != 0 {
		t.Fatalf("history-loss recovery did not keep the historical gap: %+v, %v", result, err)
	}
	if count := api.reqWatch.Load(); count != watches+1 {
		t.Fatalf("watch expiry reopened %d streams, want 1", count-watches)
	}
}

func TestUnresolvedRelationshipDoesNotBecomeTimeout(t *testing.T) {
	gate := make(chan struct{})
	close(gate)
	api := newKubeFixture(t, gate)
	execution := beginFixtureAttempt(t, openFixtureCluster(t, api), "unresolved", "work")
	claim := kubeObject("PersistentVolumeClaim", "work", "data", "claim", map[string]any{"volumeName": "never-seen"})
	api.publish(watch.Added, claim)
	api.publish(watch.Deleted, claim)
	waitForUIDs(t, execution, "claim")
	ctx, cancel := context.WithTimeout(t.Context(), 350*time.Millisecond)
	defer cancel()
	result, err := execution.WaitClean(ctx)
	if err != nil || len(result.NotDeleted) != 0 || !strings.Contains(strings.Join(result.Gaps, " "), "expected PersistentVolume never-seen") {
		t.Fatalf("unresolved relationship did not settle as unverified: %+v, %v", result, err)
	}
}
