package inventory

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/utils/ptr"
)

func TestLiveTrackerSkipsLabeledPodDuringCleanup(t *testing.T) {
	kubeconfig := os.Getenv("TRACKER_TEST_KUBECONFIG")
	if kubeconfig == "" {
		t.Skip("set TRACKER_TEST_KUBECONFIG")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	tracker, err := NewTracker(kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	tracker.collections = slices.DeleteFunc(tracker.collections, func(collection Collection) bool {
		return collection.Kind != namespaceKind && collection.Kind != podKind && collection.Kind != claimKind
	})
	create := func(client dynamic.ResourceInterface, object runtime.Object) *unstructured.Unstructured {
		t.Helper()
		raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(object)
		if err != nil {
			t.Fatal(err)
		}
		created, err := client.Create(ctx, &unstructured.Unstructured{Object: raw}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return created
	}

	name := fmt.Sprintf("cleanup-skip-wait-%d", time.Now().UnixNano())
	namespaces := tracker.client.Resource(corev1.SchemeGroupVersion.WithResource("namespaces"))
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	namespace.SetGroupVersionKind(namespaceKind)
	namespaceUID := create(namespaces, namespace).GetUID()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		err := namespaces.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &namespaceUID}})
		if err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete test namespace: %v", err)
			return
		}
		err = wait.PollUntilContextCancel(ctx, 250*time.Millisecond, true, func(ctx context.Context) (bool, error) {
			_, err := namespaces.Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		})
		if err != nil {
			t.Errorf("wait for test namespace deletion: %v", err)
		}
	})
	execution, err := BeginExecution(ctx, tracker, name, []string{name}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer execution.Close()

	pods := tracker.client.Resource(corev1.SchemeGroupVersion.WithResource("pods")).Namespace(name)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "shared-helper", Namespace: name,
			Labels: map[string]string{ExecutionLabel: name, kube.SkipCleanupWaitLabel: "true"},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "pause", Image: "registry.k8s.io/pause:3.10"}},
		},
	}
	pod.SetGroupVersionKind(podKind)
	podUID := create(pods, pod).GetUID()

	claims := tracker.client.Resource(corev1.SchemeGroupVersion.WithResource("persistentvolumeclaims")).Namespace(name)
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "required-claim", Namespace: name, Labels: map[string]string{ExecutionLabel: name}},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: ptr.To(""),
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Mi")}},
		},
	}
	claim.SetGroupVersionKind(claimKind)
	claimUID := create(claims, claim).GetUID()

	eventually(t, ctx, func() bool {
		inventory := execution.Inventory()
		return len(inventory.Survivors) == 2 &&
			slices.Equal(uids(inventory.PendingDeletion()), []string{string(claimUID)})
	})
	err = wait.PollUntilContextCancel(ctx, 250*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		current, err := pods.Get(ctx, pod.Name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		phase, _, err := unstructured.NestedString(current.Object, "status", "phase")
		return phase == string(corev1.PodRunning), err
	})
	if err != nil {
		t.Fatalf("wait for helper Pod to run: %v", err)
	}

	blocked, stopBlocked := context.WithTimeout(ctx, time.Second)
	before, err := execution.WaitForDeletion(blocked)
	stopBlocked()
	if err != context.DeadlineExceeded || !slices.Equal(uids(before.PendingDeletion()), []string{string(claimUID)}) {
		t.Fatalf("cleanup should block on claim %s: pending=%v error=%v", claimUID, uids(before.PendingDeletion()), err)
	}
	t.Logf("cleanup blocked on PVC %s/%s while Pod %s remained running", name, claim.Name, pod.Name)

	if err := claims.Delete(ctx, claim.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &claimUID}}); err != nil {
		t.Fatal(err)
	}
	inventory, err := execution.WaitForDeletion(ctx)
	if err != nil || len(inventory.History) != 2 || !slices.Equal(uids(inventory.Survivors), []string{string(podUID)}) ||
		len(inventory.PendingDeletion()) != 0 || len(inventory.Gaps) != 0 {
		t.Fatalf("cleanup result: %+v, error=%v", inventory, err)
	}
	actual, err := pods.Get(ctx, pod.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read surviving Pod: %v", err)
	}
	phase, _, err := unstructured.NestedString(actual.Object, "status", "phase")
	if err != nil || actual.GetUID() != podUID || phase != string(corev1.PodRunning) {
		t.Fatalf("surviving Pod UID=%s phase=%s error=%v", actual.GetUID(), phase, err)
	}
	if _, err := claims.Get(ctx, claim.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected deleted claim to be absent from Kubernetes, got %v", err)
	}
	var report strings.Builder
	if err := inventory.WriteReport(&report); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(report.String(), string(podUID)+"\tpresent\tcleanup=skip-wait") ||
		!strings.Contains(report.String(), string(claimUID)+"\tdeleted") {
		t.Fatalf("unexpected report:\n%s", report.String())
	}
	t.Logf("cleanup completed while Pod %s/%s still reported Running:\n%s", name, pod.Name, report.String())
}
