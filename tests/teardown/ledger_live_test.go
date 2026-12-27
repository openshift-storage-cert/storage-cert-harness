//go:build teardown_e2e

package teardown_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/korrel8r"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

type ledgerSample struct {
	At      time.Time               `json:"at"`
	Cluster []ref                   `json:"cluster"`
	Ledger  []core.Item[k8s.K8sKey] `json:"ledger"`
	Gaps    []string                `json:"gaps,omitempty"`
	Error   string                  `json:"error,omitempty"`
}

var namespaceResources = []schema.GroupVersionResource{
	{Version: "v1", Resource: "pods"}, {Version: "v1", Resource: "persistentvolumeclaims"},
	{Version: "v1", Resource: "configmaps"}, {Version: "v1", Resource: "secrets"},
	{Version: "v1", Resource: "serviceaccounts"},
	{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"},
	{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"},
	{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstancemigrations"},
	{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"},
	{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datasources"},
	{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "volumeimportsources"},
	{Group: "snapshot.kubevirt.io", Version: "v1beta1", Resource: "virtualmachinesnapshots"},
	{Group: "snapshot.kubevirt.io", Version: "v1beta1", Resource: "virtualmachinesnapshotcontents"},
	{Group: "snapshot.storage.k8s.io", Version: "v1", Resource: "volumesnapshots"},
	{Group: "apps", Version: "v1", Resource: "controllerrevisions"},
	{Group: "policy", Version: "v1", Resource: "poddisruptionbudgets"},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"},
}

func sampleLedger(ctx context.Context, d direct, ns ref, related []ref, execution *k8s.ExecutionInventory) ledgerSample {
	sample := ledgerSample{At: time.Now().UTC()}
	namespace, namespaceErr := d.get(ctx, ns)
	if namespaceErr != nil && !apierrors.IsNotFound(namespaceErr) {
		sample.Error = fmt.Sprintf("get namespace %s: %v", ns.Name, namespaceErr)
		return sample
	}
	namespacePresent := namespaceErr == nil && namespace.GetUID() == ns.UID
	for _, resource := range namespaceResources {
		if !namespacePresent {
			break
		}
		items, err := d.client.Resource(resource).Namespace(ns.Name).List(ctx, metav1.ListOptions{})
		if apierrors.IsNotFound(err) {
			current, currentErr := d.get(ctx, ns)
			if apierrors.IsNotFound(currentErr) || (currentErr == nil && current.GetUID() != ns.UID) {
				break
			}
		}
		if err != nil {
			sample.Error = fmt.Sprintf("list %s: %v", resource, err)
			return sample
		}
		for i := range items.Items {
			sample.Cluster = append(sample.Cluster, identity(&items.Items[i]))
		}
	}
	for _, item := range append([]ref{ns}, related...) {
		object, err := d.get(ctx, item)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			sample.Error = fmt.Sprintf("get %s %s: %v", item.Kind, item.Name, err)
			return sample
		}
		if object.GetUID() == item.UID {
			sample.Cluster = append(sample.Cluster, identity(object))
		}
	}
	snapshot := execution.Inventory()
	for _, record := range snapshot.History {
		sample.Ledger = append(sample.Ledger, record.Item)
	}
	sample.Gaps = snapshot.Gaps
	return sample
}

func TestLedgerPVChain(t *testing.T) {
	d := newDirect(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	defer cancel()
	cfg := must(kube.Config(kc))
	service := must(korrel8r.Provision(ctx, cfg))
	t.Cleanup(func() {
		if err := service.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	tracker := k8s.NewTracker(d.client, k8s.RESTMapper(), service.Projector(), kube.ExecutionLabel)
	id := uuid.NewString()
	name := testNamespace()
	execution := must(k8s.BeginExecution(ctx, tracker, id, []string{name}, service, ""))
	t.Cleanup(execution.Close)
	ns := d.ns(t, name, id)
	d.byKind["ConfigMap"] = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	d.byKind["Secret"] = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	var mu sync.Mutex
	var samples []ledgerSample
	var related []ref
	observeCtx, stopObserving := context.WithCancel(ctx)
	observerDone := make(chan struct{})
	go func() {
		defer close(observerDone)
		for observeCtx.Err() == nil {
			mu.Lock()
			currentRelated := append([]ref(nil), related...)
			mu.Unlock()
			sample := sampleLedger(observeCtx, d, ns, currentRelated, execution)
			mu.Lock()
			samples = append(samples, sample)
			mu.Unlock()
			select {
			case <-observeCtx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
	}()
	t.Cleanup(func() {
		stopObserving()
		<-observerDone
		if output := os.Getenv("TRACKER_TEST_OUTPUT"); output != "" {
			if err := os.MkdirAll(output, 0700); err != nil {
				t.Error(err)
				return
			}
			data, err := json.MarshalIndent(samples, "", "  ")
			if err != nil {
				t.Error(err)
				return
			}
			if err := os.WriteFile(filepath.Join(output, "ledger-samples-"+id+".json"), data, 0600); err != nil {
				t.Error(err)
			}
		}
	})
	configMap := identity(d.create(ctx, "ConfigMap", name, "ledger-config", "", nil))
	secret := identity(d.create(ctx, "Secret", name, "ledger-secret", "", nil))
	claim, pv := d.disk(t, ns)
	pod := mount(t, d, ns, claim)
	attachments := must(d.resource("VolumeAttachment", "").List(ctx, metav1.ListOptions{}))
	mu.Lock()
	related = append(related, pv)
	for i := range attachments.Items {
		volume, _, _ := unstructured.NestedString(attachments.Items[i].Object, "spec", "source", "persistentVolumeName")
		if volume == pv.Name {
			related = append(related, identity(&attachments.Items[i]))
		}
	}
	relatedCount := len(related)
	mu.Unlock()
	if relatedCount < 2 {
		t.Fatal("no VolumeAttachment found for the mounted PV")
	}
	required := []ref{ns, configMap, secret, claim, pod}
	required = append(required, related...)
	until(t, "all observed resources recorded in ledger", 3*time.Minute, func() bool {
		mu.Lock()
		defer mu.Unlock()
		if len(samples) == 0 {
			return false
		}
		latest := samples[len(samples)-1]
		if latest.Error != "" {
			t.Log(latest.Error)
			return false
		}
		seen := make(map[types.UID]bool)
		for _, item := range latest.Ledger {
			seen[item.Key.UID] = true
		}
		for _, item := range append(required, latest.Cluster...) {
			if !seen[item.UID] {
				return false
			}
		}
		return true
	})
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := d.patchHold(cleanup, pv, false); err != nil {
			t.Error(err)
		}
	})
	check(d.patchHold(ctx, pv, true))
	check(d.remove(ctx, ns))
	until(t, "namespace removed and PV terminating", 3*time.Minute, func() bool {
		if !d.gone(ctx, ns) {
			return false
		}
		object, err := d.get(ctx, pv)
		return err == nil && object.GetUID() == pv.UID && object.GetDeletionTimestamp() != nil
	})
	wait, stop := context.WithTimeout(ctx, 10*time.Second)
	blocked, err := execution.WaitClean(wait)
	stop()
	if err == nil {
		t.Fatal("ledger reported clean while the PV was held")
	}
	found := false
	for _, resource := range blocked.NotDeleted {
		if resource.UID == string(pv.UID) {
			found = true
		}
	}
	if !found {
		t.Fatalf("held PV missing from ledger: %+v", blocked)
	}
	check(d.patchHold(ctx, pv, false))
	wait, stop = context.WithTimeout(ctx, 3*time.Minute)
	final, err := execution.WaitClean(wait)
	stop()
	if err != nil || len(final.Gaps) != 0 {
		t.Fatalf("cleanup did not settle: %+v %v", final, err)
	}
	states := make(map[types.UID]core.State)
	for _, record := range execution.Inventory().History {
		states[record.Item.Key.UID] = record.Item.State
	}
	for _, item := range required {
		if state, ok := states[item.UID]; !ok || state != core.StateDeleted {
			t.Errorf("ledger did not retain deleted %s %s (%s)", item.Kind, item.Name, item.UID)
		}
		if !d.gone(ctx, item) {
			t.Errorf("resource still exists: %+v", item)
		}
	}
	t.Logf("verified %d namespace and related identities; held PV %s blocked cleanup", len(required), pv.UID)
}
