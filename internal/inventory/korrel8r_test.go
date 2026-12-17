package inventory_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/korrel8r"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
)

func serviceDiscovery(t *testing.T) (*inventory.TrackerTestAPI, *korrel8r.Discovery) {
	t.Helper()
	kinds := []schema.GroupVersionKind{schema.FromAPIVersionAndKind("storage.k8s.io/v1", "CSIDriver")}
	for _, c := range inventory.WorkloadCollections() {
		kinds = append(kinds, c.Kind)
	}
	api := inventory.NewTrackerTestAPI(t, kinds...)
	d := fixtureServer(t, api)
	return api, d
}

func recordSource(t *testing.T, l *inventory.Ledger, event inventory.ResourceEventType, data string) {
	t.Helper()
	var o unstructured.Unstructured
	if err := o.UnmarshalJSON([]byte(data)); err != nil {
		t.Fatal(err)
	}
	item, err := inventory.FromObject(o.GroupVersionKind(), &o)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Observe(event, item, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func publishObject(t *testing.T, api *inventory.TrackerTestAPI, data string) *unstructured.Unstructured {
	t.Helper()
	var o unstructured.Unstructured
	if err := o.UnmarshalJSON([]byte(data)); err != nil {
		t.Fatal(err)
	}
	api.Publish(t, watch.Added, &o)
	return &o
}

func TestScopedResolverPairedWorkload(t *testing.T) {
	api, d := serviceDiscovery(t)
	inventory.RunScopedResolverPairedWorkload(t, api, d)
}

func TestPVCDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name, uid, ref, refUID string
		wantErr                bool
	}{
		{"bound", "claim", "data", "claim", false},
		{"no UID", "claim", "data", "", false},
		{"wrong name without UID", "claim", "other", "", true},
		{"wrong claim UID", "claim", "data", "replacement", true},
		{"wrong source UID", "replacement", "data", "claim", true},
		{"missing volume", "claim", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, d := serviceDiscovery(t)
			ledger := inventory.New("test")
			recordSource(t, ledger, inventory.ResourceAdded, `{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"name":"data","namespace":"work","uid":"claim"},"spec":{"volumeName":"pv-a"}}`)
			publishObject(t, api, `{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"name":"data","namespace":"work","uid":"claim"},"spec":{"volumeName":"pv-a"}}`)
			if tc.ref != "" {
				publishObject(t, api, fmt.Sprintf(`{"apiVersion":"v1","kind":"PersistentVolume","metadata":{"name":"pv-a","uid":"pv"},"spec":{"claimRef":{"name":%q,"namespace":"work","uid":%q}}}`, tc.ref, tc.refUID))
			}
			start := core.Resource{Source: "kubernetes", APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: "work", Name: "data", UID: tc.uid}
			result, err := d.FindRelated(t.Context(), start, ledger)
			if (err != nil) != tc.wantErr {
				t.Fatalf("result=%+v error=%v", result, err)
			}
			if !tc.wantErr && (len(result.Resources) != 1 || result.Resources[0].UID != "pv" || len(result.Relationships) != 1 || result.Relationships[0].To.UID != "claim" || !result.Relationships[0].Attribution) {
				t.Fatalf("unexpected result %+v", result)
			}
			api.CheckScopedRequests(t)
		})
	}
}

func TestSnapshotContentDiscovery(t *testing.T) {
	api, d := serviceDiscovery(t)
	ledger := inventory.New("test")
	recordSource(t, ledger, inventory.ResourceAdded, `{"apiVersion":"snapshot.storage.k8s.io/v1","kind":"VolumeSnapshot","metadata":{"name":"snap","namespace":"work","uid":"snap-uid"},"status":{"boundVolumeSnapshotContentName":"content-a"}}`)
	publishObject(t, api, `{"apiVersion":"snapshot.storage.k8s.io/v1","kind":"VolumeSnapshot","metadata":{"name":"snap","namespace":"work","uid":"snap-uid"},"status":{"boundVolumeSnapshotContentName":"content-a"}}`)
	publishObject(t, api, `{"apiVersion":"snapshot.storage.k8s.io/v1","kind":"VolumeSnapshotContent","metadata":{"name":"content-a","uid":"content-uid"},"spec":{"volumeSnapshotRef":{"name":"snap","namespace":"work","uid":"snap-uid"}}}`)
	result, err := d.FindRelated(t.Context(), core.Resource{Source: "kubernetes", APIVersion: "snapshot.storage.k8s.io/v1", Kind: "VolumeSnapshot", Namespace: "work", Name: "snap", UID: "snap-uid"}, ledger)
	if err != nil || len(result.Resources) != 1 || result.Resources[0].UID != "content-uid" || len(result.Relationships) != 1 || !result.Relationships[0].Attribution {
		t.Fatalf("result=%+v error=%v", result, err)
	}
}

func TestStorageProfileDiscovery(t *testing.T) {
	for _, owner := range []string{"class", "foreign"} {
		t.Run(owner, func(t *testing.T) {
			api, d := serviceDiscovery(t)
			ledger := inventory.New("test")
			recordSource(t, ledger, inventory.ResourceAdded, `{"apiVersion":"storage.k8s.io/v1","kind":"StorageClass","metadata":{"name":"fast","uid":"class"}}`)
			publishObject(t, api, `{"apiVersion":"storage.k8s.io/v1","kind":"StorageClass","metadata":{"name":"fast","uid":"class"}}`)
			recordSource(t, ledger, inventory.ResourceAdded, fmt.Sprintf(`{"apiVersion":"cdi.kubevirt.io/v1beta1","kind":"StorageProfile","metadata":{"name":"fast","uid":"profile","ownerReferences":[{"apiVersion":"storage.k8s.io/v1","kind":"StorageClass","name":"fast","uid":%q}]}}`, owner))
			publishObject(t, api, fmt.Sprintf(`{"apiVersion":"cdi.kubevirt.io/v1beta1","kind":"StorageProfile","metadata":{"name":"fast","uid":"profile","ownerReferences":[{"apiVersion":"storage.k8s.io/v1","kind":"StorageClass","name":"fast","uid":%q}]}}`, owner))
			result, err := d.FindRelated(t.Context(), core.Resource{Source: "kubernetes", APIVersion: "storage.k8s.io/v1", Kind: "StorageClass", Name: "fast", UID: "class"}, ledger)
			if (err != nil) != (owner == "foreign") || (err == nil && (len(result.Relationships) != 1 || !result.Relationships[0].Attribution)) {
				t.Fatalf("result=%+v error=%v", result, err)
			}
		})
	}
}

func TestPodTwoClaimsAndAttachment(t *testing.T) {
	for _, tc := range []struct {
		name               string
		secondAttachment   bool
		optionalAttachment bool
		wantFollowup       bool
	}{
		{name: "required attachment checked later", wantFollowup: true},
		{name: "both attachments present", secondAttachment: true},
		{name: "second attachment optional", optionalAttachment: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testPodTwoClaims(t, tc.secondAttachment, tc.optionalAttachment, tc.wantFollowup)
		})
	}
}

func testPodTwoClaims(t *testing.T, secondAttachment, optionalAttachment, wantFollowup bool) {
	t.Helper()
	api, d := serviceDiscovery(t)
	ledger := inventory.New("test")
	recordSource(t, ledger, inventory.ResourceAdded, `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"app","namespace":"work","uid":"pod"},"spec":{"nodeName":"worker","volumes":[{"persistentVolumeClaim":{"claimName":"data-a"}},{"persistentVolumeClaim":{"claimName":"data-b"}}]}}`)
	publishObject(t, api, `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"app","namespace":"work","uid":"pod"},"spec":{"nodeName":"worker","volumes":[{"persistentVolumeClaim":{"claimName":"data-a"}},{"persistentVolumeClaim":{"claimName":"data-b"}}]}}`)
	attachmentNames := map[string]string{
		"a": "csi-d51b9258be5534eb3a32d512026b53a41d1ff4779af41e8081ccc91d6a6141c8",
		"b": "csi-40f67f80ed8905f8f9740c047e94d798bdb7ce94110eaae35e944f663e90b716",
	}
	for _, id := range []string{"a", "b"} {
		recordSource(t, ledger, inventory.ResourceAdded, fmt.Sprintf(`{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"name":"data-%[1]s","namespace":"work","uid":"claim-%[1]s"},"spec":{"volumeName":"disk-%[1]s"}}`, id))
		publishObject(t, api, fmt.Sprintf(`{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"name":"data-%[1]s","namespace":"work","uid":"claim-%[1]s"},"spec":{"volumeName":"disk-%[1]s"}}`, id))
		publishObject(t, api, fmt.Sprintf(`{"apiVersion":"v1","kind":"PersistentVolume","metadata":{"name":"disk-%[1]s","uid":"pv-%[1]s"},"spec":{"claimRef":{"name":"data-%[1]s","namespace":"work","uid":"claim-%[1]s"},"csi":{"driver":"driver","volumeHandle":"handle-%[1]s"}}}`, id))
		if id == "a" || secondAttachment {
			name := attachmentNames[id]
			publishObject(t, api, fmt.Sprintf(`{"apiVersion":"storage.k8s.io/v1","kind":"VolumeAttachment","metadata":{"name":%q,"uid":"va-%s"},"spec":{"nodeName":"worker","attacher":"driver","source":{"persistentVolumeName":"disk-%s"}}}`, name, id, id))
		}
	}
	if optionalAttachment {
		publishObject(t, api, `{"apiVersion":"storage.k8s.io/v1","kind":"CSIDriver","metadata":{"name":"driver","uid":"driver"},"spec":{"attachRequired":false}}`)
	}
	result, err := d.FindRelated(t.Context(), core.Resource{Source: "kubernetes", APIVersion: "v1", Kind: "Pod", Namespace: "work", Name: "app", UID: "pod"}, ledger)
	if err != nil {
		t.Fatal(err)
	}
	if !wantFollowup && len(result.Followups) != 0 {
		t.Fatalf("follow-ups = %+v", result.Followups)
	}
	if wantFollowup && (len(result.Followups) != 1 || result.Followups[0].Parent().UID != "pv-b" || result.Followups[0].Target().Name != attachmentNames["b"]) {
		t.Fatalf("expected follow-up for pv-b with name %s, got %+v", attachmentNames["b"], result.Followups)
	}
	wantResources, wantLinks := 3, 5
	if secondAttachment {
		wantResources++
		wantLinks++
	}
	if len(result.Resources) != wantResources || len(result.Relationships) != wantLinks {
		t.Fatalf("result=%+v", result)
	}
}

func TestDiscoveryUsesObservedBindingAfterSourceDisappears(t *testing.T) {
	for _, binding := range []struct {
		sourceKind, sourceVersion, targetKind, targetVersion, refField string
	}{
		{"PersistentVolumeClaim", "v1", "PersistentVolume", "v1", "claimRef"},
		{"VolumeSnapshot", "snapshot.storage.k8s.io/v1", "VolumeSnapshotContent", "snapshot.storage.k8s.io/v1", "volumeSnapshotRef"},
	} {
		t.Run(binding.sourceKind, func(t *testing.T) {
			for _, tc := range []struct {
				name, targetRefUID string
				wantResource       bool
				wantErr            bool
			}{
				{name: "surviving target", targetRefUID: "original", wantResource: true},
				{name: "both gone"},
				{name: "target belongs to replacement", targetRefUID: "replacement", wantErr: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					start := core.Resource{Source: "kubernetes", Kind: binding.sourceKind, APIVersion: binding.sourceVersion, Name: "source", Namespace: "work", UID: "original"}
					candidate := core.Resource{Source: "kubernetes", Kind: binding.targetKind, APIVersion: binding.targetVersion, Name: "dependent"}
					api, d := serviceDiscovery(t)
					ledger := inventory.New("test")
					if tc.targetRefUID != "" {
						publishObject(t, api, fmt.Sprintf(`{"apiVersion":%q,"kind":%q,"metadata":{"name":"dependent","uid":"dep"},"spec":{%q:{"name":"source","namespace":"work","uid":%q}}}`, candidate.APIVersion, candidate.Kind, binding.refField, tc.targetRefUID))
					}
					fields := `"spec":{"volumeName":"dependent"}`
					if binding.sourceKind == "VolumeSnapshot" {
						fields = `"status":{"boundVolumeSnapshotContentName":"dependent"}`
					}
					recordSource(t, ledger, inventory.ResourceDeleted, fmt.Sprintf(`{"apiVersion":%q,"kind":%q,"metadata":{"name":"source","namespace":"work","uid":"original"},%s}`, binding.sourceVersion, binding.sourceKind, fields))
					result, err := d.FindRelated(t.Context(), start, ledger)
					if (err != nil) != tc.wantErr || (len(result.Resources) == 1) != tc.wantResource {
						t.Fatalf("result=%+v error=%v", result, err)
					}
					if tc.wantResource && (len(result.Relationships) != 1 || result.Relationships[0].To.UID != start.UID || result.Resources[0].UID != "dep") {
						t.Fatalf("unexpected relation: %+v", result)
					}
				})
			}
		})
	}
}

const workerAttachmentName = "csi-97bb5f513aeba2b361dea20533c9159e3ce587c21882ac9eb897f8d8a7bfdf01"

func TestDiscoveryUsesObservedPlacementAfterPodAndClaimDisappeared(t *testing.T) {
	pod := core.Resource{Source: "kubernetes", Kind: "Pod", APIVersion: "v1", Name: "app", Namespace: "work", UID: "pod"}
	api, d := serviceDiscovery(t)
	ledger := inventory.New("test")
	publishObject(t, api, `{"apiVersion":"v1","kind":"PersistentVolume","metadata":{"name":"disk","uid":"pv"},"spec":{"claimRef":{"name":"data","namespace":"work","uid":"claim"},"csi":{"driver":"driver","volumeHandle":"handle"}}}`)
	recordSource(t, ledger, inventory.ResourceDeleted, `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"app","namespace":"work","uid":"pod"},"spec":{"nodeName":"worker","volumes":[{"persistentVolumeClaim":{"claimName":"data"}}]}}`)
	recordSource(t, ledger, inventory.ResourceDeleted, `{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"name":"data","namespace":"work","uid":"claim"},"spec":{"volumeName":"disk"}}`)
	result, err := d.FindRelated(t.Context(), pod, ledger)
	if err != nil || len(result.Resources) != 1 || len(result.Followups) != 1 {
		t.Fatalf("result = %+v, error = %v", result, err)
	}
	if result.Followups[0].Parent().UID != "pv" || result.Followups[0].Target().Kind != "VolumeAttachment" || result.Followups[0].Target().Name != workerAttachmentName {
		t.Fatalf("unexpected follow-up: %+v", result.Followups[0])
	}
}

func TestDiscoveryPVDeletedBeforeTrackerRead(t *testing.T) {
	api, d := serviceDiscovery(t)
	ledger := inventory.New("test")
	recordSource(t, ledger, inventory.ResourceAdded, `{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"name":"data","namespace":"work","uid":"claim","labels":{"storage-cert.openshift.io/execution-id":"test"}},"spec":{"volumeName":"disk"}}`)
	pv := `{"apiVersion":"v1","kind":"PersistentVolume","metadata":{"name":"disk","uid":"pv"},"spec":{"claimRef":{"name":"data","namespace":"work","uid":"claim"},"csi":{"driver":"driver","volumeHandle":"handle"}}}`
	disk := publishObject(t, api, pv)
	claim, _ := ledger.GetByID("kubernetes", "claim")
	result, err := d.FindRelated(t.Context(), claim.Resource(), ledger)
	if err != nil || len(result.Resources) != 1 {
		t.Fatalf("PV discovery = %+v, error %v", result, err)
	}
	inventory.RecordDiscoveryForTest(t, ledger, result)
	api.Publish(t, watch.Deleted, disk)
	for _, uid := range []string{"pv", "claim"} {
		if err := ledger.ObserveMissingResource("kubernetes", uid, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	recordSource(t, ledger, inventory.ResourceDeleted, `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"app","namespace":"work","uid":"pod"},"spec":{"nodeName":"worker","volumes":[{"persistentVolumeClaim":{"claimName":"data"}}]}}`)
	pod, _ := ledger.GetByID("kubernetes", "pod")
	result, err = d.FindRelated(t.Context(), pod.Resource(), ledger)
	if err != nil || len(result.Followups) != 1 || result.Followups[0].Target().Name != workerAttachmentName {
		t.Fatalf("expected a late attachment lookup after PV deletion, got %+v, error %v", result, err)
	}
}

func TestDiscoveryUsesObservedPVWhenOnlyAttachmentSurvives(t *testing.T) {
	api, d := serviceDiscovery(t)
	ledger := inventory.New("test")
	recordSource(t, ledger, inventory.ResourceDeleted, `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"app","namespace":"work","uid":"pod"},"spec":{"nodeName":"worker","volumes":[{"persistentVolumeClaim":{"claimName":"data"}}]}}`)
	recordSource(t, ledger, inventory.ResourceDeleted, `{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"name":"data","namespace":"work","uid":"claim"},"spec":{"volumeName":"disk"}}`)
	recordSource(t, ledger, inventory.ResourceDeleted, `{"apiVersion":"v1","kind":"PersistentVolume","metadata":{"name":"disk","uid":"pv"},"spec":{"claimRef":{"name":"data","namespace":"work","uid":"claim"},"csi":{"driver":"driver","volumeHandle":"handle"}}}`)
	name := workerAttachmentName
	publishObject(t, api, fmt.Sprintf(`{"apiVersion":"storage.k8s.io/v1","kind":"VolumeAttachment","metadata":{"name":%q,"uid":"va"},"spec":{"nodeName":"worker","attacher":"driver","source":{"persistentVolumeName":"disk"}}}`, name))
	pod, _ := ledger.GetByID("kubernetes", "pod")
	result, err := d.FindRelated(t.Context(), pod.Resource(), ledger)
	if err != nil || len(result.Resources) != 1 || result.Resources[0].UID != "va" || len(result.Followups) != 0 {
		t.Fatalf("expected only the surviving attachment, got %+v, error %v", result, err)
	}
	for _, link := range result.Relationships {
		if link.Attribution && link.From.UID == "va" && link.To.UID == "pv" {
			return
		}
	}
	t.Fatal("missing attachment to recorded PV link")
}

func TestDiscoveryUsesObservedClaimAndReportsDeniedPV(t *testing.T) {
	api, d := serviceDiscovery(t)
	ledger := inventory.New("test")
	recordSource(t, ledger, inventory.ResourceDeleted, `{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"name":"data","namespace":"work","uid":"claim"},"spec":{"volumeName":"disk"}}`)
	api.FailNamedGet(schema.FromAPIVersionAndKind("v1", "PersistentVolume"), "disk")
	claim, _ := ledger.GetByID("kubernetes", "claim")
	result, err := d.FindRelated(t.Context(), claim.Resource(), ledger)

	if err == nil || len(result.Resources) != 0 {
		t.Error("denied PV treated as gone")
	}
}

func TestDiscoveryUsesObservedClassAfterBothObjectsDisappear(t *testing.T) {
	_, d := serviceDiscovery(t)
	ledger := inventory.New("test")
	recordSource(t, ledger, inventory.ResourceDeleted, `{"apiVersion":"storage.k8s.io/v1","kind":"StorageClass","metadata":{"name":"fast","uid":"class"}}`)
	start, _ := ledger.GetByID("kubernetes", "class")
	result, err := d.FindRelated(t.Context(), start.Resource(), ledger)
	if err != nil || len(result.Resources) != 0 {
		t.Fatalf("unexpected profile or gap: %+v, %v", result, err)
	}
}

func TestDiscoveryUsesObservedClaimRejectsReplacementWithoutReverseUID(t *testing.T) {
	api, d := serviceDiscovery(t)
	ledger := inventory.New("test")
	recordSource(t, ledger, inventory.ResourceAdded, `{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"name":"data","namespace":"work","uid":"first"},"spec":{"volumeName":"disk"}}`)
	publishObject(t, api, `{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"name":"data","namespace":"work","uid":"second"},"spec":{"volumeName":"disk"}}`)
	publishObject(t, api, `{"apiVersion":"v1","kind":"PersistentVolume","metadata":{"name":"disk","uid":"pv"},"spec":{"claimRef":{"name":"data","namespace":"work"}}}`)
	start, _ := ledger.GetByID("kubernetes", "first")
	result, err := d.FindRelated(t.Context(), start.Resource(), ledger)
	if err == nil || len(result.Resources) != 0 {
		t.Fatalf("accepted an unverified binding: %+v, %v", result, err)
	}
}
