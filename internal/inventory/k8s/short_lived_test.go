package k8s_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/discovery"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
)

// TestShortLivedChainLazyGet pins the no-cluster-watch design: PVCs live and
// die at shrinking lifetimes (5ms → sub-ms), and the discovery chain still
// resolves PVC → PV → VA through retained evidence plus lazy GETs. No
// cluster-scoped stream exists — the PV and VA are only reachable by name.
func TestShortLivedChainLazyGet(t *testing.T) {
	const (
		id        = "short-lived"
		namespace = "work"
		pvcName   = "disk"
		pvName    = "pv-disk"
	)
	vaName := fmt.Sprintf("csi-%x", sha256.Sum256([]byte("handle-astorage.examplenode-a")))

	gate := make(chan struct{})
	close(gate)
	api := newKubeFixture(t, gate)

	// The PV and VA exist on the "cluster" (the fixture's item map) but are
	// never watched — discovery must reach them by lazy GET.
	pv := kubeObject("PersistentVolume", "", pvName, "pv-uid", map[string]any{
		"claimRef": map[string]any{"namespace": namespace, "name": pvcName, "uid": "pvc-uid"},
		"csi":      map[string]any{"driver": "storage.example", "volumeHandle": "handle-a"},
	})
	va := kubeObject("VolumeAttachment", "", vaName, "va-uid", map[string]any{
		"nodeName": "node-a", "attacher": "storage.example",
		"source": map[string]any{"persistentVolumeName": pvName},
	})
	va.SetAPIVersion("storage.k8s.io/v1")
	for _, item := range []*unstructured.Unstructured{pv, va} {
		api.publish(watch.Added, item)
	}

	// Tracker: namespaced streams only (PVC + Pod), metadata mode where
	// possible. No cluster-scoped kinds are registered.
	cfg, err := kube.Config(api.config)
	if err != nil {
		t.Fatal(err)
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	metaClient, err := metadata.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	factory := discovery.Factory{}
	tracker := k8s.NewTracker(client, metaClient, api.mapper, factory.Projector(), kube.ExecutionLabel)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	trackedKinds := []schema.GroupVersionKind{
		{Version: "v1", Kind: "PersistentVolumeClaim"},
		{Version: "v1", Kind: "Pod"},
	}
	if err := tracker.TrackRule(ctx, k8s.K8sRule{Namespace: namespace, GVKs: trackedKinds}); err != nil {
		t.Fatal(err)
	}
	discovered := k8s.WorkloadDiscovery{Kinds: trackedKinds}
	execution, err := k8s.BeginExecution(ctx, tracker, id, []string{namespace}, factory, "", discovered)
	if err != nil {
		t.Fatal(err)
	}
	defer execution.Close()

	// Verify: no cluster-scoped streams leaked into the tracker.
	for _, gvk := range tracker.StreamKinds() {
		for _, banned := range []string{"PersistentVolume", "VolumeAttachment", "StorageClass", "StorageProfile", "VolumeSnapshotContent"} {
			if gvk.Kind == banned {
				t.Fatalf("cluster-scoped stream %s leaked (should be lazy-GET only)", gvk.Kind)
			}
		}
	}
	t.Logf("streams: %d kinds (namespaced only)", len(tracker.StreamKinds()))

	// Shrinking-lifetime race: the SAME PVC is recreated and deleted at each
	// lifetime (same name, same UID — the claimRef always matches). Each
	// cycle: publish → wait for observation → delete → verify evidence
	// retains volumeName for the lazy-GET chain.
	lifetimes := []time.Duration{
		5 * time.Millisecond, 2500 * time.Microsecond, 1250 * time.Microsecond,
		625 * time.Microsecond, 312 * time.Microsecond, 156 * time.Microsecond,
	}
	pvcGVK := schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}
	for i, lifetime := range lifetimes {
		pvc := kubeObject("PersistentVolumeClaim", namespace, pvcName, "pvc-uid",
			map[string]any{"volumeName": pvName})
		pvc.SetLabels(map[string]string{kube.ExecutionLabel: id})
		api.publish(watch.Added, pvc)
		time.Sleep(lifetime)
		api.publish(watch.Deleted, pvc)

		// Wait for the DELETED event on the namespaced stream.
		if !waitForPVCObserved(execution, pvcGVK, namespace, pvcName, "pvc-uid", 5*time.Second) {
			t.Fatalf("lifetime %s: PVC %s deletion not observed", lifetime, pvcName)
		}

		// Verify: the ledger retains the PVC's evidence (volumeName) even
		// after deletion — this is what the lazy-GET chain depends on.
		key := k8s.K8sKey{GVK: pvcGVK, Namespace: namespace, Name: pvcName, UID: "pvc-uid"}
		evidence, found := execution.Evidence(key)
		if !found {
			t.Fatalf("lifetime %s: PVC %s not in ledger after deletion", lifetime, pvcName)
		}
		if evidence.Relationship == nil {
			t.Fatalf("lifetime %s: PVC %s lost its relationship payload after deletion", lifetime, pvcName)
		}
		volumeName, _, _ := unstructured.NestedString(evidence.Relationship.Object, "spec", "volumeName")
		if volumeName != pvName {
			t.Fatalf("lifetime %s: evidence lost volumeName (got %q, want %q)", lifetime, volumeName, pvName)
		}
		t.Logf("lifetime %7s: PVC deleted, evidence retains volumeName=%s", lifetime, volumeName)
		_ = i
	}

	// Final chain resolution: the brain resolves PVC → PV → VA entirely
	// through retained evidence + lazy GET, with no PV/VA stream.
	brain := discovery.NewBrain(execution, tracker)
	pass := brain.Pass()
	lastPVC := k8s.K8sKey{GVK: pvcGVK, Namespace: namespace, Name: pvcName, UID: "pvc-uid"}
	targets, err := pass.Related(ctx, lastPVC)
	if err != nil {
		t.Fatalf("chain resolution failed for short-lived PVC: %v", err)
	}
	if len(targets) == 0 {
		t.Fatal("chain resolution returned no targets — lazy GET broken?")
	}
	for _, target := range targets {
		t.Logf("chain target: %s/%s (%s)", target.GVK.Kind, target.Name, target.UID)
	}
}

func waitForPVCObserved(execution *k8s.ExecutionInventory, gvk schema.GroupVersionKind,
	namespace, name, uid string, timeout time.Duration) bool {
	key := k8s.K8sKey{GVK: gvk, Namespace: namespace, Name: name, UID: types.UID(uid)}
	deadline := time.After(timeout)
	for {
		select {
		case <-deadline:
			return false
		default:
			evidence, found := execution.Evidence(key)
			if found && evidence.Deleted {
				return true
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}
