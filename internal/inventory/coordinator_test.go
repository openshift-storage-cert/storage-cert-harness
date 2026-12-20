package k8s

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func TestCoordinatorWaitsForFirstAttachmentLookup(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		name := "work"
		if strings.HasSuffix(req.URL.Path, "/csi-a") {
			name = "csi-a"
			once.Do(func() { close(started) })
			select {
			case <-release:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		return &http.Response{Header: http.Header{"Content-Type": []string{"application/json"}}, StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(`{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"NotFound","details":{"name":"` + name + `"},"code":404}`))}, nil
	})
	client, err := dynamic.NewForConfig(&rest.Config{Host: "https://kubernetes.invalid", Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	tracker := &Tracker{client: client, collections: []Collection{{Kind: namespaceKind, Resource: "namespaces"}, {Kind: attachmentKind, Resource: "volumeattachments"}}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	e, err := BeginExecution(ctx, tracker, "attempt-1", []string{"work"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	pv := fixtureObject(volumeKind, "a")
	pv.SetLabels(map[string]string{ExecutionLabel: "attempt-1"})
	observeFixture(t, e, pv, watch.Added)
	binding := AttachmentBinding{Volume: fixtureRef(pv), Driver: "driver", Node: "worker"}
	followup, err := binding.Followup("csi-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.RecordDiscovery(ctx, DiscoveryResult{Followups: []DiscoveryFollowup{followup}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("lookup never started")
	}
	observeFixture(t, e, pv, watch.Deleted)
	if status := e.Done(); status.Done || len(status.Inventory.PendingDeletion()) != 0 {
		t.Fatalf("expected only the outstanding lookup: %+v", status)
	}
	deadline, stop := context.WithTimeout(ctx, 30*time.Millisecond)
	defer stop()
	inv, err := e.WaitForDeletion(deadline)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(strings.Join(inv.Gaps, " "), "csi-a") {
		t.Fatalf("expected pending attachment at timeout: %+v, %v", inv, err)
	}
	close(release)
	inv, err = e.WaitForDeletion(ctx)
	if err != nil || len(inv.Gaps) != 0 || len(inv.History) != 1 {
		t.Fatalf("expected completion after NotFound: %+v, %v", inv, err)
	}
}

func observeFixture(t *testing.T, e *ExecutionInventory, obj apiObject, event watch.EventType) {
	t.Helper()
	item, err := observeObject(obj.GetObjectKind().GroupVersionKind(), obj)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.fixtureTracker().Observe(event, item, false, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestCoordinatorKeepsVerifiedBranchWhenSecondClaimIsLate(t *testing.T) {
	e := testExecution(t, New("attempt-1"))
	a, b := fixtureObject(claimKind, "a"), fixtureObject(claimKind, "b")
	b.SetNamespace(a.GetNamespace())
	pod := &corev1.Pod{}
	pod.SetGroupVersionKind(podKind)
	pod.Name, pod.Namespace, pod.UID = "app", a.GetNamespace(), "pod"
	for _, claim := range []apiObject{a, b} {
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim.GetName()}}})
	}
	for _, obj := range []apiObject{fixtureObject(namespaceKind, "a"), a, pod} {
		observeFixture(t, e, obj, watch.Added)
	}
	va, vb := fixtureRef(fixtureObject(volumeKind, "a")), fixtureRef(fixtureObject(volumeKind, "b"))
	result := DiscoveryResult{Resources: []core.Resource{va, vb}, Relationships: []DiscoveredRelationship{
		{From: fixtureRef(pod), To: fixtureRef(a), Kind: "uses", Consumption: true},
		{From: fixtureRef(pod), To: fixtureRef(b), Kind: "uses", Consumption: true},
		{From: va, To: fixtureRef(a), Attribution: true},
		{From: vb, To: fixtureRef(b), Attribution: true},
	}}
	var tracked []string
	discovery := discoveryFunc(func(context.Context, core.Resource) (DiscoveryResult, error) { return result, nil })
	orchestrator := testOrchestrator(e, discovery, func(r core.Resource) { tracked = append(tracked, r.UID) })
	if err := orchestrator.Spread(t.Context(), k8sKey(fixtureRef(pod))); err == nil || !slices.Equal(tracked, []string{va.UID}) {
		t.Fatalf("tracked=%v, err=%v", tracked, err)
	}
	before := uids(e.Inventory().History)
	if !slices.Contains(before, va.UID) || slices.Contains(before, vb.UID) {
		t.Fatalf("unverified branch in history %v", before)
	}
	observeFixture(t, e, b, watch.Added)
	tracked = nil
	if err := orchestrator.Spread(t.Context(), k8sKey(fixtureRef(pod))); err != nil || !slices.Equal(tracked, []string{va.UID, vb.UID}) {
		t.Fatalf("retry tracked=%v, err=%v", tracked, err)
	}
	observeFixture(t, e, pod, watch.Deleted)
	for _, record := range e.Inventory().History {
		if record.UID != string(pod.UID) {
			continue
		}
		if !record.DeleteObserved || len(record.Consumes) != 2 || record.Consumes[0].UID == record.Consumes[1].UID {
			t.Fatalf("expected one entry per PVC: %+v", record)
		}
		return
	}
	t.Fatal("pod missing from history")
}

func TestCoordinatorConcurrentClosePreservesFinalInventory(t *testing.T) {
	e := testExecution(t, New("attempt-1"))
	pv := fixtureObject(volumeKind, "a")
	pv.SetLabels(map[string]string{ExecutionLabel: "attempt-1"})
	observeFixture(t, e, pv, watch.Added)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var readers sync.WaitGroup
	start := make(chan struct{})
	for range 80 {
		readers.Go(func() {
			<-start
			if status := e.Done(); status.Done || len(status.Inventory.Survivors) != 1 {
				t.Errorf("unexpected inventory during close: %+v", status)
			}
			inv, err := e.WaitForDeletion(ctx)
			if !errors.Is(err, context.Canceled) || len(inv.Survivors) != 1 {
				t.Errorf("wait after close: %+v, %v", inv, err)
			}
		})
	}
	close(start)
	e.Close()
	readers.Wait()
	if inv := e.Inventory(); len(inv.Survivors) != 1 || inv.Survivors[0].UID != string(pv.GetUID()) {
		t.Fatalf("final inventory: %+v", inv)
	}
}

func TestCoordinatorRepeatedLookupDoesNotReopenInitialCheck(t *testing.T) {
	e := testExecution(t, New("attempt-1"))
	request := lookup{kind: classKind, name: "class", verify: executionVerifier{}}
	var key TrackedLookup
	register := func(s *executionState) { key = s.register(request) }
	e.coordinator.call(register)
	if e.Done().Done {
		t.Fatal("completed before first check")
	}
	unrelated := key
	unrelated.Token++
	e.coordinator.call(func(s *executionState) { s.coverage(coverageEvent(lookupScope(unrelated), nil)) })
	if e.Done().Done {
		t.Fatal("an unrelated lookup completed the initial check")
	}
	e.coordinator.call(func(s *executionState) { s.coverage(coverageEvent(lookupScope(key), nil)) })
	e.coordinator.call(register)
	if !e.Done().Done {
		t.Fatal("duplicate request reopened a completed initial check")
	}
}

func TestFirstMissingDiscoveredPVRevisitsPod(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := testExecution(t, New("attempt-1"))
		c := e.coordinator
		ns, claim := fixtureObject(namespaceKind, "a"), fixtureObject(claimKind, "a")
		pv := fixtureRef(fixtureObject(volumeKind, "a"))
		pod := &corev1.Pod{}
		pod.SetGroupVersionKind(podKind)
		pod.Name, pod.Namespace, pod.UID = "app", ns.GetName(), "pod"
		pod.Spec.Volumes = []corev1.Volume{{VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim.GetName()},
		}}}

		var calls int
		discovery := discoveryFunc(func(_ context.Context, resource core.Resource) (DiscoveryResult, error) {
			if resource.UID == string(pod.UID) {
				calls++
			}
			return DiscoveryResult{}, nil
		})
		c.call(func(s *executionState) {
			e.startDiscovery(s, testOrchestrator(e, discovery, nil).Spread, func(history, changed []Record) []DiscoveryRequest {
				return kubernetesDiscoveryRequests(history, changed, nil)
			})
		})
		for _, obj := range []apiObject{ns, claim, pod} {
			observeFixture(t, e, obj, watch.Added)
		}
		_, err := e.RecordDiscovery(t.Context(), DiscoveryResult{
			Resources:     []core.Resource{pv},
			Relationships: []DiscoveredRelationship{{From: pv, To: fixtureRef(claim), Attribution: true}},
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, obj := range []apiObject{pod, claim, ns} {
			observeFixture(t, e, obj, watch.Deleted)
		}
		tick := func(want int) {
			t.Helper()
			time.Sleep(time.Second)
			synctest.Wait()
			if calls != want {
				t.Fatalf("Pod discovery calls = %d, want %d", calls, want)
			}
		}
		tick(1)
		if err := missingForTest(c, pv, time.Now()); err != nil {
			t.Fatal(err)
		}
		if e.Done().Done {
			t.Fatal("cleanup completed before revisiting the Pod after the first PV GET returned NotFound")
		}
		tick(2)
		if err := missingForTest(c, pv, time.Now()); err != nil {
			t.Fatal(err)
		}
		if !e.Done().Done {
			t.Fatal("a repeated NotFound reopened discovery")
		}
		tick(2)
	})
}
