package k8s

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
)

var profileKind = schema.FromAPIVersionAndKind("cdi.kubevirt.io/v1beta1", "StorageProfile")
var classKind = storagev1.SchemeGroupVersion.WithKind("StorageClass")

func registerNamedFixture(t *testing.T, registrar core.ResourceRegistrar, obj apiObject) {
	t.Helper()
	target := fixtureRef(obj)
	target.UID = ""
	if err := registrar.TrackNamed(target); err != nil {
		t.Fatal(err)
	}
}

// Drive a real tracker pass in tests without waiting for the one-second ticker.
func refreshSession(ctx context.Context, session KubernetesSession) {
	session.(*Session).tracker.refresh(ctx)
}

func refreshInventory(ctx context.Context, execution *ExecutionInventory) Inventory {
	refreshSession(ctx, execution.coordinator.session)
	return execution.Inventory()
}

func TestTrackerUsesDeclaredResourceForWatchAndLookup(t *testing.T) {
	paths := make(chan string, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if r.URL.Query().Get("watch") == "true" {
			path += "?watch=true"
		}
		paths <- path
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("watch") == "true" {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		if strings.HasSuffix(r.URL.Path, "/bird") {
			_, _ = w.Write([]byte(`{"apiVersion":"example.test/v1","kind":"Goose","metadata":{"name":"bird"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"apiVersion":"example.test/v1","kind":"GooseList","metadata":{"resourceVersion":"1"},"items":[]}`))
	}))
	defer server.Close()
	client, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	kind := schema.GroupVersionKind{Group: "example.test", Version: "v1", Kind: "Goose"}
	c := Collection{Kind: kind, Resource: "geese", Namespaced: true}
	ctx, cancel := context.WithCancel(t.Context())
	o := &watchGroup{ctx: ctx, cancel: cancel, sink: &testSink{}}
	a := &attemptTracker{Tracker: &Tracker{client: client, collections: []Collection{c}}, o: o, collections: map[string]bool{}}
	defer o.Close()
	a.scope("work", c, "")
	resource, err := a.resource(kind)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resource.Namespace("work").Get(ctx, "bird", metav1.GetOptions{}); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"/apis/example.test/v1/namespaces/work/geese": false, "/apis/example.test/v1/namespaces/work/geese?watch=true": false, "/apis/example.test/v1/namespaces/work/geese/bird": false}
	for !want["/apis/example.test/v1/namespaces/work/geese"] || !want["/apis/example.test/v1/namespaces/work/geese?watch=true"] || !want["/apis/example.test/v1/namespaces/work/geese/bird"] {
		select {
		case path := <-paths:
			if _, ok := want[path]; !ok {
				t.Fatalf("unexpected resource path %q", path)
			}
			want[path] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("missing resource requests: %v", want)
		}
	}
}

func TestTrackerUsesNamespaceBaselineDespiteClockSkew(t *testing.T) {
	configMapKind := corev1.SchemeGroupVersion.WithKind("ConfigMap")
	api := NewTrackerTestAPI(t, namespaceKind, configMapKind)
	tracker, err := NewTracker(api.Kubeconfig())
	if err != nil {
		t.Fatal(err)
	}
	tracker.collections = api.collections
	existing := fixtureObject(namespaceKind, "existing")
	api.Publish(t, watch.Added, existing)
	ns := fixtureObject(namespaceKind, "a")
	ex, err := BeginExecution(t.Context(), tracker, "attempt-1", []string{existing.GetName(), ns.GetName()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ex.Close()
	ns.SetCreationTimestamp(metav1.NewTime(time.Now().Add(-5 * time.Second)))
	api.Publish(t, watch.Added, ns)
	child := fixtureObject(configMapKind, "a")
	api.Publish(t, watch.Added, child)

	s := refreshInventory(t.Context(), ex)
	want := []string{string(child.GetUID()), string(ns.GetUID())}
	if got := uids(s.Survivors); !slices.Equal(got, want) || len(s.Gaps) != 0 {
		t.Fatalf("survivors %v, gaps %v; want %v and no gaps", got, s.Gaps, want)
	}
	api.Publish(t, watch.Deleted, child)
	api.Publish(t, watch.Deleted, ns)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s, err = ex.WaitForDeletion(ctx)
	if err != nil || len(s.Survivors) != 0 || !slices.Equal(uids(s.History), want) || len(s.Gaps) != 0 {
		t.Fatalf("after deletion: history %v, survivors %v, gaps %v, err %v", uids(s.History), uids(s.Survivors), s.Gaps, err)
	}
}

func TestDoneReflectsCurrentInventory(t *testing.T) {
	api := NewTrackerTestAPI(t, namespaceKind)
	tracker, err := NewTracker(api.Kubeconfig())
	if err != nil {
		t.Fatal(err)
	}
	tracker.collections = api.collections
	ns := fixtureObject(namespaceKind, "a")
	execution, err := BeginExecution(t.Context(), tracker, "attempt-1", []string{ns.GetName()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer execution.Close()
	api.Publish(t, watch.Added, ns)
	refreshSession(t.Context(), execution.coordinator.session)
	status := execution.Done()
	if status.Done || len(status.Inventory.Survivors) != 1 {
		t.Fatalf("live namespace: %+v", status)
	}
	api.Publish(t, watch.Deleted, ns)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	eventually(t, ctx, func() bool {
		refreshSession(ctx, execution.coordinator.session)
		return execution.Done().Done
	})
}

func TestTrackerTwoDisks(t *testing.T) {
	for _, podFirst := range []bool{true, false} {
		t.Run(fmt.Sprint("scheduledFirst=", podFirst), func(t *testing.T) {
			kinds := []schema.GroupVersionKind{namespaceKind, podKind, claimKind, volumeKind, attachmentKind}
			api := NewTrackerTestAPI(t, kinds...)
			tracker, err := NewTracker(api.Kubeconfig())
			if err != nil {
				t.Fatal(err)
			}
			tracker.collections = api.collections
			discovery := fixtureDiscovery{}
			ns := fixtureObject(namespaceKind, "a")
			foreign := fixtureObject(volumeKind, "foreign")
			api.Publish(t, watch.Added, foreign)
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: ns.GetName(), UID: "pod"}, Spec: corev1.PodSpec{NodeName: "worker"}}
			pod.SetGroupVersionKind(podKind)
			var claims, pvs, attachments []apiObject
			for _, side := range []string{"a", "b"} {
				claim := fixtureObject(claimKind, side).(*corev1.PersistentVolumeClaim)
				claim.Namespace = ns.GetName()
				pv := fixtureObject(volumeKind, side).(*corev1.PersistentVolume)
				pv.Spec.ClaimRef.Namespace = claim.Namespace
				pv.Spec.CSI = &corev1.CSIPersistentVolumeSource{VolumeHandle: side, Driver: "driver"}
				claims = append(claims, claim)
				pvs = append(pvs, pv)
				va := fixtureObject(attachmentKind, side).(*storagev1.VolumeAttachment)
				va.Name = fmt.Sprintf("csi-%x", sha256.Sum256([]byte(side+"driverworker")))
				va.Spec.Attacher = "driver"
				va.Spec.NodeName = "worker"
				api.Publish(t, watch.Added, va)
				discovery.chain(claim, pv, va)
				attachments = append(attachments, va)
				pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: side, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim.Name}}})
			}
			ex, err := BeginExecution(t.Context(), tracker, "attempt-1", []string{"namespace-a"}, discovery)
			if err != nil {
				t.Fatal(err)
			}
			defer ex.Close()
			api.Publish(t, watch.Added, ns)
			if podFirst {
				api.Publish(t, watch.Added, pod)
			}
			for i, claim := range claims {
				api.Publish(t, watch.Added, pvs[i])
				api.Publish(t, watch.Added, claim)
			}
			if !podFirst {
				api.Publish(t, watch.Added, pod)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			eventually(t, ctx, func() bool {
				ids := uids(refreshInventory(ctx, ex).Survivors)
				return slices.Contains(ids, string(attachments[0].GetUID())) && slices.Contains(ids, string(attachments[1].GetUID()))
			})
			api.Publish(t, watch.Deleted, pod)
			for i, claim := range claims {
				api.Publish(t, watch.Deleted, claim)
				api.Publish(t, watch.Deleted, pvs[i])
			}
			api.Publish(t, watch.Deleted, ns)
			for _, va := range attachments {
				api.Publish(t, watch.Deleted, va)
			}
			s, err := ex.WaitForDeletion(ctx)
			if err != nil || len(s.Survivors) != 0 || len(s.Gaps) != 0 || len(s.History) != 8 {
				t.Fatalf("cleanup %+v err=%v", s, err)
			}
			api.CheckScopedRequests(t)
		})
	}
}

func RunLiveTrackerBoundPV(t *testing.T, discovery Discovery) {
	t.Helper()
	config, sc := os.Getenv("TRACKER_TEST_KUBECONFIG"), os.Getenv("TRACKER_TEST_STORAGE_CLASS")
	if config == "" || sc == "" {
		t.Skip("set TRACKER_TEST_KUBECONFIG and TRACKER_TEST_STORAGE_CLASS")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	tr, err := NewTracker(config)
	if err != nil {
		t.Fatal(err)
	}
	tr.collections = slices.DeleteFunc(tr.collections, func(c Collection) bool {
		return c.Kind != namespaceKind && c.Kind != claimKind && c.Kind != podKind && c.Kind != volumeKind && c.Kind != attachmentKind
	})
	name := fmt.Sprintf("tracker-test-%d", time.Now().UnixNano())
	ex, err := BeginExecution(ctx, tr, name, []string{name}, discovery)
	if err != nil {
		t.Fatal(err)
	}
	defer ex.Close()
	create := func(obj apiObject) *unstructured.Unstructured {
		k := obj.GetObjectKind().GroupVersionKind()
		raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		if err != nil {
			t.Fatal(err)
		}
		c, err := tr.resource(k)
		if err != nil {
			t.Fatal(err)
		}
		u := &unstructured.Unstructured{Object: raw}
		var made *unstructured.Unstructured
		if obj.GetNamespace() == "" {
			made, err = c.Create(ctx, u, metav1.CreateOptions{})
		} else {
			made, err = c.Namespace(obj.GetNamespace()).Create(ctx, u, metav1.CreateOptions{})
		}
		if err != nil {
			t.Fatal(err)
		}
		return made
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{ExecutionLabel: name}}}
	ns.SetGroupVersionKind(namespaceKind)
	uid := create(ns).GetUID()
	del := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}
	namespaces, err := tr.resource(namespaceKind)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		err := namespaces.Delete(ctx, name, del)
		if err != nil && !apierrors.IsNotFound(err) {
			t.Error(err)
		}
	})
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "disk", Namespace: name}, Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: ptr.To(sc), AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Mi")}}}}
	claim.SetGroupVersionKind(claimKind)
	claimUID := create(claim).GetUID()
	var pvUID types.UID
	eventually(t, ctx, func() bool {
		for _, r := range ex.Inventory().Survivors {
			if r.GroupVersionKind() == volumeKind {
				pvUID = types.UID(r.UID)
				return true
			}
		}
		return false
	})
	if err := namespaces.Delete(ctx, name, del); err != nil {
		t.Fatal(err)
	}
	s, err := ex.WaitForDeletion(ctx)
	if err != nil || len(s.Gaps) != 0 || len(s.Survivors) != 0 || !slices.Contains(uids(s.History), string(claimUID)) || !slices.Contains(uids(s.History), string(pvUID)) {
		t.Fatalf("cleanup: %+v %v", s, err)
	}
	t.Logf("confirmed namespace %s, claim %s, PV %s deleted", name, claimUID, pvUID)
}

// A claim may bind after teardown has begun; its PV then holds the gate independently.
func TestTrackerClaimBindsDuringCleanup(t *testing.T) {
	api := NewTrackerTestAPI(t, namespaceKind, claimKind, volumeKind)
	tracker, err := NewTracker(api.Kubeconfig())
	if err != nil {
		t.Fatal(err)
	}
	tracker.collections = api.collections
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ns := fixtureObject(namespaceKind, "a")
	claim := fixtureObject(claimKind, "a").(*corev1.PersistentVolumeClaim)
	pv := fixtureObject(volumeKind, "a")
	responses := fixtureDiscovery{}
	responses.chain(claim, pv)
	discovery := readerDiscovery(func(ctx context.Context, src core.Resource, reader ResourceReader) (DiscoveryResult, error) {
		if src.Kind != claimKind.Kind {
			return DiscoveryResult{}, nil
		}
		name := recordedClaim(reader, src).Spec.VolumeName
		if name == "" {
			return DiscoveryResult{}, nil
		}
		if name != pv.GetName() {
			return DiscoveryResult{}, fmt.Errorf("unexpected volume %q", name)
		}
		return responses.FindRelated(ctx, src, reader)
	})
	ex, err := BeginExecution(ctx, tracker, "attempt-1", []string{ns.GetName()}, discovery)
	if err != nil {
		t.Fatal(err)
	}
	defer ex.Close()
	api.Publish(t, watch.Added, ns)
	claim.Spec.VolumeName = ""
	api.Publish(t, watch.Added, claim)
	eventually(t, ctx, func() bool { return len(refreshInventory(ctx, ex).Survivors) == 2 })
	type result struct {
		snapshot Inventory
		err      error
	}
	done := make(chan result, 1)
	go func() { s, err := ex.WaitForDeletion(ctx); done <- result{s, err} }()
	claim.Spec.VolumeName = pv.GetName()
	api.Publish(t, watch.Added, pv)
	api.Publish(t, watch.Modified, claim)
	api.WaitForRead(t, string(pv.GetUID()))
	api.Publish(t, watch.Deleted, claim)
	api.Publish(t, watch.Deleted, ns)
	eventually(t, ctx, func() bool {
		return slices.Equal(uids(refreshInventory(ctx, ex).Survivors), []string{string(pv.GetUID())})
	})
	select {
	case got := <-done:
		t.Fatalf("cleanup released while PV was alive: %+v", got)
	default:
	}
	api.Publish(t, watch.Deleted, pv)
	select {
	case got := <-done:
		if got.err != nil || len(got.snapshot.Gaps) != 0 || len(got.snapshot.Survivors) != 0 || len(got.snapshot.History) != 3 {
			t.Fatalf("final cleanup: %+v", got)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	api.CheckScopedRequests(t)
}

func TestTrackerSharedSnapshotAndTemporaryClass(t *testing.T) {
	api := NewTrackerTestAPI(t, namespaceKind, snapshotKind, contentKind, classKind, profileKind)
	tr, err := NewTracker(api.Kubeconfig())
	if err != nil {
		t.Fatal(err)
	}
	tr.collections = api.collections
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	discovery := fixtureDiscovery{}
	discovery.chain(fixtureObject(snapshotKind, "shared"), fixtureObject(contentKind, "shared"))
	discovery.chain(fixtureObject(classKind, "shared"), fixtureObject(profileKind, "shared"))
	ex, err := BeginExecution(ctx, tr, "attempt-1", []string{"workload"}, discovery)
	if err != nil {
		t.Fatal(err)
	}
	defer ex.Close()
	snapshots := core.Resource{Source: kubernetesSource, APIVersion: snapshotKind.GroupVersion().String(), Kind: snapshotKind.Kind, Namespace: "namespace-shared"}
	if err := ex.WatchCollection(snapshots); err != nil {
		t.Fatal(err)
	}
	foreign := fixtureObject(snapshotKind, "other")
	foreign.SetNamespace("namespace-shared")
	api.Publish(t, watch.Added, foreign)
	snap := fixtureObject(snapshotKind, "shared").(*snapshotv1.VolumeSnapshot)
	content := fixtureObject(contentKind, "shared")
	snap.SetLabels(map[string]string{ExecutionLabel: "attempt-1"})
	snap.Status = &snapshotv1.VolumeSnapshotStatus{BoundVolumeSnapshotContentName: ptr.To(content.GetName())}
	class := fixtureObject(classKind, "shared")
	profile := fixtureObject(profileKind, "shared")
	registerNamedFixture(t, ex, class)
	owned := []apiObject{content, profile, snap, class}
	for _, obj := range owned {
		api.Publish(t, watch.Added, obj)
	}
	eventually(t, ctx, func() bool { return len(refreshInventory(ctx, ex).Survivors) == len(owned) })
	for _, obj := range owned {
		api.Publish(t, watch.Deleted, obj)
	}
	s, err := ex.WaitForDeletion(ctx)
	if err != nil || len(s.Survivors) != 0 || len(s.History) != 4 || len(s.Gaps) != 0 {
		t.Fatalf("cleanup %+v err=%v", s, err)
	}
	api.CheckScopedRequests(t)
}

func TestResourceRegistrarScopesAdditionalKind(t *testing.T) {
	kind := corev1.SchemeGroupVersion.WithKind("ConfigMap")
	api := NewTrackerTestAPI(t, namespaceKind, kind)
	ex := api.NewTracker(t).StartAttempt(t, "attempt-1", "workload")
	var registrar core.ResourceRegistrar = ex
	collection := core.Resource{Source: kubernetesSource, APIVersion: "v1", Kind: kind.Kind, Namespace: "shared"}
	if err := registrar.WatchCollection(collection); err != nil {
		t.Fatal(err)
	}
	foreign := fixtureObject(kind, "other")
	foreign.SetNamespace("shared")
	foreign.SetLabels(map[string]string{ExecutionLabel: "attempt-2"})
	api.Publish(t, watch.Added, foreign)
	for _, ns := range []string{"shared", "first", "second", "foreign"} {
		obj := fixtureObject(kind, ns)
		obj.SetNamespace(ns)
		obj.SetName("settings")
		id := "attempt-1"
		if ns == "foreign" {
			id = "attempt-2"
		}
		obj.SetLabels(map[string]string{ExecutionLabel: id})
		api.Publish(t, watch.Added, obj)
		if ns != "shared" {
			registerNamedFixture(t, registrar, obj)
		}
	}
	api.WaitForRead(t, "ConfigMap-foreign")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	eventually(t, ctx, func() bool {
		got := refreshInventory(ctx, ex)
		return slices.Equal(uids(got.Survivors), []string{"ConfigMap-first", "ConfigMap-second", "ConfigMap-shared"}) && len(got.Gaps) == 0
	})
	for _, uid := range []string{"ConfigMap-foreign", "ConfigMap-other"} {
		if _, found := ex.coordinator.GetByID(kubernetesSource, uid); found {
			t.Errorf("unrelated %s reached the ledger", uid)
		}
	}
	api.CheckScopedRequests(t)
}

func TestResourceRegistrarRejectsInvalidScope(t *testing.T) {
	kind := corev1.SchemeGroupVersion.WithKind("ConfigMap")
	api := NewTrackerTestAPI(t, namespaceKind, kind, classKind)
	ex := api.NewTracker(t).StartAttempt(t, "attempt-1", "workload")
	for _, target := range []core.Resource{
		{Source: kubernetesSource, APIVersion: "v1", Kind: kind.Kind},
		{Source: kubernetesSource, APIVersion: "v1", Kind: kind.Kind, Namespace: "shared", Name: "settings"},
		{Source: kubernetesSource, APIVersion: classKind.GroupVersion().String(), Kind: classKind.Kind, Namespace: "shared"},
		{Source: "other", APIVersion: "v1", Kind: kind.Kind, Namespace: "shared"},
	} {
		if err := ex.WatchCollection(target); err == nil {
			t.Errorf("accepted invalid collection %+v", target)
		}
	}
	for _, target := range []core.Resource{
		{Source: kubernetesSource, APIVersion: "v1", Kind: kind.Kind, Namespace: "shared"},
		{Source: kubernetesSource, APIVersion: "v1", Kind: kind.Kind, Name: "settings"},
		{Source: kubernetesSource, APIVersion: "v1", Kind: "Unknown", Name: "unknown"},
		{Source: "other", APIVersion: "v1", Kind: kind.Kind, Namespace: "shared", Name: "settings"},
	} {
		if err := ex.TrackNamed(target); err == nil {
			t.Errorf("accepted invalid lookup %+v", target)
		}
	}
	api.CheckScopedRequests(t)
}

func TestTrackerContinuesAfterCleanupTimeout(t *testing.T) {
	api := NewTrackerTestAPI(t, namespaceKind, claimKind, volumeKind)
	tracker, err := NewTracker(api.Kubeconfig())
	if err != nil {
		t.Fatal(err)
	}
	tracker.collections = api.collections
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	discovery := fixtureDiscovery{}
	discovery.chain(fixtureObject(claimKind, "a"), fixtureObject(volumeKind, "a"))
	first, err := BeginExecution(ctx, tracker, "attempt-1", []string{"namespace-a"}, discovery)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	namespaceA := fixtureObject(namespaceKind, "a")
	claimA := fixtureObject(claimKind, "a")
	volumeA := fixtureObject(volumeKind, "a")
	api.Publish(t, watch.Added, namespaceA)
	api.Publish(t, watch.Added, volumeA)
	api.Publish(t, watch.Added, claimA)
	eventually(t, ctx, func() bool {
		return slices.Equal(uids(first.Inventory().Survivors), []string{"Namespace-a", "PersistentVolume-a", "PersistentVolumeClaim-a"})
	})

	wait, stopWait := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stopWait()
	if _, err := first.WaitForDeletion(wait); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected cleanup timeout, got %v", err)
	}

	second, err := BeginExecution(ctx, tracker, "attempt-2", []string{"namespace-b"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	namespaceB := fixtureObject(namespaceKind, "b")
	namespaceB.SetLabels(map[string]string{ExecutionLabel: "attempt-2"})
	api.Publish(t, watch.Added, namespaceB)
	eventually(t, ctx, func() bool {
		return slices.Equal(uids(second.Inventory().Survivors), []string{"Namespace-b"})
	})

	api.Publish(t, watch.Deleted, volumeA)
	eventually(t, ctx, func() bool {
		inventory := first.Inventory()
		return slices.Equal(uids(inventory.Survivors), []string{"Namespace-a", "PersistentVolumeClaim-a"}) &&
			slices.Equal(uids(inventory.History), []string{"Namespace-a", "PersistentVolume-a", "PersistentVolumeClaim-a"})
	})
	if got := uids(second.Inventory().History); !slices.Equal(got, []string{"Namespace-b"}) {
		t.Fatalf("second attempt includes first attempt resources: %v", got)
	}
	api.CheckScopedRequests(t)
}

func TestTrackerOneShotAndNamedWatch(t *testing.T) {
	api := NewTrackerTestAPI(t, namespaceKind, volumeKind)
	execution := api.NewTracker(t).StartAttempt(t, "attempt", "work")
	pv := fixtureObject(volumeKind, "a")
	api.Publish(t, watch.Added, pv)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	key := k8sKey(fixtureRef(pv))
	item, found, err := execution.tracker.Get(ctx, key)
	if err != nil || !found || item.Key != key {
		t.Fatalf("one-shot GET returned %+v, found=%v, err=%v", item, found, err)
	}
	otherUID := key
	otherUID.UID = "other"
	if _, found, err := execution.tracker.Get(ctx, otherUID); err != nil || found {
		t.Fatalf("one-shot GET matched a replacement: found=%v, err=%v", found, err)
	}
	if _, ok := execution.coordinator.GetByID(kubernetesSource, string(key.UID)); ok {
		t.Fatal("one-shot GET registered an object")
	}

	if err := execution.tracker.TrackObject(ctx, key); err != nil {
		t.Fatal(err)
	}
	eventually(t, ctx, func() bool {
		_, ok := execution.coordinator.GetByID(kubernetesSource, string(key.UID))
		return ok
	})
	api.Publish(t, watch.Deleted, pv)
	eventually(t, ctx, func() bool {
		record, ok := execution.coordinator.GetByID(kubernetesSource, string(key.UID))
		return ok && record.DeleteObserved
	})
	api.CheckScopedRequests(t)
}

func TestTrackerRuleBeforeStart(t *testing.T) {
	kind := corev1.SchemeGroupVersion.WithKind("ConfigMap")
	api := NewTrackerTestAPI(t, kind)
	c := newCoordinator(t.Context(), New("attempt"))
	defer c.Close()
	tracker := newK8sTracker(c)
	session, err := api.NewTracker(t).NewSession(c.ctx, tracker)
	if err != nil {
		t.Fatal(err)
	}
	tracker.session, c.session = session, session
	configMap := fixtureObject(kind, "a")
	if err := tracker.TrackRule(t.Context(), K8sRule{Namespace: configMap.GetNamespace(), GVKs: []schema.GroupVersionKind{kind}}); err != nil {
		t.Fatal(err)
	}
	api.Publish(t, watch.Added, configMap)
	c.call(func(_ *executionState) {
		c.objects = tracker.objects
		c.events, err = tracker.Start(c.ctx)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-tracker.started; err != nil {
		t.Fatal(err)
	}
	record, ok := c.GetByID(kubernetesSource, string(configMap.GetUID()))
	if !ok || !record.PresentBeforeExecution {
		t.Fatalf("registered rule missed its baseline object: %+v", record)
	}
	api.CheckScopedRequests(t)
}

func TestTrackerRuleAfterStart(t *testing.T) {
	kind := corev1.SchemeGroupVersion.WithKind("ConfigMap")
	api := NewTrackerTestAPI(t, namespaceKind, kind)
	execution := api.NewTracker(t).StartAttempt(t, "attempt", "work")
	configMap := fixtureObject(kind, "a")
	configMap.SetNamespace("additional")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := execution.tracker.TrackRule(ctx, K8sRule{Namespace: "additional", GVKs: []schema.GroupVersionKind{kind}}); err != nil {
		t.Fatal(err)
	}
	api.Publish(t, watch.Added, configMap)
	eventually(t, ctx, func() bool {
		_, ok := execution.coordinator.GetByID(kubernetesSource, string(configMap.GetUID()))
		return ok
	})
	api.CheckScopedRequests(t)
}

func TestNamedLookupGapClearsAfterConfirmedAbsence(t *testing.T) {
	api := NewTrackerTestAPI(t, namespaceKind)
	api.FailNamedGet(namespaceKind, "work")
	tracker, err := NewTracker(api.Kubeconfig())
	if err != nil {
		t.Fatal(err)
	}
	tracker.collections = api.collections
	execution, err := BeginExecution(t.Context(), tracker, "attempt", []string{"work"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer execution.Close()
	before := execution.Done()
	if before.Done || len(before.Inventory.Gaps) != 1 || !strings.Contains(before.Inventory.Gaps[0], "fixture lookup denied") {
		t.Fatalf("cleanup after failed lookup: %+v", before)
	}
	api.mu.Lock()
	delete(api.failedGets[namespaceKind], "work")
	api.mu.Unlock()
	refreshSession(t.Context(), execution.coordinator.session)
	after := execution.Done()
	if !after.Done || len(after.Inventory.Gaps) != 0 || len(after.Inventory.History) != 0 {
		t.Fatalf("cleanup after confirmed absence: %+v", after)
	}
}

func TestCoverageGapPreventsCleanCompletion(t *testing.T) {
	ledger := New("attempt-1")
	ledger.RecordGap(kubernetesKind(claimKind), "watch history expired", nil)
	execution := testExecution(t, ledger)
	status := execution.Done()
	if status.Done || len(status.Inventory.Gaps) != 1 {
		t.Fatalf("completion with coverage gap: %+v", status)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	inventory, err := execution.WaitForDeletion(ctx)
	if !errors.Is(err, context.DeadlineExceeded) || len(inventory.Gaps) != 1 {
		t.Fatalf("waiting with coverage gap: %+v, %v", inventory, err)
	}
}

func TestTrackerWithoutDiscoveryOnlyTracksDirectResources(t *testing.T) {
	api := NewTrackerTestAPI(t, namespaceKind, claimKind, volumeKind)
	tracker, err := NewTracker(api.Kubeconfig())
	if err != nil {
		t.Fatal(err)
	}
	tracker.collections = api.collections
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	execution, err := BeginExecution(ctx, tracker, "attempt-1", []string{"namespace-a"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer execution.Close()
	ns := fixtureObject(namespaceKind, "a")
	claim := fixtureObject(claimKind, "a")
	pv := fixtureObject(volumeKind, "a").(*corev1.PersistentVolume)
	api.Publish(t, watch.Added, pv)
	api.Publish(t, watch.Added, ns)
	api.Publish(t, watch.Added, claim)
	eventually(t, ctx, func() bool {
		return slices.Equal(uids(refreshInventory(ctx, execution).Survivors), []string{"Namespace-a", "PersistentVolumeClaim-a"})
	})
	api.Publish(t, watch.Deleted, claim)
	api.Publish(t, watch.Deleted, ns)
	result, err := execution.WaitForDeletion(ctx)
	if err != nil || len(result.History) != 2 {
		t.Fatalf("direct tracking: %+v, err=%v", result, err)
	}
	api.CheckScopedRequests(t, pv.UID)
}

func TestWorkloadCollectionScopes(t *testing.T) {
	clusterScoped := map[schema.GroupVersionKind]bool{
		namespaceKind:  true,
		volumeKind:     true,
		attachmentKind: true,
		classKind:      true,
		profileKind:    true,
		contentKind:    true,
	}
	seen := make(map[schema.GroupVersionKind]bool)
	for _, collection := range WorkloadCollections() {
		if seen[collection.Kind] {
			t.Errorf("duplicate collection: %s", collection.Kind)
		}
		seen[collection.Kind] = true
		if collection.Namespaced == clusterScoped[collection.Kind] {
			t.Errorf("incorrect namespace scope for %s", collection.Kind)
		}
	}
	for kind := range clusterScoped {
		if !seen[kind] {
			t.Errorf("missing cluster-scoped collection: %s", kind)
		}
	}
}
