package k8s_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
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
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/config"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/korrel8r"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/orchestrator"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/registry"
	_ "github.com/openshift-storage-cert/storage-cert-harness/internal/tools/example"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

type provisionFunc func(context.Context, *core.RunCtx, *core.Bag, []core.TestRequirement) error

func (f provisionFunc) Provision(ctx context.Context, run *core.RunCtx, bag *core.Bag, trs []core.TestRequirement) error {
	return f(ctx, run, bag, trs)
}

type teardownFunc func(context.Context, *core.RunCtx, *core.Bag) error

func (f teardownFunc) Teardown(ctx context.Context, run *core.RunCtx, bag *core.Bag) error {
	return f(ctx, run, bag)
}

type fixtureDiscovery struct {
	*korrel8r.Client
	attachments dynamic.ResourceInterface
}

func (s fixtureDiscovery) Brain(evidence k8s.EvidenceReader) core.Brain[k8s.K8sKey] {
	return korrel8r.NewBrain(s.Client, evidence, func(context.Context) (dynamic.ResourceInterface, error) {
		return s.attachments, nil
	})
}

func (fixtureDiscovery) Projector() k8s.RelationshipProjector {
	return korrel8r.RelationshipProjector{}
}

func (fixtureDiscovery) Close(context.Context) error { return nil }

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
	api.publish(watch.Added, kubeObject("Namespace", "", namespace, "ns-uid", nil))
	cfg, err := kube.Config(api.config)
	if err != nil {
		t.Fatal(err)
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	discovery := fixtureDiscovery{}
	tracker := k8s.NewTracker(client, api.mapper, discovery.Projector(), kube.ExecutionLabel, toolLabel)
	execution, err := k8s.BeginExecution(ctx, tracker, id, []string{namespace}, discovery, toolLabel, k8s.WorkloadDiscovery{})
	if err != nil {
		t.Fatal(err)
	}
	defer execution.Close()

	harness := kubeObject("PersistentVolumeClaim", namespace, "harness", "harness-uid", nil)
	harness.SetLabels(map[string]string{kube.ExecutionLabel: id})
	tool := kubeObject("PersistentVolumeClaim", namespace, "tool", "tool-uid", nil)
	tool.SetLabels(map[string]string{toolLabel: id})
	unrelated := kubeObject("PersistentVolumeClaim", namespace, "unrelated", "unrelated-uid", nil)
	for _, item := range []*unstructured.Unstructured{harness, tool, unrelated} {
		api.publish(watch.Added, item)
	}
	if err := execution.WatchCollection(core.Resource{
		Source: "kubernetes", APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: namespace,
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
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	watchGate := make(chan struct{})
	api := newKubeFixture(t, watchGate)
	api.missingSnapshot = true
	work := t.TempDir()
	discovered := make(chan struct{}, 1)
	attachmentName := fmt.Sprintf("csi-%x", sha256.Sum256([]byte("handle-astorage.examplenode-a")))
	var fixture struct {
		ns, claim, pv, pod, workload, attachment *unstructured.Unstructured
	}
	korrel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			_, _ = io.WriteString(w, "[]")
			return
		}
		var request struct {
			Start struct {
				Class   string
				Objects []unstructured.Unstructured
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode discovery request: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if request.Start.Class != "k8s:PersistentVolumeClaim.v1" {
			_, _ = io.WriteString(w, "{}")
			return
		}
		select {
		case discovered <- struct{}{}:
		default:
		}
		if len(request.Start.Objects) != 1 || request.Start.Objects[0].GetUID() != "claim-uid" {
			t.Error("discovery request did not include the retained claim")
		}
		pv := api.resource("PersistentVolume", "disk")
		if pv == nil {
			_, _ = io.WriteString(w, "{}")
			return
		}
		writeGraph(w, request.Start.Class, "k8s:PersistentVolume.v1", "PVCToPV", pv)
	}))
	defer korrel.Close()
	client, err := korrel8r.NewClient(korrel.URL, nil)
	if err != nil {
		t.Fatal(err)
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
		baseline.SetLabels(map[string]string{kube.ExecutionLabel: id})
		api.publish(watch.Added, baseline)
		return []string{namespace}, nil
	}
	attempts := make(chan string, 2)
	first := make(chan string, 1)
	tool.Provisioner = provisionFunc(func(ctx context.Context, run *core.RunCtx, _ *core.Bag, trs []core.TestRequirement) error {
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
		_, err := waitForInventory(ctx, execution, func(inventory k8s.Inventory) bool {
			return slices.ContainsFunc(inventory.Survivors, func(record k8s.Record) bool {
				return record.Item.Key.UID == fixture.attachment.GetUID()
			})
		})
		return err
	})
	teardownStarted := make(chan struct{})
	tool.Teardown = teardownFunc(func(_ context.Context, run *core.RunCtx, _ *core.Bag) error {
		if fixture.ns == nil || fixture.ns.GetName() != "run-"+run.ExecutionID {
			return nil
		}
		close(teardownStarted)
		api.publish(watch.Deleted, fixture.workload)
		api.publish(watch.Deleted, fixture.claim)
		api.publish(watch.Deleted, fixture.ns)
		api.publish(watch.Deleted, fixture.pv)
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
	runner := orchestrator.Runner{OpenInventory: func(ctx context.Context, path string, logger *slog.Logger) (*k8s.Cluster, error) {
		cfg, err := kube.Config(path)
		if err != nil {
			return nil, err
		}
		cfg.QPS = 100
		return k8s.OpenCluster(ctx, cfg, logger, func(context.Context, *rest.Config) (k8s.DiscoveryService, error) {
			kubeClient, err := dynamic.NewForConfig(cfg)
			if err != nil {
				return nil, err
			}
			attachments := kubeClient.Resource(schema.GroupVersionResource{Group: "storage.k8s.io", Version: "v1", Resource: "volumeattachments"})
			return fixtureDiscovery{Client: client, attachments: attachments}, nil
		})
	}}
	type result struct {
		report core.Report
		err    error
	}
	done := make(chan result, 1)
	go func() {
		report, err := runner.Run(ctx, config.Config{Concurrency: 2, Cleanup: config.Cleanup{Timeout: 10 * time.Second}}, []core.TestRequirement{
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

	select {
	case <-discovered:
	case <-ctx.Done():
		t.Fatal("no Korrel8r request:", ctx.Err())
	}
	select {
	case <-teardownStarted:
	case <-ctx.Done():
		t.Fatal("fixture teardown did not run:", ctx.Err())
	}
	close(liveWaiting)
	select {
	case next := <-attempts:
		t.Fatalf("%s started before the discovered attachment was deleted", next)
	case <-time.After(250 * time.Millisecond):
	}
	select {
	case <-offlineStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("offline test did not start while the live test was waiting for cleanup")
	}
	api.publish(watch.Deleted, fixture.attachment)

	select {
	case result := <-done:
		if result.err != nil || result.report.Status != core.RunStatusComplete {
			t.Fatalf("run failed: %s, %v, %+v", result.report.Status, result.err, result.report.Incidents)
		}
		var found bool
		for _, cleanup := range result.report.Cleanup {
			if cleanup.TR == "EX-002" {
				t.Fatal("offline test produced a cluster cleanup result")
			}
			if cleanup.ExecutionID == id {
				found = true
				if cleanup.Status != core.CleanupStatusDeleted || len(cleanup.NotDeleted) != 0 || len(cleanup.Unknown) != 0 {
					t.Fatalf("unexpected cleanup: %+v", cleanup)
				}
				if len(cleanup.ExcludedFromWait) != 1 || cleanup.ExcludedFromWait[0].Resource.UID != "shared-uid" {
					t.Fatalf("unexpected exclusions: %+v", cleanup.ExcludedFromWait)
				}
			}
		}
		if !found {
			t.Fatalf("missing cleanup for %s: %+v", id, result.report.Cleanup)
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

func writeGraph(w http.ResponseWriter, start, goal, rule string, object *unstructured.Unstructured) {
	_ = json.NewEncoder(w).Encode(map[string]any{
		"nodes": []any{map[string]any{"class": goal, "result": []any{object}}},
		"edges": []any{map[string]any{"start": start, "goal": goal, "rules": []any{map[string]string{"name": rule}}}},
	})
}

type fixtureEvent struct {
	kind watch.EventType
	item *unstructured.Unstructured
}

type kubeFixture struct {
	mapper          meta.RESTMapper
	config          string
	watchGate       <-chan struct{}
	missingSnapshot bool

	mu      sync.Mutex
	items   map[types.UID]*unstructured.Unstructured
	events  []fixtureEvent
	changed chan struct{}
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

func (f *kubeFixture) resource(kind, name string) *unstructured.Unstructured {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, item := range f.items {
		if item.GetKind() == kind && item.GetName() == name {
			return item
		}
	}
	return nil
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
	} else {
		version, parts = schema.GroupVersion{Group: parts[1], Version: parts[2]}, parts[3:]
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
		return item.GroupVersionKind() == kind && item.GetNamespace() == namespace &&
			(name == "" || item.GetName() == name) && selector.Matches(fields.Set{"metadata.name": item.GetName()}) &&
			labelSelector.Matches(labels.Set(item.GetLabels()))
	}
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Query().Get("watch") == "true" {
		f.serveWatch(w, r, matches)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	items := []any{}
	for _, item := range f.items {
		if matches(item) {
			if name != "" {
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

func (f *kubeFixture) serveWatch(w http.ResponseWriter, r *http.Request, matches func(*unstructured.Unstructured) bool) {
	version, err := strconv.Atoi(r.URL.Query().Get("resourceVersion"))
	if err != nil || version < 1 {
		http.Error(w, "invalid resource version", http.StatusBadRequest)
		return
	}
	flush := w.(http.Flusher)
	flush.Flush()
	select {
	case <-r.Context().Done():
		return
	case <-f.watchGate:
	}
	cursor := version - 1
	for {
		f.mu.Lock()
		events := append([]fixtureEvent(nil), f.events[cursor:]...)
		cursor = len(f.events)
		changed := f.changed
		f.mu.Unlock()
		for _, event := range events {
			if matches(event.item) {
				if err := json.NewEncoder(w).Encode(map[string]any{"type": event.kind, "object": event.item}); err != nil {
					return
				}
				flush.Flush()
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		}
	}
}
