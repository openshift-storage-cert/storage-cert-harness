package k8s_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/watch"
)

func TestSharedInventoryScale(t *testing.T) {
	for _, size := range []int{2, 100} {
		t.Run(fmt.Sprintf("namespaces=%d", size), func(t *testing.T) {
			t.Parallel()
			gate := make(chan struct{})
			close(gate)
			api := newKubeFixture(t, gate)
			cluster := openFixtureCluster(t, api)
			names := make([]string, size)
			for i := range names {
				names[i] = fmt.Sprintf("work-%d", i)
			}
			initial := api.reqWatch.Load()
			execution := beginFixtureAttempt(t, cluster, "scale", names...)
			var objects []*unstructured.Unstructured
			var uids []string
			for _, namespace := range names {
				claim := kubeObject("PersistentVolumeClaim", namespace, "data", namespace+"-claim", map[string]any{"volumeName": namespace + "-pv"})
				pv := kubeObject("PersistentVolume", "", namespace+"-pv", namespace+"-pv", map[string]any{
					"claimRef":    map[string]any{"namespace": namespace, "name": "data", "uid": namespace + "-claim"},
					"csi":         map[string]any{"driver": "storage.example", "volumeHandle": namespace},
					"accessModes": []any{"ReadWriteMany"},
				})
				attachment := scaleAttachment(namespace+"-a", pv.GetName(), "node-a")
				objects = append(objects, pv, attachment, claim)
				for _, item := range []*unstructured.Unstructured{pv, attachment, claim} {
					uids = append(uids, string(item.GetUID()))
				}
			}
			for _, item := range objects {
				if item.GetKind() != "PersistentVolumeClaim" {
					api.publish(watch.Added, item)
				}
			}
			for _, item := range objects {
				if item.GetKind() == "PersistentVolumeClaim" {
					api.publish(watch.Added, item)
				}
			}
			waitForUIDs(t, execution, uids...)
			late := scaleAttachment("late-node-b", names[0]+"-pv", "node-b")
			unrelated := scaleAttachment("unrelated", "another-attempt-pv", "node-b")
			api.publish(watch.Added, unrelated)
			api.publish(watch.Added, late)
			observed := waitForUIDs(t, execution, string(late.GetUID()))
			for _, record := range observed.History {
				if record.Item.Key.UID == unrelated.GetUID() {
					t.Fatal("watch attributed an attachment for an unrelated PV")
				}
			}
			for _, item := range objects {
				api.publish(watch.Deleted, item)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			result, err := execution.WaitClean(ctx)
			cancel()
			if err == nil || len(result.NotDeleted) != 1 || result.NotDeleted[0].UID != string(late.GetUID()) {
				t.Fatalf("cleanup pass missed surviving second RWX attachment: %+v, %v", result, err)
			}
			api.publish(watch.Deleted, late)
			ctx, cancel = context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			result, err = execution.WaitClean(ctx)
			if err != nil || len(result.Gaps) != 0 || len(result.NotDeleted) != 0 {
				t.Fatalf("cleanup did not settle: %+v, %v", result, err)
			}
			if requests := api.attachmentLists.Load(); requests != 1 {
				t.Fatalf("expected only the attachment watch startup LIST, got %d for %d chains", requests, size)
			}
			if got := api.reqWatch.Load(); got != initial || int64(api.watchPeak.Load()) != initial {
				t.Fatalf("watch count changed with %d namespaces: %d -> %d (peak %d)", size, initial, got, api.watchPeak.Load())
			}
			t.Logf("%d chains used %d shared watches and %d attachment LISTs", size, initial, api.attachmentLists.Load())
		})
	}
}

func scaleAttachment(name, pv, node string) *unstructured.Unstructured {
	item := kubeObject("VolumeAttachment", "", name, name, map[string]any{
		"source": map[string]any{"persistentVolumeName": pv}, "nodeName": node, "attacher": "storage.example",
	})
	item.SetAPIVersion("storage.k8s.io/v1")
	return item
}
