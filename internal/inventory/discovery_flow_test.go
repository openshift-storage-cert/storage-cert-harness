package k8s

import (
	"context"
	"crypto/sha256"
	"fmt"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
)

type fixtureDiscovery map[string]DiscoveryResult

func (fixtureDiscovery) Supports(core.Resource) bool { return true }

func (f fixtureDiscovery) FindRelated(_ context.Context, start core.Resource, _ ResourceReader) (DiscoveryResult, error) {
	return f[start.UID], nil
}

func fixtureRef(obj apiObject) core.Resource {
	ref := corev1.ObjectReference{Name: obj.GetName(), Namespace: obj.GetNamespace(), UID: obj.GetUID()}
	ref.SetGroupVersionKind(obj.GetObjectKind().GroupVersionKind())
	return featureResource(ref)
}

// chain supplies a fixed discovery response for the first object in a test fixture.
func (f fixtureDiscovery) chain(start apiObject, children ...apiObject) {
	parent := fixtureRef(start)
	var result DiscoveryResult
	for _, child := range children {
		ref := fixtureRef(child)
		result.Resources = append(result.Resources, ref)
		result.Relationships = append(result.Relationships, DiscoveredRelationship{From: ref, To: parent, Kind: "fixture", Attribution: true})
		parent = ref
	}
	f[string(start.GetUID())] = result
}

type flowResult struct {
	created, survivors []string
	gaps               []string
}

func TestFakeClusterDiscoveryFlow(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	api := NewTrackerTestAPI(t, namespaceKind, podKind, claimKind, volumeKind, attachmentKind)
	tracker, err := NewTracker(api.Kubeconfig())
	if err != nil {
		t.Fatal(err)
	}
	tracker.collections = api.collections
	namespace := fixtureObject(namespaceKind, "a")
	claim := fixtureObject(claimKind, "a")
	volume := fixtureObject(volumeKind, "a").(*corev1.PersistentVolume)
	volume.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: "driver", VolumeHandle: "disk"}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: namespace.GetName(), UID: "Pod-a"}, Spec: corev1.PodSpec{NodeName: "worker", Volumes: []corev1.Volume{{VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim.GetName()}}}}}}
	pod.SetGroupVersionKind(podKind)
	attachment := fixtureObject(attachmentKind, "a").(*storagev1.VolumeAttachment)
	attachment.Name = fmt.Sprintf("csi-%x", sha256.Sum256([]byte("diskdriverworker")))
	attachment.Spec.Attacher, attachment.Spec.NodeName = "driver", "worker"
	foreign := fixtureObject(volumeKind, "foreign")

	start := core.Resource{Source: kubernetesSource, APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: claim.GetNamespace(), Name: claim.GetName(), UID: string(claim.GetUID())}
	related := core.Resource{Source: kubernetesSource, APIVersion: "v1", Kind: "PersistentVolume", Name: volume.GetName(), UID: string(volume.GetUID())}
	attached := core.Resource{Source: kubernetesSource, APIVersion: "storage.k8s.io/v1", Kind: "VolumeAttachment", Name: attachment.Name, UID: string(attachment.UID)}
	discovery := fixtureDiscovery{start.UID: {Resources: []core.Resource{related, attached}, Relationships: []DiscoveredRelationship{{From: related, To: start, Kind: "bound-to", Attribution: true}, {From: attached, To: related, Kind: "attached-to", Attribution: true}}}}
	execution, err := BeginExecution(ctx, tracker, "attempt-1", []string{"namespace-a"}, discovery)
	if err != nil {
		t.Fatal(err)
	}
	defer execution.Close()
	api.Publish(t, watch.Added, foreign)
	api.Publish(t, watch.Added, volume)
	api.Publish(t, watch.Added, attachment)
	api.Publish(t, watch.Added, namespace)
	api.Publish(t, watch.Added, pod)
	api.Publish(t, watch.Added, claim)

	var result flowResult
	eventually(t, ctx, func() bool {
		inventory := refreshInventory(ctx, execution)
		return len(inventory.History) == 5 && len(inventory.Survivors) == 5 && len(inventory.Gaps) == 0
	})

	eventually(t, ctx, func() bool {
		var pvLink, vaLink bool
		for _, r := range execution.Inventory().History {
			switch r.UID {
			case string(volume.UID):
				pvLink = hasDiscoveryLink(r, "bound-to", string(claim.GetUID()))
			case string(attachment.UID):
				vaLink = hasDiscoveryLink(r, "attached-to", string(volume.UID))
			}
		}
		return pvLink && vaLink
	})
	result.created = uids(execution.Inventory().History)
	api.Publish(t, watch.Deleted, pod)
	api.Publish(t, watch.Deleted, claim)
	api.Publish(t, watch.Deleted, volume)
	api.Publish(t, watch.Deleted, attachment)
	eventually(t, ctx, func() bool {
		inventory := refreshInventory(ctx, execution)
		return len(inventory.History) == 5 && len(inventory.Survivors) == 1 && len(inventory.Gaps) == 0
	})
	inventory := execution.Inventory()
	result.survivors, result.gaps = uids(inventory.Survivors), inventory.Gaps
	api.CheckScopedRequests(t, foreign.GetUID())
	want := flowResult{created: []string{"Namespace-a", "PersistentVolume-a", "PersistentVolumeClaim-a", "Pod-a", "VolumeAttachment-a"}, survivors: []string{"Namespace-a"}}
	if !reflect.DeepEqual(result, want) {
		t.Fatalf("flow = %+v, want %+v", result, want)
	}
}

func hasDiscoveryLink(record Record, kind, target string) bool {
	for _, relationship := range record.Relationships {
		if relationship.Kind == kind && string(relationship.Target.UID) == target {
			return true
		}
	}
	return false
}

func TestDiscoveryRevisitsPodWhenClaimBinds(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	api := NewTrackerTestAPI(t, namespaceKind, podKind, claimKind, volumeKind)
	tracker, err := NewTracker(api.Kubeconfig())
	if err != nil {
		t.Fatal(err)
	}
	tracker.collections = api.collections
	var podCalls atomic.Int32
	var bound atomic.Bool
	discovery := discoveryFunc(func(_ context.Context, resource core.Resource) (DiscoveryResult, error) {
		if resource.Kind != "Pod" {
			return DiscoveryResult{}, nil
		}
		podCalls.Add(1)
		if !bound.Load() {
			return DiscoveryResult{}, nil
		}
		pv := core.Resource{Source: kubernetesSource, APIVersion: "v1", Kind: "PersistentVolume", Name: "persistentvolume-a", UID: "PersistentVolume-a"}
		claim := core.Resource{Source: kubernetesSource, APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: "namespace-a", Name: "persistentvolumeclaim-a", UID: "PersistentVolumeClaim-a"}
		return DiscoveryResult{Resources: []core.Resource{pv}, Relationships: []DiscoveredRelationship{{From: pv, To: claim, Kind: "bound-to", Attribution: true}}}, nil
	})
	execution, err := BeginExecution(ctx, tracker, "attempt-1", []string{"namespace-a"}, discovery)
	if err != nil {
		t.Fatal(err)
	}
	defer execution.Close()
	ns := fixtureObject(namespaceKind, "a")
	claim := fixtureObject(claimKind, "a").(*corev1.PersistentVolumeClaim)
	claim.Spec.VolumeName = ""
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: ns.GetName(), UID: "pod-a"}, Spec: corev1.PodSpec{Volumes: []corev1.Volume{{VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim.Name}}}}}}
	pod.SetGroupVersionKind(podKind)
	api.Publish(t, watch.Added, ns)
	api.Publish(t, watch.Added, claim)
	api.Publish(t, watch.Added, pod)
	eventually(t, ctx, func() bool { return podCalls.Load() > 0 })
	previous := podCalls.Load()
	pv := fixtureObject(volumeKind, "a")
	api.Publish(t, watch.Added, pv)
	bound.Store(true)
	claim.Spec.VolumeName = pv.GetName()
	api.Publish(t, watch.Modified, claim)
	eventually(t, ctx, func() bool {
		if podCalls.Load() <= previous {
			return false
		}
		for _, record := range refreshInventory(ctx, execution).Survivors {
			if record.UID == string(pv.GetUID()) {
				return true
			}
		}
		return false
	})
}

func TestDiscoveryRevisitsPodAfterPVUpdateAndWaitsForAttachment(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	api := NewTrackerTestAPI(t, namespaceKind, podKind, claimKind, volumeKind, attachmentKind)
	tracker, err := NewTracker(api.Kubeconfig())
	if err != nil {
		t.Fatal(err)
	}
	tracker.collections = api.collections
	ns := fixtureObject(namespaceKind, "a")
	claim := fixtureObject(claimKind, "a").(*corev1.PersistentVolumeClaim)
	pv := fixtureObject(volumeKind, "a").(*corev1.PersistentVolume)
	attachment := fixtureObject(attachmentKind, "a").(*storagev1.VolumeAttachment)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: ns.GetName(), UID: "pod-a"}, Spec: corev1.PodSpec{NodeName: "worker", Volumes: []corev1.Volume{{VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim.Name}}}}}}
	pod.SetGroupVersionKind(podKind)
	pvRef := core.Resource{Source: kubernetesSource, APIVersion: "v1", Kind: "PersistentVolume", Name: pv.Name, UID: string(pv.UID)}
	claimRef := core.Resource{Source: kubernetesSource, APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: claim.Namespace, Name: claim.Name, UID: string(claim.UID)}
	vaRef := core.Resource{Source: kubernetesSource, APIVersion: "storage.k8s.io/v1", Kind: "VolumeAttachment", Name: attachment.Name, UID: string(attachment.UID)}
	var ready atomic.Bool
	var podCalls atomic.Int32
	discovery := discoveryFunc(func(_ context.Context, resource core.Resource) (DiscoveryResult, error) {
		if resource.UID != string(pod.UID) {
			return DiscoveryResult{}, nil
		}
		podCalls.Add(1)
		result := DiscoveryResult{Resources: []core.Resource{pvRef}, Relationships: []DiscoveredRelationship{{From: pvRef, To: claimRef, Kind: "bound-to", Attribution: true}}}
		if ready.Load() {
			result.Resources = append(result.Resources, vaRef)
			result.Relationships = append(result.Relationships, DiscoveredRelationship{From: vaRef, To: pvRef, Kind: "attached-to", Attribution: true})
		}
		return result, nil
	})
	execution, err := BeginExecution(ctx, tracker, "attempt-1", []string{ns.GetName()}, discovery)
	if err != nil {
		t.Fatal(err)
	}
	defer execution.Close()
	api.Publish(t, watch.Added, ns)
	api.Publish(t, watch.Added, claim)
	api.Publish(t, watch.Added, pv)
	api.Publish(t, watch.Added, pod)
	eventually(t, ctx, func() bool {
		inventory := refreshInventory(ctx, execution)
		return slices.Contains(uids(inventory.Survivors), string(pv.UID)) && podCalls.Load() > 0
	})
	if slices.Contains(uids(execution.Inventory().Survivors), string(attachment.UID)) {
		t.Fatal("attachment present before it was created")
	}
	previous := podCalls.Load()
	api.Publish(t, watch.Added, attachment)
	ready.Store(true)
	pv.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: "driver", VolumeHandle: "disk"}
	api.Publish(t, watch.Modified, pv)
	eventually(t, ctx, func() bool {
		inventory := refreshInventory(ctx, execution)
		return podCalls.Load() > previous && slices.Contains(uids(inventory.Survivors), string(attachment.UID))
	})
	api.Publish(t, watch.Deleted, pod)
	api.Publish(t, watch.Deleted, claim)
	api.Publish(t, watch.Deleted, pv)
	api.Publish(t, watch.Deleted, ns)
	eventually(t, ctx, func() bool {
		inventory := refreshInventory(ctx, execution)
		return len(inventory.Survivors) == 1 && inventory.Survivors[0].UID == string(attachment.UID)
	})
	if execution.Done().Done {
		t.Fatal("cleanup completed while the attachment remains")
	}
	api.Publish(t, watch.Deleted, attachment)
	inventory, err := execution.WaitForDeletion(ctx)
	if err != nil || len(inventory.Survivors) != 0 || len(inventory.History) != 5 || len(inventory.Gaps) != 0 {
		t.Fatalf("cleanup result=%+v err=%v", inventory, err)
	}
}

type readerDiscovery func(context.Context, core.Resource, ResourceReader) (DiscoveryResult, error)

func (readerDiscovery) Supports(core.Resource) bool { return true }

func (f readerDiscovery) FindRelated(ctx context.Context, start core.Resource, reader ResourceReader) (DiscoveryResult, error) {
	return f(ctx, start, reader)
}

func recordedClaim(reader ResourceReader, start core.Resource) *corev1.PersistentVolumeClaim {
	record, _ := reader.GetByID(start.Source, start.UID)
	return record.SourceData().(*corev1.PersistentVolumeClaim)
}

func TestDiscoveryTracksSurvivingVolumeAfterClaimDeletion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	api := NewTrackerTestAPI(t, namespaceKind, claimKind, volumeKind)
	tracker, err := NewTracker(api.Kubeconfig())
	if err != nil {
		t.Fatal(err)
	}
	tracker.collections = api.collections
	namespace := fixtureObject(namespaceKind, "a")
	claim := fixtureObject(claimKind, "a").(*corev1.PersistentVolumeClaim)
	volume := fixtureObject(volumeKind, "a")
	dependent := core.Resource{Source: kubernetesSource, Kind: "PersistentVolume", APIVersion: "v1", Name: volume.GetName(), UID: string(volume.GetUID())}

	entered := make(chan string, 1)
	release := make(chan struct{})
	discovery := readerDiscovery(func(ctx context.Context, start core.Resource, reader ResourceReader) (DiscoveryResult, error) {
		if start.Kind != claimKind.Kind {
			return DiscoveryResult{}, nil
		}
		candidate := recordedClaim(reader, start).Spec.VolumeName
		select {
		case entered <- candidate:
		default:
		}
		select {
		case <-release:
		case <-ctx.Done():
			return DiscoveryResult{}, ctx.Err()
		}
		return DiscoveryResult{Resources: []core.Resource{dependent}, Relationships: []DiscoveredRelationship{
			{From: dependent, To: start, Kind: "bound-to", Attribution: true},
		}}, nil
	})
	execution, err := BeginExecution(ctx, tracker, "attempt-1", []string{namespace.GetName()}, discovery)
	if err != nil {
		t.Fatal(err)
	}
	defer execution.Close()

	api.Publish(t, watch.Added, namespace)
	api.Publish(t, watch.Added, claim)
	api.Publish(t, watch.Added, volume)
	select {
	case candidate := <-entered:
		if candidate != volume.GetName() {
			t.Fatalf("candidate = %+v", candidate)
		}
	case <-ctx.Done():
		t.Fatal("discovery did not receive the binding")
	}
	api.Publish(t, watch.Deleted, claim)
	eventually(t, ctx, func() bool {
		for _, record := range execution.Inventory().History {
			if record.UID == string(claim.UID) {
				return record.DeleteObserved
			}
		}
		return false
	})
	close(release)
	eventually(t, ctx, func() bool {
		return slices.Contains(uids(refreshInventory(ctx, execution).Survivors), dependent.UID)
	})
	api.Publish(t, watch.Deleted, volume)
	eventually(t, ctx, func() bool {
		return !slices.Contains(uids(refreshInventory(ctx, execution).Survivors), dependent.UID)
	})
}

func TestDiscoveryFollowsAttachmentAfterPodDeletion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	api := NewTrackerTestAPI(t, namespaceKind, podKind, claimKind, volumeKind, attachmentKind)
	tracker, err := NewTracker(api.Kubeconfig())
	if err != nil {
		t.Fatal(err)
	}
	tracker.collections = api.collections
	ns := fixtureObject(namespaceKind, "a")
	claim := fixtureObject(claimKind, "a").(*corev1.PersistentVolumeClaim)
	pv := fixtureObject(volumeKind, "a")
	claim.Spec.VolumeName = pv.GetName()
	va := fixtureObject(attachmentKind, "a").(*storagev1.VolumeAttachment)
	va.Spec.NodeName, va.Spec.Attacher = "worker", "driver"
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: ns.GetName(), UID: "pod-a"},
		Spec: corev1.PodSpec{NodeName: "worker", Volumes: []corev1.Volume{{
			VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim.Name}},
		}}},
	}
	pod.SetGroupVersionKind(podKind)
	claimRef := core.Resource{Source: kubernetesSource, APIVersion: "v1", Kind: claimKind.Kind, Namespace: claim.Namespace, Name: claim.Name, UID: string(claim.UID)}
	pvRef := core.Resource{Source: kubernetesSource, APIVersion: "v1", Kind: volumeKind.Kind, Name: pv.GetName(), UID: string(pv.GetUID())}
	followup, err := (AttachmentBinding{Volume: pvRef, Driver: "driver", Node: "worker"}).Followup("csi-test")
	if err != nil {
		t.Fatal(err)
	}
	va.Name = followup.Target().Name
	var returned atomic.Bool
	entered := make(chan string, 1)
	release := make(chan struct{})
	discovery := readerDiscovery(func(ctx context.Context, seed core.Resource, reader ResourceReader) (DiscoveryResult, error) {
		if seed.UID != string(pod.UID) || returned.Swap(true) {
			return DiscoveryResult{}, nil
		}
		record, _ := reader.GetByID(seed.Source, seed.UID)
		source := record.SourceData().(*corev1.Pod)
		claims := reader.FindByName(kubernetesKind(claimKind), seed.Namespace, source.Spec.Volumes[0].PersistentVolumeClaim.ClaimName)
		if len(claims) != 1 || claims[0].UID != claimRef.UID || recordedClaim(reader, claimRef).Spec.VolumeName != pvRef.Name {
			return DiscoveryResult{}, fmt.Errorf("missing recorded binding")
		}
		entered <- source.Spec.NodeName
		select {
		case <-release:
		case <-ctx.Done():
			return DiscoveryResult{}, ctx.Err()
		}
		return DiscoveryResult{Resources: []core.Resource{pvRef}, Relationships: []DiscoveredRelationship{
			{From: pvRef, To: claimRef, Kind: "bound-to", Attribution: true},
		}, Followups: []DiscoveryFollowup{followup}}, nil
	})
	execution, err := BeginExecution(ctx, tracker, "attempt-1", []string{ns.GetName()}, discovery)
	if err != nil {
		t.Fatal(err)
	}
	defer execution.Close()

	api.Publish(t, watch.Added, ns)
	api.Publish(t, watch.Added, claim)
	api.Publish(t, watch.Added, pv)
	eventually(t, ctx, func() bool {
		return slices.Contains(uids(execution.Inventory().Survivors), claimRef.UID)
	})
	if slices.Contains(uids(execution.Inventory().History), pvRef.UID) {
		t.Fatal("the tracker looked up the PV before the selected provider returned it")
	}
	api.Publish(t, watch.Added, pod)
	select {
	case placement := <-entered:
		if placement != "worker" {
			t.Fatalf("placement = %+v", placement)
		}
	case <-ctx.Done():
		t.Fatal("discovery did not receive Pod placement")
	}
	api.Publish(t, watch.Deleted, pod)
	api.Publish(t, watch.Deleted, claim)
	eventually(t, ctx, func() bool {
		inventory := execution.Inventory()
		history, survivors := uids(inventory.History), uids(inventory.Survivors)
		return slices.Contains(history, string(pod.UID)) && slices.Contains(history, claimRef.UID) &&
			!slices.Contains(survivors, string(pod.UID)) && !slices.Contains(survivors, claimRef.UID)
	})
	close(release)
	eventually(t, ctx, func() bool {
		return slices.Contains(uids(refreshInventory(ctx, execution).Survivors), pvRef.UID)
	})
	if gaps := refreshInventory(ctx, execution).Gaps; len(gaps) != 0 {
		t.Fatalf("absent candidate reported a gap: %v", gaps)
	}
	for _, mismatch := range []string{"node", "driver", "volume"} {
		wrong := va.DeepCopy()
		wrong.UID += types.UID("-wrong-" + mismatch)
		switch mismatch {
		case "node":
			wrong.Spec.NodeName = "other-worker"
		case "driver":
			wrong.Spec.Attacher = "other-driver"
		case "volume":
			*wrong.Spec.Source.PersistentVolumeName = "other-volume"
		}
		api.Publish(t, watch.Added, wrong)
		got := refreshInventory(ctx, execution)
		if len(got.Gaps) != 1 || slices.Contains(uids(got.History), string(wrong.UID)) {
			t.Fatalf("wrong %s: history=%v gaps=%v", mismatch, uids(got.History), got.Gaps)
		}
		api.Publish(t, watch.Deleted, wrong)
	}
	api.Publish(t, watch.Added, va)
	got := refreshInventory(ctx, execution)
	if len(got.Gaps) != 0 || !slices.ContainsFunc(got.PendingDeletion(), func(r Record) bool {
		return r.UID == string(va.UID) && slices.ContainsFunc(r.Relationships, func(link Relationship) bool {
			return link.Match == MatchByUID && link.Target.UID == pvRef.UID
		})
	}) {
		t.Fatalf("valid attachment missing verified PV link: %+v", got)
	}
	api.Publish(t, watch.Deleted, va)
	eventually(t, ctx, func() bool {
		inventory := refreshInventory(ctx, execution)
		return slices.Contains(uids(inventory.History), string(va.GetUID())) &&
			!slices.Contains(uids(inventory.Survivors), string(va.GetUID())) && len(inventory.Gaps) == 0
	})
}
