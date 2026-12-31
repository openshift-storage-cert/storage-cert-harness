package k8s_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/config"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/discovery"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/orchestrator"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/registry"
	_ "github.com/openshift-storage-cert/storage-cert-harness/internal/tools/example"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
)

type provisionFunc func(context.Context, *core.RunCtx, *core.Bag, []core.TestRequirement) error

func (f provisionFunc) Provision(ctx context.Context, run *core.RunCtx, bag *core.Bag, trs []core.TestRequirement) error {
	return f(ctx, run, bag, trs)
}

type teardownFunc func(context.Context, *core.RunCtx, *core.Bag) error

func (f teardownFunc) Teardown(ctx context.Context, run *core.RunCtx, bag *core.Bag) error {
	return f(ctx, run, bag)
}

func waitForInventory(ctx context.Context, execution *k8s.ExecutionInventory, ready func(k8s.Inventory) bool) (k8s.Inventory, error) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		inventory := execution.Inventory()
		if ready(inventory) {
			return inventory, nil
		}
		select {
		case <-ctx.Done():
			return inventory, ctx.Err()
		case <-ticker.C:
		}
	}
}

func TestWatchCollectionUsesExecutionOwnership(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	gate := make(chan struct{})
	close(gate)
	api := newKubeFixture(t, gate)
	const namespace, id, toolLabel = "shared", "attempt", "kube-burner.io/uuid"
	session, err := openFixtureCluster(t, api).BeginExecution(ctx, id, []string{namespace}, toolLabel)
	if err != nil {
		t.Fatal(err)
	}
	execution := session.(*k8s.ExecutionInventory)
	defer execution.Close()

	const external = "external"
	harness := kubeObject("PersistentVolumeClaim", external, "harness", "harness-uid", nil)
	harness.SetLabels(map[string]string{kube.ExecutionLabel: id})
	tool := kubeObject("PersistentVolumeClaim", external, "tool", "tool-uid", nil)
	tool.SetLabels(map[string]string{toolLabel: id})
	unrelated := kubeObject("PersistentVolumeClaim", external, "unrelated", "unrelated-uid", nil)
	for _, item := range []*unstructured.Unstructured{harness, tool, unrelated} {
		api.publish(watch.Added, item)
	}
	if err := execution.WatchCollection(core.Resource{
		Source: "kubernetes", APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: external,
	}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := waitForInventory(ctx, execution, func(inventory k8s.Inventory) bool {
		return len(inventory.History) >= 2
	})
	if err != nil {
		t.Fatal(err)
	}
	var pending []string
	for _, record := range snapshot.Survivors {
		if !record.SkipCleanupWait {
			pending = append(pending, record.Item.Key.Name)
		}
	}
	if !slices.Equal(pending, []string{"harness", "tool"}) {
		t.Fatalf("pending deletion = %v, want both labeled PVCs", pending)
	}

	api.publish(watch.Deleted, harness)
	api.publish(watch.Deleted, tool)
	if snapshot, err := execution.WaitClean(ctx); err != nil || len(snapshot.Gaps) != 0 {
		t.Fatalf("unrelated PVC blocked cleanup: %+v, %v", snapshot, err)
	}
}

func TestHarnessCleanupUsesTypedDiscovery(t *testing.T) {
	t.Run("complete coverage", func(t *testing.T) { t.Parallel(); testHarnessCleanup(t, false) })
	t.Run("unverified coverage", func(t *testing.T) { t.Parallel(); testHarnessCleanup(t, true) })
}

func testHarnessCleanup(t *testing.T, forbidDiscovery bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	watchGate := make(chan struct{})
	api := newKubeFixture(t, watchGate)
	api.missingSnapshot = true
	api.forbidAppsDiscovery = forbidDiscovery
	work := t.TempDir()
	api.pvRead = make(chan struct{}, 1)
	attachmentName := "custom-attachment"
	var fixture struct {
		ns, claim, pv, pod, workload, attachment *unstructured.Unstructured
	}
	tool, ok := registry.Get("example")
	if !ok {
		t.Fatal("example tool not registered")
	}
	tool.Name = "typed-cleanup-" + uuid.NewString()
	tool.Provides = nil
	tool.LiveCluster = func(core.TestRequirement) (string, bool) { return api.config, true }
	tool.WorkloadNamespaces = func(_ core.TestRequirement, id string) ([]string, error) {
		namespace := "run-" + id
		baseline := kubeObject("Pod", namespace, "baseline", "baseline-uid", nil)
		baseline.SetUID(types.UID("baseline-" + id))
		baseline.SetCreationTimestamp(metav1.NewTime(time.Now().Add(-time.Hour)))
		baseline.SetLabels(map[string]string{kube.ExecutionLabel: id})
		api.publish(watch.Added, baseline)
		return []string{namespace}, nil
	}
	attempts := make(chan string, 2)
	first := make(chan string, 1)
	tool.Provisioner = provisionFunc(func(ctx context.Context, run *core.RunCtx, _ *core.Bag, trs []core.TestRequirement) error {
		if opened, _, _, _ := api.requestStats(); opened == 0 || api.watchOpen.Load() < 10 {
			t.Error("tool started before the shared watches opened")
		}
		attempts <- trs[0].ID
		if trs[0].ID != "EX-006" {
			return nil
		}
		namespace := "run-" + run.ExecutionID
		fixture.ns = kubeObject("Namespace", "", namespace, "ns-uid", nil)
		fixture.ns.SetLabels(map[string]string{kube.ExecutionLabel: run.ExecutionID})
		fixture.claim = kubeObject("PersistentVolumeClaim", namespace, "data", "claim-uid", map[string]any{"volumeName": "disk"})
		fixture.pv = kubeObject("PersistentVolume", "", "disk", "pv-uid", map[string]any{
			"claimRef": map[string]any{"namespace": namespace, "name": "data", "uid": "claim-uid"},
			"csi":      map[string]any{"driver": "storage.example", "volumeHandle": "handle-a"},
		})
		fixture.pod = kubeObject("Pod", namespace, "shared", "shared-uid", nil)
		fixture.pod.SetLabels(map[string]string{"storage-cert.openshift.io/skip-cleanup-wait": "true"})
		fixture.workload = kubeObject("Pod", namespace, "worker", "worker-uid", map[string]any{
			"nodeName": "node-a", "volumes": []any{map[string]any{"persistentVolumeClaim": map[string]any{"claimName": "data"}}},
		})
		fixture.attachment = kubeObject("VolumeAttachment", "", attachmentName, "attachment-uid", map[string]any{
			"nodeName": "node-a", "attacher": "storage.example", "source": map[string]any{"persistentVolumeName": "disk"},
		})
		fixture.attachment.SetAPIVersion("storage.k8s.io/v1")
		for _, item := range []*unstructured.Unstructured{fixture.ns, fixture.claim, fixture.pv, fixture.pod, fixture.workload, fixture.attachment} {
			api.publish(watch.Added, item)
		}
		first <- run.ExecutionID
		execution, ok := run.Resources.(*k8s.ExecutionInventory)
		if !ok {
			return fmt.Errorf("fixture workload has no live execution inventory")
		}
		if _, err := waitForInventory(ctx, execution, func(inventory k8s.Inventory) bool {
			return slices.ContainsFunc(inventory.Survivors, func(record k8s.Record) bool {
				return record.Item.Key.UID == fixture.attachment.GetUID()
			})
		}); err != nil {
			return err
		}
		// Teardown deletes the worker immediately; its spec is fetched lazily, so wait
		// for the stored relationship or post-deletion discovery races the first pass.
		_, err := waitForInventory(ctx, execution, func(k8s.Inventory) bool {
			evidence, found := execution.Evidence(k8s.K8sKey{
				GVK:       schema.GroupVersionKind{Version: "v1", Kind: "Pod"},
				Namespace: namespace, Name: fixture.workload.GetName(), UID: types.UID(fixture.workload.GetUID()),
			})
			return found && evidence.Relationship != nil
		})
		return err
	})
	teardownStarted := make(chan *k8s.ExecutionInventory, 1)
	tool.Teardown = teardownFunc(func(_ context.Context, run *core.RunCtx, _ *core.Bag) error {
		if fixture.ns == nil || fixture.ns.GetName() != "run-"+run.ExecutionID {
			return nil
		}
		api.publish(watch.Deleted, fixture.workload)
		api.publish(watch.Deleted, fixture.claim)
		api.publish(watch.Deleted, fixture.ns)
		api.publish(watch.Deleted, fixture.pv)
		teardownStarted <- run.Resources.(*k8s.ExecutionInventory)
		return nil
	})
	registry.Register(tool)
	offline := tool
	offline.Name += "-offline"
	offline.LiveCluster = nil
	offline.Teardown = nil
	liveWaiting := make(chan struct{})
	offlineStarted := make(chan struct{})
	offline.Provisioner = provisionFunc(func(ctx context.Context, run *core.RunCtx, _ *core.Bag, _ []core.TestRequirement) error {
		if run.Resources != nil {
			t.Error("offline tool received a cluster resource registrar")
		}
		select {
		case <-liveWaiting:
			close(offlineStarted)
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	registry.Register(offline)
	rc := &core.RunCtx{RunID: "typed-review", WorkDir: work, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	runner := orchestrator.Runner{OpenInventory: func(ctx context.Context, path string, logger *slog.Logger) (inventory.Cluster, error) {
		cfg, err := kube.Config(path)
		if err != nil {
			return nil, err
		}
		cfg.QPS = 100
		return k8s.OpenCluster(ctx, cfg, logger, discovery.Factory{})
	}}
	type result struct {
		report core.Report
		err    error
	}
	done := make(chan result, 1)
	go func() {
		report, err := runner.Run(ctx, config.Config{Concurrency: 2, Cleanup: config.Cleanup{Timeout: 35 * time.Second}}, []core.TestRequirement{
			{ID: "EX-006", AutomationTool: tool.Name, Params: map[string]any{"sample_value": 8}},
			{ID: "EX-001", AutomationTool: tool.Name},
			{ID: "EX-002", AutomationTool: offline.Name},
		}, core.Provenance{}, "2.0", rc)
		done <- result{report, err}
	}()

	select {
	case id := <-attempts:
		if id != "EX-006" {
			t.Fatalf("unexpected first attempt %s", id)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var id string
	select {
	case id = <-first:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	close(watchGate)

	var execution *k8s.ExecutionInventory
	select {
	case execution = <-teardownStarted:
	case <-ctx.Done():
		t.Fatal("fixture teardown did not run:", ctx.Err())
	}
	close(liveWaiting)
	select {
	case <-offlineStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("offline test did not start while the live test was waiting for cleanup")
	}
	terminating := fixture.attachment.DeepCopy()
	deletedAt := metav1.Now()
	terminating.SetDeletionTimestamp(&deletedAt)
	for _, finalizers := range [][]string{{"inventory.test/hold"}, nil} {
		terminating.SetFinalizers(finalizers)
		api.publish(watch.Modified, terminating)
		_, err := waitForInventory(ctx, execution, func(inventory k8s.Inventory) bool {
			var blocking []k8s.Record
			for _, record := range inventory.Survivors {
				if !record.SkipCleanupWait {
					blocking = append(blocking, record)
				}
			}
			return len(blocking) == 1 && blocking[0].Item.Key.UID == terminating.GetUID() &&
				blocking[0].Item.State == core.StateTerminating && slices.Equal(blocking[0].Item.Diagnostics, finalizers)
		})
		if err != nil {
			t.Fatalf("attachment did not become the only pending deletion (finalizers=%v): %v", finalizers, err)
		}
		wait, cancelWait := context.WithTimeout(ctx, 100*time.Millisecond)
		pending, err := execution.WaitClean(wait)
		cancelWait()
		if !errors.Is(err, context.DeadlineExceeded) || len(pending.NotDeleted) != 1 || pending.NotDeleted[0].UID != string(terminating.GetUID()) {
			t.Fatalf("terminating attachment did not block cleanup (finalizers=%v): %+v, %v", finalizers, pending, err)
		}
		select {
		case next := <-attempts:
			t.Fatalf("%s started while attachment %s was pending deletion (finalizers=%v)", next, terminating.GetUID(), finalizers)
		default:
		}
		t.Logf("attachment %s kept the next live execution blocked (finalizers=%v)", terminating.GetUID(), finalizers)
	}
	api.publish(watch.Deleted, terminating)

	select {
	case result := <-done:
		if result.err != nil || result.report.Status != core.RunStatusComplete {
			t.Fatalf("run failed: %s, %v, %+v", result.report.Status, result.err, result.report.Incidents)
		}
		wantStatus := core.CleanupStatusDeleted
		if forbidDiscovery {
			wantStatus = core.CleanupStatusUnverified
		}
		const gap = "mock API discovery forbidden"
		var found bool
		for _, cleanup := range result.report.Cleanup {
			if cleanup.TR == "EX-002" {
				t.Fatal("offline test produced a cluster cleanup result")
			}
			if cleanup.ExecutionID == id {
				found = true
				if cleanup.Status != wantStatus || len(cleanup.NotDeleted) != 0 {
					t.Fatalf("unexpected cleanup: %+v", cleanup)
				}
				if forbidDiscovery {
					if len(cleanup.Unknown) != 1 || !strings.Contains(cleanup.Unknown[0], "discover apps/v1:") || !strings.Contains(cleanup.Unknown[0], gap) {
						t.Fatalf("API discovery failure missing from report: %+v", cleanup)
					}
				} else if len(cleanup.Unknown) != 0 {
					t.Fatalf("unexpected cleanup gaps: %+v", cleanup.Unknown)
				}
				t.Logf("after observed deletion: cleanup=%s, gaps=%v", cleanup.Status, cleanup.Unknown)
				if len(cleanup.ExcludedFromWait) != 1 || cleanup.ExcludedFromWait[0].Resource.UID != "shared-uid" {
					t.Fatalf("unexpected exclusions: %+v", cleanup.ExcludedFromWait)
				}
			}
		}
		if !found {
			t.Fatalf("missing cleanup for %s: %+v", id, result.report.Cleanup)
		}
		warned := slices.ContainsFunc(result.report.Incidents, func(incident core.Incident) bool {
			return incident.TR == "EX-006" && incident.Type == "cleanup" && incident.Severity == "warning" &&
				!incident.BlocksCertification && strings.Contains(incident.Message, gap)
		})
		if warned != forbidDiscovery {
			t.Fatalf("expected coverage warning=%t, got %+v", forbidDiscovery, result.report.Incidents)
		}

		select {
		case next := <-attempts:
			if next != "EX-001" {
				t.Fatalf("unexpected second attempt %s", next)
			}
		default:
			t.Fatal("missing second attempt")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

type fixtureEvent struct {
	kind watch.EventType
	item *unstructured.Unstructured
}

type kubeFixture struct {
	mapper              meta.RESTMapper
	config              string
	watchGate           <-chan struct{}
	expirePVC           <-chan struct{}
	pvcWatchExpired     atomic.Bool
	missingSnapshot     bool
	forbidAppsDiscovery bool
	pvRead              chan struct{}
	getDelay            atomic.Int64

	mu      sync.Mutex
	items   map[types.UID]*unstructured.Unstructured
	events  []fixtureEvent
	changed chan struct{}

	// Request accounting for the scale baseline; atomics, no lock needed.
	reqList         atomic.Int64
	reqGet          atomic.Int64
	attachmentLists atomic.Int64
	reqWatch        atomic.Int64
	watchOpen       atomic.Int64
	watchPeak       atomic.Int64
}

func newKubeFixture(t *testing.T, watchGate <-chan struct{}) *kubeFixture {
	t.Helper()
	f := &kubeFixture{mapper: k8s.RESTMapper(), items: map[types.UID]*unstructured.Unstructured{}, changed: make(chan struct{}), watchGate: watchGate}
	server := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	f.config = filepath.Join(t.TempDir(), "kubeconfig")
	cfg := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: fixture\n  cluster: {server: %s}\ncontexts:\n- name: fixture\n  context: {cluster: fixture, user: fixture}\ncurrent-context: fixture\nusers:\n- name: fixture\n  user: {}\n", server.URL)
	if err := os.WriteFile(f.config, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	return f
}

func kubeObject(kind, namespace, name, uid string, spec map[string]any) *unstructured.Unstructured {
	object := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	object.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: kind})
	object.SetNamespace(namespace)
	object.SetName(name)
	object.SetUID(types.UID(uid))
	object.SetCreationTimestamp(metav1.Now())
	return object
}

func (f *kubeFixture) publish(kind watch.EventType, item *unstructured.Unstructured) {
	f.mu.Lock()
	defer f.mu.Unlock()
	item = item.DeepCopy()
	item.SetResourceVersion(strconv.Itoa(len(f.events) + 2))
	f.events = append(f.events, fixtureEvent{kind, item})
	if kind == watch.Deleted {
		delete(f.items, item.GetUID())
	} else {
		f.items[item.GetUID()] = item
	}
	close(f.changed)
	f.changed = make(chan struct{})
}

func (f *kubeFixture) requestStats() (list, get, watch, peak int64) {
	return f.reqList.Load(), f.reqGet.Load(), f.reqWatch.Load(), f.watchPeak.Load()
}

func (f *kubeFixture) serve(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) == 2 && parts[0] == "api" || len(parts) == 3 && parts[0] == "apis" {
		f.serveDiscovery(w, parts)
		return
	}
	var version schema.GroupVersion
	if parts[0] == "api" {
		version.Version, parts = parts[1], parts[2:]
	} else if len(parts) >= 4 && parts[0] == "apis" {
		version, parts = schema.GroupVersion{Group: parts[1], Version: parts[2]}, parts[3:]
	} else {
		http.NotFound(w, r)
		return
	}
	var namespace, name string
	if len(parts) > 2 && parts[0] == "namespaces" {
		namespace, parts = parts[1], parts[2:]
	}
	kind, err := f.mapper.KindFor(version.WithResource(parts[0]))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(parts) == 2 {
		name = parts[1]
	}
	if f.missingSnapshot && version.Group == "snapshot.kubevirt.io" && parts[0] == "virtualmachinesnapshots" {
		http.Error(w, "resource is unavailable", http.StatusNotFound)
		return
	}
	selector, err := fields.ParseSelector(r.URL.Query().Get("fieldSelector"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	labelSelector, err := labels.Parse(r.URL.Query().Get("labelSelector"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	matches := func(item *unstructured.Unstructured) bool {
		nsMatch := namespace == "" || item.GetNamespace() == namespace
		return item.GroupVersionKind() == kind && nsMatch &&
			(name == "" || item.GetName() == name) && selector.Matches(fields.Set{"metadata.name": item.GetName()}) &&
			labelSelector.Matches(labels.Set(item.GetLabels()))
	}
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Query().Get("watch") == "true" {
		f.reqWatch.Add(1)
		f.serveWatch(w, r, kind, matches, strings.Contains(r.Header.Get("Accept"), "as=PartialObjectMetadata"))
		return
	}
	if name != "" {
		f.reqGet.Add(1)
		if delay := f.getDelay.Load(); delay > 0 {
			time.Sleep(time.Duration(delay))
		}
	} else {
		f.reqList.Add(1)
		if kind.Kind == "VolumeAttachment" {
			f.attachmentLists.Add(1)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	items := []any{}
	for _, item := range f.items {
		if matches(item) {
			if name != "" {
				if f.pvRead != nil && kind.Kind == "PersistentVolume" && name == "disk" {
					select {
					case f.pvRead <- struct{}{}:
					default:
					}
				}
				_ = json.NewEncoder(w).Encode(item)
				return
			}
			items = append(items, item)
		}
	}
	if name != "" {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": "NotFound", "code": 404, "details": map[string]string{"name": name}})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"kind": kind.Kind + "List", "apiVersion": version.String(),
		"metadata": map[string]string{"resourceVersion": strconv.Itoa(len(f.events) + 1)}, "items": items,
	})
}

func (f *kubeFixture) serveDiscovery(w http.ResponseWriter, parts []string) {
	group, version := "", parts[len(parts)-1]
	if parts[0] == "apis" {
		group = parts[1]
	}
	if f.forbidAppsDiscovery && group == "apps" && version == "v1" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(metav1.Status{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: metav1.StatusFailure,
			Code: http.StatusForbidden, Reason: metav1.StatusReasonForbidden, Message: "mock API discovery forbidden",
		})
		return
	}
	kinds := map[string][]string{
		"v1":                           {"Pod", "PersistentVolumeClaim", "ConfigMap", "Secret", "ServiceAccount"},
		"kubevirt.io/v1":               {"VirtualMachine", "VirtualMachineInstance", "VirtualMachineInstanceMigration"},
		"cdi.kubevirt.io/v1beta1":      {"DataVolume", "DataSource", "VolumeImportSource"},
		"snapshot.kubevirt.io/v1beta1": {"VirtualMachineSnapshot", "VirtualMachineSnapshotContent"},
		"snapshot.storage.k8s.io/v1":   {"VolumeSnapshot"}, "apps/v1": {"ControllerRevision"},
		"policy/v1": {"PodDisruptionBudget"}, "rbac.authorization.k8s.io/v1": {"RoleBinding"},
	}
	gv := schema.GroupVersion{Group: group, Version: version}
	resources := []map[string]any{}
	for _, kind := range kinds[gv.String()] {
		if f.missingSnapshot && gv.Group == "snapshot.kubevirt.io" && kind == "VirtualMachineSnapshot" {
			continue
		}
		mapping, err := f.mapper.RESTMapping(gv.WithKind(kind).GroupKind(), version)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		resources = append(resources, map[string]any{"name": mapping.Resource.Resource, "kind": kind, "namespaced": true})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "v1", "kind": "APIResourceList", "groupVersion": gv.String(), "resources": resources})
}

func (f *kubeFixture) serveWatch(w http.ResponseWriter, r *http.Request, gvk schema.GroupVersionKind, matches func(*unstructured.Unstructured) bool, metadataRequested bool) {
	// A metadata watch must carry PartialObjectMetadata envelopes, like the
	// real apiserver does; full-object watches stream the whole item.
	envelope := func(kind watch.EventType, item *unstructured.Unstructured) map[string]any {
		object := any(item)
		if metadataRequested {
			object = map[string]any{
				"apiVersion": "meta.k8s.io/v1", "kind": "PartialObjectMetadata",
				"metadata": item.Object["metadata"],
			}
		}
		return map[string]any{"type": kind, "object": object}
	}
	bookmark := func(rv string) map[string]any {
		object := map[string]any{
			"apiVersion": gvk.GroupVersion().String(), "kind": gvk.Kind,
			"metadata": map[string]any{"resourceVersion": rv},
		}
		if metadataRequested {
			object["apiVersion"] = "meta.k8s.io/v1"
			object["kind"] = "PartialObjectMetadata"
		}
		return map[string]any{"type": "BOOKMARK", "object": object}
	}
	query := r.URL.Query()
	version, err := strconv.Atoi(query.Get("resourceVersion"))
	if err != nil || version < 1 || query.Has("sendInitialEvents") {
		http.Error(w, "invalid watch options", http.StatusBadRequest)
		return
	}
	if open := f.watchOpen.Add(1); open > f.watchPeak.Load() {
		for {
			peak := f.watchPeak.Load()
			if open <= peak || f.watchPeak.CompareAndSwap(peak, open) {
				break
			}
		}
	}
	defer f.watchOpen.Add(-1)
	flush := w.(http.Flusher)
	flush.Flush()
	cursor := version - 1
	var expiry <-chan struct{}
	if gvk.Kind == "PersistentVolumeClaim" && !f.pvcWatchExpired.Load() {
		expiry = f.expirePVC
	}
	encode := func(events []fixtureEvent) bool {
		for _, event := range events {
			if matches(event.item) {
				if err := json.NewEncoder(w).Encode(envelope(event.kind, event.item)); err != nil {
					return false
				}
				flush.Flush()
			}
		}
		return true
	}

	select {
	case <-r.Context().Done():
		return
	case <-f.watchGate:
	}
	for {
		f.mu.Lock()
		events := append([]fixtureEvent(nil), f.events[cursor:]...)
		cursor = len(f.events)
		changed := f.changed
		f.mu.Unlock()
		if !encode(events) || json.NewEncoder(w).Encode(bookmark(strconv.Itoa(cursor+1))) != nil {
			return
		}
		flush.Flush()
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		case <-expiry:
			f.pvcWatchExpired.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{"type": "ERROR", "object": metav1.Status{
				TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: metav1.StatusFailure,
				Code: http.StatusGone, Reason: metav1.StatusReasonExpired,
			}})
			flush.Flush()
			return
		}
	}
}
