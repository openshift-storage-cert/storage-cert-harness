//go:build teardown_e2e

package teardown_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/config"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/discovery"
	inv "github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	inventory "github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/orchestrator"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/registry"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/stages"
	_ "github.com/openshift-storage-cert/storage-cert-harness/internal/tools/example"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/utils/ptr"
)

var (
	kc = os.Getenv("TRACKER_TEST_KUBECONFIG")
	sc = os.Getenv("TRACKER_TEST_STORAGE_CLASS")
)

const hold = "storage-cert.openshift.io/chaos-hold"

type obj = unstructured.Unstructured
type ref struct {
	Kind, Namespace, Name string
	UID                   types.UID
}

func identity(o *obj) ref { return ref{o.GetKind(), o.GetNamespace(), o.GetName(), o.GetUID()} }
func must[T any](v T, e error) T {
	if e != nil {
		panic(e)
	}
	return v
}
func check(e error) {
	if e != nil {
		panic(e)
	}
}
func until(t *testing.T, why string, limit time.Duration, f func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	for !f() {
		select {
		case <-ctx.Done():
			t.Fatal("timed out waiting for", why)
		case <-time.After(time.Second):
		}
	}
}

type direct struct {
	client dynamic.Interface
	byKind map[string]schema.GroupVersionResource
}

func newDirect(t *testing.T) direct {
	t.Helper()
	if kc == "" || sc == "" || os.Getenv("CHAOS_POD_IMAGE") == "" {
		t.Fatal("set TRACKER_TEST_KUBECONFIG, TRACKER_TEST_STORAGE_CLASS and CHAOS_POD_IMAGE")
	}
	c := must(kube.Config(kc))
	c.Timeout = 15 * time.Second
	d := direct{must(dynamic.NewForConfig(c)), map[string]schema.GroupVersionResource{}}
	for kind, resource := range map[string]string{
		"Namespace": "namespaces", "PersistentVolumeClaim": "persistentvolumeclaims",
		"PersistentVolume": "persistentvolumes", "Pod": "pods",
	} {
		d.byKind[kind] = schema.GroupVersionResource{Version: "v1", Resource: resource}
	}
	for kind, resource := range map[string]string{"StorageClass": "storageclasses", "VolumeAttachment": "volumeattachments"} {
		d.byKind[kind] = schema.GroupVersionResource{Group: "storage.k8s.io", Version: "v1", Resource: resource}
	}
	storage := must(d.resource("StorageClass", "").Get(t.Context(), sc, metav1.GetOptions{}))
	if storage.Object["reclaimPolicy"] != "Delete" || storage.Object["volumeBindingMode"] != "Immediate" {
		t.Fatalf("storage class %q must use Delete reclaim policy and Immediate binding", sc)
	}
	return d
}
func (d direct) resource(k, ns string) dynamic.ResourceInterface {
	r := d.client.Resource(d.byKind[k])
	if ns != "" {
		return r.Namespace(ns)
	}
	return r
}
func (d direct) create(ctx context.Context, k, ns, name, id string, spec map[string]any) *obj {
	m := map[string]any{"name": name}
	if ns != "" {
		m["namespace"] = ns
	}
	if id != "" {
		m["labels"] = map[string]any{kube.ExecutionLabel: id}
	}
	o := &obj{Object: map[string]any{"apiVersion": d.byKind[k].GroupVersion().String(), "kind": k, "metadata": m}}
	if spec != nil {
		o.Object["spec"] = spec
	}
	return must(d.resource(k, ns).Create(ctx, o, metav1.CreateOptions{}))
}
func (d direct) get(ctx context.Context, r ref) (*obj, error) {
	return d.resource(r.Kind, r.Namespace).Get(ctx, r.Name, metav1.GetOptions{})
}
func (d direct) gone(ctx context.Context, r ref) bool {
	o, e := d.get(ctx, r)
	if apierrors.IsNotFound(e) {
		return true
	}
	check(e)
	return o.GetUID() != r.UID
}
func (d direct) remove(ctx context.Context, r ref) error {
	e := d.resource(r.Kind, r.Namespace).Delete(ctx, r.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &r.UID}})
	if apierrors.IsNotFound(e) || apierrors.IsConflict(e) {
		return nil
	}
	return e
}
func (d direct) ns(t *testing.T, name, id string) ref {
	r := identity(d.create(t.Context(), "Namespace", "", name, id, nil))
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 20*time.Second)
		defer c()
		if e := d.remove(ctx, r); e != nil {
			t.Error(e)
		}
	})
	return r
}
func (d direct) disk(t *testing.T, ns ref) (ref, ref) {
	c := identity(d.create(t.Context(), "PersistentVolumeClaim", ns.Name, "disk", "", map[string]any{"storageClassName": sc, "accessModes": []any{"ReadWriteOnce"}, "resources": map[string]any{"requests": map[string]any{"storage": "1Gi"}}}))
	var pv ref
	until(t, "a bound PV with this claim UID", 3*time.Minute, func() bool {
		o := must(d.get(t.Context(), c))
		v, _, _ := unstructured.NestedString(o.Object, "spec", "volumeName")
		if v == "" {
			return false
		}
		p := must(d.resource("PersistentVolume", "").Get(t.Context(), v, metav1.GetOptions{}))
		u, _, _ := unstructured.NestedString(p.Object, "spec", "claimRef", "uid")
		if u != string(c.UID) {
			t.Fatal("PV points to different PVC")
		}
		pv = identity(p)
		return true
	})
	return c, pv
}
func (d direct) patchHold(ctx context.Context, p ref, enable bool) error {
	for i := 0; i < 12; i++ {
		o, e := d.get(ctx, p)
		if apierrors.IsNotFound(e) && !enable {
			return nil
		}
		if e != nil {
			return e
		}
		if o.GetUID() != p.UID {
			return fmt.Errorf("PV UID changed")
		}
		f := slices.Clone(o.GetFinalizers())
		idx := slices.Index(f, hold)
		if (idx >= 0) == enable {
			return nil
		}
		if enable {
			f = append(f, hold)
		} else {
			f = slices.Delete(f, idx, idx+1)
		}
		data, e := json.Marshal([]map[string]any{{"op": "test", "path": "/metadata/uid", "value": p.UID}, {"op": "test", "path": "/metadata/resourceVersion", "value": o.GetResourceVersion()}, {"op": "add", "path": "/metadata/finalizers", "value": f}})
		if e != nil {
			return e
		}
		_, e = d.resource(p.Kind, "").Patch(ctx, p.Name, types.JSONPatchType, data, metav1.PatchOptions{})
		if e == nil {
			return nil
		}
		if !apierrors.IsConflict(e) && !apierrors.IsInvalid(e) {
			return e
		}
	}
	return fmt.Errorf("PV changed during all patch attempts")
}

type attempt struct {
	tr, id  string
	release chan struct{}
}
type runner struct{ started chan attempt }

func (r runner) Run(ctx context.Context, rc *core.RunCtx, _ *core.Bag, trs []core.TestRequirement) (stages.RunHandle, error) {
	a := attempt{trs[0].ID, rc.ExecutionID, make(chan struct{})}
	select {
	case r.started <- a:
	case <-ctx.Done():
		return stages.RunHandle{}, ctx.Err()
	}
	select {
	case <-a.release:
		return stages.RunHandle{ID: a.id}, nil
	case <-ctx.Done():
		return stages.RunHandle{}, ctx.Err()
	}
}

type result struct {
	rep core.Report
	err error
}
type planRun struct {
	dir, ns string
	started chan attempt
	done    chan result
	second  atomic.Bool
}

func startPlan(t *testing.T, name, path, ns string) *planRun {
	return startPlanWithCleanup(t, name, path, ns, config.Cleanup{Timeout: 4 * time.Minute})
}

func startPlanWithCleanup(t *testing.T, name, path, ns string, cleanup config.Cleanup) *planRun {
	tag := uuid.NewString()[:8]
	dir := t.TempDir()
	if output := os.Getenv("TRACKER_TEST_OUTPUT"); output != "" {
		dir = must(filepath.Abs(filepath.Join(output, name+"-"+tag)))
		check(os.MkdirAll(dir, 0700))
	}
	log := must(os.Create(filepath.Join(dir, "harness.log")))
	t.Cleanup(func() { _ = log.Close() })
	p := &planRun{dir: dir, ns: ns, started: make(chan attempt, 2), done: make(chan result, 1)}
	tool, _ := registry.Get("example")
	tool.Name = "chaos-" + tag
	tool.Provides = nil
	tool.LiveCluster = func(core.TestRequirement) (string, bool) { return path, true }
	tool.WorkloadNamespaces = func(core.TestRequirement, string) ([]string, error) { return []string{ns}, nil }
	tool.Provisioner = nil
	tool.Runner = runner{p.started}
	registry.Register(tool)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	exited := make(chan struct{})
	t.Cleanup(func() { cancel(); <-exited })
	rc := &core.RunCtx{RunID: tag, WorkDir: dir, Logger: slog.New(slog.NewTextHandler(log, nil)), SetStage: func(stage string, trs []core.TestRequirement) {
		if stage == "inventory" && trs[0].ID == "EX-002" {
			p.second.Store(true)
		}
	}}
	go func() {
		defer close(exited)
		cfg := config.Config{Concurrency: 1, Filter: config.Filter{IDs: []string{"EX-001", "EX-002"}}, Cleanup: cleanup}
		metric := core.SLA{Metric: "latency_ms", Unit: "ms", Percentile: "p99"}
		bar := metric
		bar.Operator, bar.Value = "<=", ptr.To(2.0)
		trs := []core.TestRequirement{
			{ID: "EX-001", AutomationTool: tool.Name, SLAs: []core.SLA{metric}, Bars: []core.SLA{bar}},
			{ID: "EX-002", AutomationTool: tool.Name, Checks: []core.Check{{ID: "snapshot-restore", Kind: "capability"}}},
		}
		planRunner := orchestrator.Runner{OpenInventory: func(ctx context.Context, path string, logger *slog.Logger) (inv.Cluster, error) {
			cfg, err := kube.Config(path)
			if err != nil {
				return nil, err
			}
			return inventory.OpenCluster(ctx, cfg, logger, discovery.Factory{})
		}}
		rep, e := planRunner.Run(ctx, cfg, trs, core.Provenance{}, "2.0", rc)
		p.done <- result{rep, e}
	}()
	t.Log("evidence", dir, "namespace", p.ns)
	return p
}
func testNamespace() string { return "teardown-chaos-" + uuid.NewString() }

func (p *planRun) next(t *testing.T, tr string) attempt {
	t.Helper()
	select {
	case a := <-p.started:
		if a.tr != tr {
			t.Fatal("unexpected TR", a.tr)
		}
		return a
	case r := <-p.done:
		t.Fatalf("plan ended early: %v %+v", r.err, r.rep.Incidents)
	case <-time.After(5 * time.Minute):
		t.Fatal("waiting for", tr)
	}
	return attempt{}
}
func (p *planRun) finish(t *testing.T) core.Report {
	t.Helper()
	select {
	case r := <-p.done:
		if r.err != nil || r.rep.Status != core.RunStatusComplete || len(r.rep.Verdicts) != 2 {
			t.Fatalf("plan %s: %v incidents=%+v verdicts=%+v", r.rep.Status, r.err, r.rep.Incidents, r.rep.Verdicts)
		}
		for _, v := range r.rep.Verdicts {
			if v.Outcome != core.OutcomePass {
				t.Errorf("example verdict: %+v", v)
			}
		}
		return r.rep
	case <-time.After(5 * time.Minute):
		t.Fatal("plan timed out")
	}
	return core.Report{}
}
func assertCleanup(t *testing.T, report core.Report, a attempt) {
	t.Helper()
	for _, cleanup := range report.Cleanup {
		if cleanup.ExecutionID != a.id {
			continue
		}
		if cleanup.TR != a.tr || cleanup.Status != core.CleanupStatusDeleted || len(cleanup.NotDeleted) != 0 || len(cleanup.Unknown) != 0 {
			t.Fatalf("unexpected cleanup result for %s: %+v", a.tr, cleanup)
		}
		return
	}
	t.Fatalf("no cleanup result for %s (%s): %+v", a.tr, a.id, report.Cleanup)
}
func evidence(t *testing.T, p *planRun, f string, v any) {
	t.Helper()
	b := must(json.MarshalIndent(v, "", "  "))
	check(os.WriteFile(filepath.Join(p.dir, f), b, 0600))
}
func TestHeldPV(t *testing.T) {
	d := newDirect(t)
	p := startPlan(t, "held-pv", kc, testNamespace())
	a := p.next(t, "EX-001")
	ns := d.ns(t, p.ns, a.id)
	claim, pv := d.disk(t, ns)
	pod := mount(t, d, ns, claim)
	refs := []ref{ns, claim, pv, pod}
	vas := must(d.resource("VolumeAttachment", "").List(t.Context(), metav1.ListOptions{}))
	for _, va := range vas.Items {
		v, _, _ := unstructured.NestedString(va.Object, "spec", "source", "persistentVolumeName")
		if v == pv.Name {
			refs = append(refs, identity(&va))
		}
	}
	if len(refs) == 4 {
		t.Fatal("the CSI volume has no attachment to exercise")
	}
	evidence(t, p, "expected-uids.json", refs)
	t.Cleanup(func() {
		ctx, c := context.WithTimeout(context.Background(), 30*time.Second)
		defer c()
		if e := d.patchHold(ctx, pv, false); e != nil {
			t.Error(e)
		}
	})
	check(d.patchHold(t.Context(), pv, true))
	t.Log("holding PV", pv.Name, pv.UID, "independent UIDs", len(refs))
	check(d.remove(t.Context(), ns))
	close(a.release)
	until(t, "namespace absent and PV terminating", 3*time.Minute, func() bool {
		if !d.gone(t.Context(), ns) {
			return false
		}
		o := must(d.get(t.Context(), pv))
		return o.GetUID() == pv.UID && o.GetDeletionTimestamp() != nil
	})
	start := time.Now()
	for time.Since(start) < 10*time.Second {
		if p.second.Load() || d.gone(t.Context(), pv) {
			t.Fatal("next TR started or held PV disappeared")
		}
		time.Sleep(300 * time.Millisecond)
	}
	if p.second.Load() {
		t.Fatal("next TR advanced before finalizer release")
	}
	duration := time.Since(start)
	t.Log("namespace absent, PV terminating, TR B blocked for", duration)
	check(d.patchHold(t.Context(), pv, false))
	b := p.next(t, "EX-002")
	for _, r := range refs {
		if !d.gone(t.Context(), r) {
			t.Fatal("live when B started", r)
		}
	}
	close(b.release)
	report := p.finish(t)
	assertCleanup(t, report, a)
	assertCleanup(t, report, b)
	evidence(t, p, "assertions.json", map[string]any{"hold_seconds": duration.Seconds(), "next_tr_blocked": true, "all_expected_uids_gone_at_B": true})
}

func TestHeldPVTimeoutContinues(t *testing.T) {
	d := newDirect(t)
	cleanup := config.Cleanup{Timeout: 20 * time.Second, OnTimeout: config.CleanupContinue}
	p := startPlanWithCleanup(t, "held-pv-timeout", kc, testNamespace(), cleanup)
	a := p.next(t, "EX-001")
	ns := d.ns(t, p.ns, a.id)
	claim, pv := d.disk(t, ns)
	mount(t, d, ns, claim)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := d.patchHold(ctx, pv, false); err != nil {
			t.Error(err)
		}
	})
	check(d.patchHold(t.Context(), pv, true))
	check(d.remove(t.Context(), ns))
	close(a.release)
	b := p.next(t, "EX-002")
	if d.gone(t.Context(), pv) {
		t.Fatal("held PV disappeared before the next execution")
	}
	check(d.patchHold(t.Context(), pv, false))
	close(b.release)
	report := p.finish(t)
	assertCleanup(t, report, b)
	for _, result := range report.Cleanup {
		if result.ExecutionID != a.id {
			continue
		}
		if result.Status != core.CleanupStatusTimeout {
			t.Fatalf("expected timeout for held PV: %+v", result)
		}
		for _, remaining := range result.NotDeleted {
			if remaining.UID == string(pv.UID) {
				return
			}
		}
		t.Fatalf("held PV missing from cleanup report: %+v", result)
	}
	t.Fatalf("no cleanup result for first execution: %+v", report.Cleanup)
}

func mount(t *testing.T, d direct, ns, claim ref) ref {
	t.Helper()
	image := os.Getenv("CHAOS_POD_IMAGE")
	pod := identity(d.create(t.Context(), "Pod", ns.Name, "mount", "", map[string]any{
		"automountServiceAccountToken": false, "restartPolicy": "Never", "terminationGracePeriodSeconds": 1,
		"securityContext": map[string]any{"runAsNonRoot": true, "seccompProfile": map[string]any{"type": "RuntimeDefault"}},
		"containers": []any{map[string]any{"name": "mount", "image": image, "command": []any{"/bin/sh", "-c", "sleep 900"},
			"securityContext": map[string]any{"allowPrivilegeEscalation": false, "capabilities": map[string]any{"drop": []any{"ALL"}}},
			"volumeMounts":    []any{map[string]any{"name": "disk", "mountPath": "/data"}}}},
		"volumes": []any{map[string]any{"name": "disk", "persistentVolumeClaim": map[string]any{"claimName": claim.Name}}}}))
	until(t, "pod running with this PVC mounted", 4*time.Minute, func() bool {
		o := must(d.get(t.Context(), pod))
		phase, _, _ := unstructured.NestedString(o.Object, "status", "phase")
		return o.GetUID() == pod.UID && phase == "Running"
	})
	return pod
}
