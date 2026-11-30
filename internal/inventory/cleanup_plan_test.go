package inventory_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/stages"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/catalog"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/config"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kb"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/orchestrator"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/plan"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/registry"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/thresholds"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
)

type fixtureProvisioner func(context.Context, *core.RunCtx, *core.Bag, []core.TestRequirement) error

func (f fixtureProvisioner) Provision(ctx context.Context, r *core.RunCtx, b *core.Bag, trs []core.TestRequirement) error {
	return f(ctx, r, b, trs)
}

type fixtureRunner func(context.Context, *core.RunCtx, *core.Bag, []core.TestRequirement) (stages.RunHandle, error)

func (f fixtureRunner) Run(c context.Context, r *core.RunCtx, b *core.Bag, t []core.TestRequirement) (stages.RunHandle, error) {
	return f(c, r, b, t)
}

func TestExamplePlanWaitsForCleanup(t *testing.T) {
	var kinds []schema.GroupVersionKind
	for _, c := range inventory.WorkloadCollections() {
		kinds = append(kinds, c.Kind)
	}
	api := inventory.NewTrackerTestAPI(t, kinds...)
	cat, err := catalog.Load("testdata/example-tracker/catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.Load("testdata/example-tracker/cleanup-plan.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Filter: p.Filter(), Concurrency: p.Concurrency, Cleanup: p.Cleanup, Overrides: p.Overrides}
	th, err := thresholds.Load("testdata/example-tracker/thresholds.json")
	if err != nil {
		t.Fatal(err)
	}
	trs, err := kb.Join(cat, th)
	if err != nil {
		t.Fatal(err)
	}
	tool, _ := registry.Get("example")
	tool.Name = fmt.Sprintf("example-gate-%d", time.Now().UnixNano())
	tool.Provides = nil
	trs = append(trs, core.TestRequirement{ID: "EX-002"})
	cfg.Filter.IDs = append([]string{"EX-002"}, cfg.Filter.IDs...)
	for i := range trs {
		trs[i].AutomationTool = tool.Name
		for j := range trs[i].SLAs {
			trs[i].SLAs[j].MeasuredBy = []string{tool.Name}
		}
	}
	tool.LiveCluster = func(core.TestRequirement) (string, bool) { return api.Kubeconfig(), true }
	tool.WorkloadNamespaces = func(core.TestRequirement, string) ([]string, error) { return []string{"example-reused"}, nil }
	type objects struct {
		id      string
		ns      *corev1.Namespace
		pvc     *corev1.PersistentVolumeClaim
		binding *metav1.PartialObjectMetadata
		pv      *corev1.PersistentVolume
	}
	started := make(chan objects, 2)
	tool.Provisioner = fixtureProvisioner(func(_ context.Context, r *core.RunCtx, bag *core.Bag, trs []core.TestRequirement) error {
		id := r.ExecutionID
		obj := objects{id: id}
		obj.ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "example-reused", UID: types.UID("ns-" + id), Labels: map[string]string{inventory.ExecutionLabel: id}}}
		obj.ns.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Namespace"))
		api.Publish(t, watch.Added, obj.ns)
		bag.Set("fixtureObjects", obj)
		return nil
	})
	originalRunner := tool.Runner
	tool.Runner = fixtureRunner(func(ctx context.Context, rc *core.RunCtx, bag *core.Bag, trs []core.TestRequirement) (stages.RunHandle, error) {
		obj, _ := core.GetAs[objects](bag, "fixtureObjects")
		id := rc.ExecutionID
		if trs[0].ID == "EX-006" {
			obj.binding = &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: "view", Namespace: obj.ns.Name, UID: types.UID("binding-" + id)}}
			obj.binding.SetGroupVersionKind(schema.FromAPIVersionAndKind("rbac.authorization.k8s.io/v1", "RoleBinding"))
			api.Publish(t, watch.Added, obj.binding)
			obj.pvc = &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: obj.ns.Name, UID: types.UID("claim-" + id)}}
			obj.pvc.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PersistentVolumeClaim"))
			api.Publish(t, watch.Added, obj.pvc)
			obj.pv = &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "disk", UID: types.UID("pv-" + id)}, Spec: corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{Name: "data", Namespace: obj.ns.Name, UID: obj.pvc.UID}, PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "test.csi", VolumeHandle: "handle"}}}}
			obj.pv.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PersistentVolume"))
			api.Publish(t, watch.Added, obj.pv)
			obj.pvc.Spec.VolumeName = obj.pv.Name
			api.Publish(t, watch.Modified, obj.pvc)
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "mount", Namespace: obj.ns.Name, UID: "pod"}, Spec: corev1.PodSpec{NodeName: "node", Volumes: []corev1.Volume{{Name: "disk", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: obj.pvc.Name}}}}}}
			pod.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Pod"))
			api.Publish(t, watch.Added, pod)
			api.Publish(t, watch.Deleted, pod)
			api.Publish(t, watch.Deleted, obj.pvc)
		}
		started <- obj
		return originalRunner.Run(ctx, rc, bag, trs)
	})
	registry.Register(tool)
	foreign := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", UID: "unrelated"}}
	foreign.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PersistentVolume"))
	api.Publish(t, watch.Added, foreign)
	work := t.TempDir()
	gate := make(chan string, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	rc := &core.RunCtx{RunID: "examples", WorkDir: work, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), SetStage: func(stage string, trs []core.TestRequirement) {
		if stage == "cleanup" {
			gate <- trs[0].ID
		}
	}}
	done := make(chan core.Report, 1)
	go func() {
		rep, err := orchestrator.Run(ctx, cfg, trs, cat.Provenance, cat.SchemaVersion, rc)
		if err != nil {
			t.Error(err)
		}
		done <- rep
	}()
	next := func() objects {
		t.Helper()
		select {
		case obj := <-started:
			return obj
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return objects{}
	}
	wait := func(tr string) {
		t.Helper()
		select {
		case id := <-gate:
			if id != tr {
				t.Fatalf("waiting for %s, got %s", tr, id)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	blocked := func() {
		t.Helper()
		select {
		case obj := <-started:
			t.Fatalf("advanced to %s with a survivor", obj.id)
		case <-done:
			t.Fatal("plan finished with a survivor")
		case <-time.After(250 * time.Millisecond):
		}
	}
	report := func(id, phase, want string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(work, "inventory", id+"-"+phase+".txt"))
		if err != nil || !strings.Contains(string(b), want) {
			t.Fatalf("inventory %s: %v\n%s", phase, err, b)
		}
	}
	interrupted := next()
	wait("EX-002")
	api.ExpireWatchAndWait(t, corev1.SchemeGroupVersion.WithKind("Pod"))
	api.Publish(t, watch.Deleted, interrupted.ns)
	recovered := next()
	report(interrupted.id, "finish", "cleanup=unverified\ncreated=1 deleted=1 present=0 gaps=1")
	wait("EX-006")
	report(recovered.id, "before-teardown", "created=5 deleted=2 present=3 gaps=0")
	api.Publish(t, watch.Deleted, recovered.ns)

	api.Publish(t, watch.Deleted, recovered.binding)
	at := metav1.Now()
	recovered.pv.DeletionTimestamp = &at
	api.Publish(t, watch.Modified, recovered.pv)
	blocked()
	late := &storagev1.VolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("csi-%x", sha256.Sum256([]byte("handletest.csinode"))), UID: "late"}, Spec: storagev1.VolumeAttachmentSpec{NodeName: "node", Attacher: "test.csi", Source: storagev1.VolumeAttachmentSource{PersistentVolumeName: &recovered.pv.Name}}}
	late.SetGroupVersionKind(storagev1.SchemeGroupVersion.WithKind("VolumeAttachment"))
	api.Publish(t, watch.Added, late)
	api.WaitForRead(t, "late")
	api.Publish(t, watch.Deleted, recovered.pv)
	blocked()
	api.Publish(t, watch.Deleted, late)
	last := next()
	if last.id == recovered.id || recovered.id == "" {
		t.Fatal("attempts shared an execution ID")
	}
	report(recovered.id, "finish", "created=6 deleted=6 present=0 gaps=0")
	report(recovered.id, "finish", fmt.Sprintf("RoleBinding\t%s\tview\t%s\tdeleted", recovered.ns.Name, recovered.binding.UID))
	report(recovered.id, "finish", fmt.Sprintf("PersistentVolume\t\tdisk\t%s\tdeleted", recovered.pv.UID))
	wait("EX-001")
	report(last.id, "before-teardown", "created=1 deleted=0 present=1 gaps=0")
	blocked()
	api.Publish(t, watch.Deleted, last.ns)
	select {
	case rep := <-done:
		if len(rep.Verdicts) != 2 || rep.Verdicts[0].Outcome != core.OutcomePass || rep.Verdicts[1].Outcome != core.OutcomePass || rep.Status != core.RunStatusComplete || len(rep.Incidents) != 1 {
			t.Fatalf("report: %+v", rep)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	report(last.id, "finish", "created=1 deleted=1 present=0 gaps=0")
	api.CheckScopedRequests(t, foreign.UID)
}

func TestExampleCleanupPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, status            string
		policy                  config.Cleanup
		hold, gap, cancel, next bool
	}{
		{name: "empty", status: "deleted", next: true},
		{name: "gap continues by default", status: "unverified", gap: true, next: true},
		{name: "gap stops", status: "unverified", gap: true, policy: config.Cleanup{OnGap: config.CleanupStop}},
		{name: "explicit timeout stop", status: "timeout", hold: true, policy: config.Cleanup{Timeout: 200 * time.Millisecond, OnTimeout: config.CleanupStop}},
		{name: "timeout continues", status: "timeout", hold: true, next: true, policy: config.Cleanup{Timeout: 200 * time.Millisecond, OnTimeout: config.CleanupContinue}},
		{name: "cancel unlimited wait", status: "cancelled", hold: true, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var kinds []schema.GroupVersionKind
			for _, c := range inventory.WorkloadCollections() {
				if tc.gap && c.Kind.Kind == "RoleBinding" {
					continue
				}
				kinds = append(kinds, c.Kind)
			}
			api := inventory.NewTrackerTestAPI(t, kinds...)
			tool, _ := registry.Get("example")
			tool.Name = fmt.Sprintf("%s-%d", t.Name(), time.Now().UnixNano())
			tool.Provides = nil
			tool.LiveCluster = func(tr core.TestRequirement) (string, bool) { return api.Kubeconfig(), tr.ID == "EX-006" }
			var id string
			tool.WorkloadNamespaces = func(core.TestRequirement, string) ([]string, error) { return []string{"held"}, nil }
			var second bool
			tool.Provisioner = fixtureProvisioner(func(_ context.Context, rc *core.RunCtx, _ *core.Bag, trs []core.TestRequirement) error {
				if trs[0].ID == "EX-001" {
					second = true
					return nil
				}
				id = rc.ExecutionID
				if tc.hold {
					obj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "held", UID: "held", Labels: map[string]string{inventory.ExecutionLabel: id}}}
					obj.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Namespace"))
					api.Publish(t, watch.Added, obj)
				}
				return nil
			})
			registry.Register(tool)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			work := t.TempDir()
			rc := &core.RunCtx{WorkDir: work, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), SetStage: func(stage string, _ []core.TestRequirement) {
				if tc.cancel && stage == "cleanup" {
					cancel()
				}
			}}
			trs := []core.TestRequirement{{ID: "EX-006", AutomationTool: tool.Name, Params: map[string]any{"sample_value": 8}}, {ID: "EX-001", AutomationTool: tool.Name}}
			rep, err := orchestrator.Run(ctx, config.Config{Cleanup: tc.policy}, trs, core.Provenance{}, "2.0", rc)
			if err != nil {
				t.Fatal(err)
			}
			if second != tc.next || (rep.Status == core.RunStatusComplete) != tc.next {
				t.Fatalf("second ran=%v status=%s incidents=%v", second, rep.Status, rep.Incidents)
			}
			b, err := os.ReadFile(filepath.Join(work, "inventory", id+"-finish.txt"))
			if err != nil || !strings.Contains(string(b), "cleanup="+tc.status+"\n") {
				t.Fatalf("status %s: %v\n%s", tc.status, err, b)
			}
			if tc.hold && !strings.Contains(string(b), "held\theld\tpresent") {
				t.Fatalf("lost survivor: %s", b)
			}
			if tc.gap && !strings.Contains(string(b), "RoleBinding") {
				t.Fatalf("missing coverage detail: %s", b)
			}
		})
	}
}
