package k8s

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"slices"
	"strings"
	"testing"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/utils/ptr"
)

// Record discovery without starting the tracker's first GET.
func RecordDiscoveryForTest(t *testing.T, ledger *Ledger, result DiscoveryResult) {
	t.Helper()
	resolver := newResourceResolver(ledger)
	if _, err := resolver.applyDiscovery(result); err != nil {
		t.Fatal(err)
	}
}

// Exercise the namespaced watches and named GETs used by the harness.
func RunScopedResolverPairedWorkload(t *testing.T, api *TrackerTestAPI, discovery Discovery) {
	t.Helper()
	tracker, err := NewTracker(api.Kubeconfig())
	if err != nil {
		t.Fatal(err)
	}
	tracker.collections = api.collections
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	execution, err := BeginExecution(ctx, tracker, "attempt-1", []string{"namespace-a", "namespace-b"}, discovery)
	if err != nil {
		t.Fatal(err)
	}
	defer execution.Close()
	requireEmptyTrackerInventory(t, execution)
	workload := newPairedWorkload()
	for _, foreign := range workload.foreign {
		api.Publish(t, watch.Added, foreign)
	}
	for _, obj := range workload.created {
		switch value := obj.(type) {
		case *corev1.PersistentVolume:
			side := strings.TrimPrefix(string(value.UID), "PersistentVolume-")
			value.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: "driver", VolumeHandle: side}
		case *storagev1.VolumeAttachment:
			side := strings.TrimPrefix(string(value.UID), "VolumeAttachment-")
			value.Name = fmt.Sprintf("csi-%x", sha256.Sum256([]byte(side+"driverworker")))
			value.Spec.NodeName, value.Spec.Attacher = "worker", "driver"
		}
		switch obj.GetObjectKind().GroupVersionKind() {
		case volumeKind, attachmentKind, contentKind, profileKind:
			api.Publish(t, watch.Added, obj)
		}
	}
	for i, obj := range workload.created {
		side := strings.TrimPrefix(string(obj.GetUID()), obj.GetObjectKind().GroupVersionKind().Kind+"-")
		switch obj.GetObjectKind().GroupVersionKind() {
		case podKind:
			pod := &corev1.Pod{}
			pod.SetGroupVersionKind(podKind)
			pod.Name, pod.Namespace, pod.UID = obj.GetName(), obj.GetNamespace(), obj.GetUID()
			pod.Spec.NodeName = "worker"
			pod.Spec.Volumes = []corev1.Volume{{Name: "disk", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "persistentvolumeclaim-" + side}}}}
			obj = pod
		case volumeKind, attachmentKind, contentKind, profileKind:
			continue
		case snapshotKind:
			obj.(*snapshotv1.VolumeSnapshot).Status = &snapshotv1.VolumeSnapshotStatus{BoundVolumeSnapshotContentName: ptr.To("volumesnapshotcontent-" + side)}
		case classKind:
			registerNamedFixture(t, execution, obj)
		}
		workload.created[i] = obj
		api.Publish(t, watch.Added, obj)
	}
	eventually(t, ctx, func() bool {
		inv := execution.Inventory()
		return slices.Equal(uids(inv.Survivors), workload.history) && len(inv.Gaps) == 0
	})
	t.Logf("observed all %d expected UIDs", len(workload.history))
	for _, obj := range workload.created {
		if strings.HasSuffix(string(obj.GetUID()), "-a") {
			api.Publish(t, watch.Deleted, obj)
		}
	}
	eventually(t, ctx, func() bool {
		inventory := execution.Inventory()
		return slices.Equal(uids(inventory.History), workload.history) && slices.Equal(uids(inventory.Survivors), workload.survivors) && len(inventory.Gaps) == 0
	})
	t.Logf("retained %d UIDs in history, %d survivors, no gaps", len(workload.history), len(workload.survivors))
	api.CheckScopedRequests(t, fixtureObject(volumeKind, "foreign").GetUID())
}

func TestTranslatorInterpretsObservedPodFields(t *testing.T) {
	pod := &corev1.Pod{}
	pod.SetGroupVersionKind(podKind)
	pod.Namespace, pod.Name, pod.UID = "workload", "app", "pod"
	pod.Spec.NodeName = "worker"
	pod.Spec.Volumes = []corev1.Volume{
		{VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}}},
	}
	obj, err := observeObject(podKind, pod)
	if err != nil {
		t.Fatal(err)
	}
	if len(obj.Relationships) != 0 {
		t.Fatalf("tracker interpreted the pod: %+v", obj)
	}
	pod.Spec.Volumes[0].PersistentVolumeClaim.ClaimName = "changed"
	ledger := New("attempt")
	sink := fixtureTracker(newCoordinator(t.Context(), ledger))
	defer sink.Close()
	if err := sink.Observe(watch.Added, obj, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	record, ok := ledger.GetByID(obj.Source, obj.UID)
	if !ok || len(record.Relationships) != 1 || record.Relationships[0].Target.Name != "data" {
		t.Fatalf("recorded resolver interpretation: %+v", record)
	}
}

func TestResolverRecordsMissingVolume(t *testing.T) {
	ledger := New("attempt-1")
	sink := fixtureTracker(newCoordinator(t.Context(), ledger))
	defer sink.Close()
	pv := fixtureObject(volumeKind, "a")
	volume, err := observeObject(volumeKind, pv)
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.Observe(watch.Added, volume, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	ref := corev1.ObjectReference{UID: pv.GetUID()}
	if err := sink.Missing(ref, time.Now()); err != nil {
		t.Fatal(err)
	}
	record, ok := ledger.GetByID(volume.Source, volume.UID)
	if !ok || !record.DeleteObserved {
		t.Fatalf("missing result not recorded: %+v, found %t", record, ok)
	}
}

func TestPlacementIsScopedToExecution(t *testing.T) {
	a, b := New("a"), New("b")
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "work", UID: "pod"}, Spec: corev1.PodSpec{NodeName: "worker"}}
	pod.SetGroupVersionKind(podKind)
	item, err := observeObject(podKind, pod)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Observe(core.EventUpsert, item.Evidence(), time.Now()); err != nil {
		t.Fatal(err)
	}
	pod.Spec.NodeName = "changed"
	if err := a.ObserveMissingResource(item.Source, item.UID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.GetByID(item.Source, item.UID); ok {
		t.Fatal("execution B inherited placement")
	}
	record, ok := a.GetByID(item.Source, item.UID)
	if !ok || !record.DeleteObserved {
		t.Fatal("missing deleted Pod")
	}
	source := record.SourceData().(*corev1.Pod)
	if source.Spec.NodeName != "worker" {
		t.Fatal("lost placement")
	}
	source.Spec.NodeName = "mutated"
	again, _ := a.GetByID(item.Source, item.UID)
	if again.SourceData().(*corev1.Pod).Spec.NodeName != "worker" {
		t.Fatal("reader mutated ledger")
	}
}

func TestLedgerRetainsOnlyDiscoveryFields(t *testing.T) {
	ledger := New("a")
	pv := fixtureObject(volumeKind, "a").(*corev1.PersistentVolume)
	pv.Spec.CSI = &corev1.CSIPersistentVolumeSource{
		VolumeHandle: "disk", Driver: "example", VolumeAttributes: map[string]string{"unrelated": "omit"},
		NodeStageSecretRef: &corev1.SecretReference{Name: "omit"},
	}
	obj, err := FromObject(volumeKind, pv)
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.Observe(core.EventUpsert, obj.Evidence(), time.Now()); err != nil {
		t.Fatal(err)
	}
	obj.data.(*corev1.PersistentVolume).Spec.CSI.Driver = "changed"
	if err := ledger.Observe(core.EventUpsert, obj.Observation, time.Now()); err != nil {
		t.Fatal(err)
	}
	record, _ := ledger.GetByID(obj.Source, obj.UID)
	stored := record.SourceData().(*corev1.PersistentVolume).Spec.CSI
	if stored.Driver != "example" || stored.VolumeHandle != "disk" || stored.VolumeAttributes != nil || stored.NodeStageSecretRef != nil {
		t.Fatal("CSI discovery fields were lost or unrelated data was retained")
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "key", Namespace: "test", UID: "secret"}, Data: map[string][]byte{"example": []byte("omit")}}
	translated, err := FromObject(corev1.SchemeGroupVersion.WithKind("Secret"), secret)
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.Observe(core.EventUpsert, translated.Evidence(), time.Now()); err != nil {
		t.Fatal(err)
	}
	saved, _ := ledger.GetByID(translated.Source, translated.UID)
	if saved.SourceData() != nil {
		t.Fatal("stored secret payload")
	}
}
