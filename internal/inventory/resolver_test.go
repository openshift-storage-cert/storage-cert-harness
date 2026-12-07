package inventory

import (
	"context"
	"crypto/sha256"
	"fmt"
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

// Exercise the namespaced watches and named GETs used by the harness.
func TestScopedResolverPairedWorkload(t *testing.T) {
	api := NewTrackerTestAPI(t, fixtureKinds...)
	tracker, err := NewTracker(api.Kubeconfig())
	if err != nil {
		t.Fatal(err)
	}
	tracker.collections = api.collections
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	execution, err := tracker.Begin(ctx, "attempt-1", []string{"namespace-a", "namespace-b"})
	if err != nil {
		t.Fatal(err)
	}
	defer execution.Close()
	requireEmptyTrackerInventory(t, execution.observer)
	workload := newPairedWorkload()
	for _, foreign := range workload.foreign {
		api.Publish(t, watch.Added, foreign)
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
		case volumeKind:
			obj.(*corev1.PersistentVolume).Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: "driver", VolumeHandle: side}
		case attachmentKind:
			va := obj.(*storagev1.VolumeAttachment)
			va.Name = fmt.Sprintf("csi-%x", sha256.Sum256([]byte(side+"driverworker")))
			va.Spec.NodeName, va.Spec.Attacher = "worker", "driver"
		case snapshotKind:
			obj.(*snapshotv1.VolumeSnapshot).Status = &snapshotv1.VolumeSnapshotStatus{BoundVolumeSnapshotContentName: ptr.To("volumesnapshotcontent-" + side)}
		case classKind:
			execution.TrackStorageClass(obj.GetName())
		}
		workload.created[i] = obj
		api.Publish(t, watch.Added, obj)
	}
	eventually(t, ctx, func() bool { return slices.Equal(uids(execution.Inventory().Survivors), workload.history) })
	for _, obj := range workload.created {
		if strings.HasSuffix(string(obj.GetUID()), "-a") {
			api.Publish(t, watch.Deleted, obj)
		}
	}
	eventually(t, ctx, func() bool {
		inventory := execution.Inventory()
		return slices.Equal(uids(inventory.History), workload.history) && slices.Equal(uids(inventory.Survivors), workload.survivors) && len(inventory.Gaps) == 0
	})
	api.CheckScopedRequests(t, fixtureObject(volumeKind, "foreign").GetUID())
}

func TestResolverRetainsPlacementThroughPodDeletion(t *testing.T) {
	ledger := New("attempt-1")
	resolver := newResourceResolver(ledger)
	record := func(event watch.EventType, obj apiObject) []lookup {
		t.Helper()
		observation, err := FromObject(obj.GetObjectKind().GroupVersionKind(), obj)
		if err != nil {
			t.Fatal(err)
		}
		if err := ledger.Observe(event, observation.Observation, time.Now()); err != nil {
			t.Fatal(err)
		}
		return resolver.spread(observation.Observation)
	}
	pod := &corev1.Pod{}
	pod.SetGroupVersionKind(podKind)
	pod.Namespace, pod.Name, pod.UID = "namespace-a", "app", "pod"
	pod.Spec.NodeName = "worker"
	claim := fixtureObject(claimKind, "a")
	pod.Spec.Volumes = []corev1.Volume{{VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim.GetName()}}}}
	record(watch.Added, pod)
	record(watch.Deleted, pod)
	record(watch.Added, claim)
	pv := fixtureObject(volumeKind, "a").(*corev1.PersistentVolume)
	pv.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: "driver", VolumeHandle: "disk"}
	requests := record(watch.Added, pv)
	want := lookup{kind: attachmentKind, name: fmt.Sprintf("csi-%x", sha256.Sum256([]byte("diskdriverworker"))), verify: attachmentVerifier{parent: pv.UID, pv: pv.Name, node: "worker", driver: "driver"}}
	if !slices.Equal(requests, []lookup{want}) {
		t.Fatalf("requests %v, want %v", requests, want)
	}
	va := fixtureObject(attachmentKind, "a").(*storagev1.VolumeAttachment)
	va.Name = want.name
	for _, mismatch := range []string{"pv", "driver", "node", "none"} {
		va.Spec.Attacher, va.Spec.NodeName, va.Spec.Source.PersistentVolumeName = "driver", "worker", ptr.To(pv.Name)
		switch mismatch {
		case "pv":
			va.Spec.Source.PersistentVolumeName = ptr.To("other")
		case "driver":
			va.Spec.Attacher = "other"
		case "node":
			va.Spec.NodeName = "other"
		}
		got, err := FromObject(attachmentKind, va)
		if err != nil {
			t.Fatal(err)
		}
		matched, err := want.verify.verify(got.Observation, ledger)
		if err != nil || matched != (mismatch == "none") {
			t.Errorf("unexpected verification for %s", mismatch)
		}
	}
}

func TestResolverInterpretsObservedPodFields(t *testing.T) {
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
	if len(obj.Relationships) != 0 || obj.node != "" {
		t.Fatalf("tracker interpreted the pod: %+v", obj)
	}
	ledger := New("attempt")
	if err := ledger.Observe(watch.Added, obj.Observation, time.Now()); err != nil {
		t.Fatal(err)
	}
	record, ok := ledger.GetByUID(obj.UID)
	if !ok || record.data == nil {
		t.Fatal("pod fields were not recorded")
	}
	pod.Spec.Volumes[0].PersistentVolumeClaim.ClaimName = "changed"
	stored := Object{Observation: record.Observation}
	if err := interpretFields(&stored); err != nil {
		t.Fatal(err)
	}
	if stored.node != "worker" || len(stored.Relationships) != 1 || stored.Relationships[0].Target.Name != "data" {
		t.Fatalf("resolver interpretation: %+v", stored)
	}
}

func TestResolverCoordinatesObservationAndLookup(t *testing.T) {
	ledger := New("attempt-1")
	resolver := newResourceResolver(ledger)
	resolver.ledgers = map[string]*Ledger{"attempt-1": ledger}
	var requested []lookup
	resolver.requestLookup = func(request lookup) { requested = append(requested, request) }

	claim := fixtureObject(claimKind, "a").(*corev1.PersistentVolumeClaim)
	observation, err := observeObject(claimKind, claim)
	if err != nil {
		t.Fatal(err)
	}
	if err := resolver.observe(watch.Added, observation, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	want := lookup{kind: volumeKind, name: claim.Spec.VolumeName, verify: bindingVerifier{parent: claim.UID}}
	if !slices.Equal(requested, []lookup{want}) {
		t.Fatalf("lookup requests %v, want %v", requested, want)
	}
	record, ok := ledger.GetByUID(claim.UID)
	if !ok || record.boundVolume != claim.Spec.VolumeName {
		t.Fatalf("recorded claim: %+v, found %t", record, ok)
	}

	pv := fixtureObject(volumeKind, "a")
	volume, err := observeObject(volumeKind, pv)
	if err != nil {
		t.Fatal(err)
	}
	if err := resolver.observe(watch.Added, volume, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	ref := corev1.ObjectReference{UID: pv.GetUID()}
	if err := resolver.missing(ref, time.Now()); err != nil {
		t.Fatal(err)
	}
	record, ok = ledger.GetByUID(pv.GetUID())
	if !ok || !record.Deleted {
		t.Fatalf("missing result not recorded: %+v, found %t", record, ok)
	}
}

func TestAttachmentPlacementsAreScopedToResolver(t *testing.T) {
	ledgerA, ledgerB := New("attempt-a"), New("attempt-b")
	resolverA, resolverB := newResourceResolver(ledgerA), newResourceResolver(ledgerB)
	record := func(ledger *Ledger, resolver *resourceResolver, obj apiObject) []lookup {
		t.Helper()
		observed, err := FromObject(obj.GetObjectKind().GroupVersionKind(), obj)
		if err != nil {
			t.Fatal(err)
		}
		if err := ledger.Observe(watch.Added, observed.Observation, time.Now()); err != nil {
			t.Fatal(err)
		}
		return resolver.spread(observed.Observation)
	}

	claim := fixtureObject(claimKind, "a").(*corev1.PersistentVolumeClaim)
	pv := fixtureObject(volumeKind, "a").(*corev1.PersistentVolume)
	pv.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: "driver", VolumeHandle: "disk"}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: claim.Namespace, UID: "pod"},
		Spec: corev1.PodSpec{NodeName: "worker", Volumes: []corev1.Volume{{
			VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim.Name}},
		}}},
	}
	pod.SetGroupVersionKind(podKind)
	record(ledgerA, &resolverA, pod)
	record(ledgerB, &resolverB, claim)
	if requests := record(ledgerB, &resolverB, pv); len(requests) != 0 {
		t.Fatalf("resolver B used resolver A's Pod placement: %v", requests)
	}
	requests := record(ledgerB, &resolverB, pod)
	if len(requests) != 1 || requests[0].kind != attachmentKind {
		t.Fatalf("resolver B did not use its own Pod placement: %v", requests)
	}
}
