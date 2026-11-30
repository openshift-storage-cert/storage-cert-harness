package inventory_test

import (
	"context"
	"fmt"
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

func TestExamplePlanWaitsForCleanup(t *testing.T) {
	var kinds []schema.GroupVersionKind
	for _, c := range inventory.WorkloadCollections() {
		kinds = append(kinds, c.Kind)
	}
	api := inventory.NewFeederTestAPI(t, kinds...)
	cat, err := catalog.Load("testdata/example-feeder/catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.Load("testdata/example-feeder/cleanup-plan.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Filter: p.Filter(), Concurrency: p.Concurrency, Cleanup: p.Cleanup, Overrides: p.Overrides}
	th, err := thresholds.Load("testdata/example-feeder/thresholds.json")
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
	type objects struct {
		id      string
		ns      *corev1.Namespace
		pvc     *corev1.PersistentVolumeClaim
		binding *metav1.PartialObjectMetadata
		pv      *corev1.PersistentVolume
	}
	started := make(chan objects, 2)
	tool.Provisioner = fixtureProvisioner(func(_ context.Context, r *core.RunCtx, _ *core.Bag, trs []core.TestRequirement) error {
		id := r.ExecutionID
		obj := objects{id: id}
		obj.ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "example-reused", UID: types.UID("ns-" + id), Labels: map[string]string{inventory.ExecutionLabel: id}}}
		obj.ns.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Namespace"))
		api.Publish(t, watch.Added, obj.ns)
		if trs[0].ID == "EX-006" {
			obj.binding = &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: "view", Namespace: obj.ns.Name, UID: types.UID("binding-" + id)}}
			obj.binding.SetGroupVersionKind(schema.FromAPIVersionAndKind("rbac.authorization.k8s.io/v1", "RoleBinding"))
			api.Publish(t, watch.Added, obj.binding)
			obj.pvc = &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: obj.ns.Name, UID: types.UID("claim-" + id)}}
			obj.pvc.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PersistentVolumeClaim"))
			api.Publish(t, watch.Added, obj.pvc)
			obj.pv = &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "disk", UID: types.UID("pv-" + id)}, Spec: corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{Name: "data", Namespace: obj.ns.Name, UID: obj.pvc.UID}}}
			obj.pv.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PersistentVolume"))
			api.Publish(t, watch.Added, obj.pv)
		}
		started <- obj
		return nil
	})
	registry.Register(tool)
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
	api.ExpireWatchAndWait(t, interrupted.ns.GroupVersionKind())
	api.Publish(t, watch.Deleted, interrupted.ns)
	recovered := next()
	report(interrupted.id, "finish", "cleanup=unverified\ncreated=1 deleted=1 present=0 gaps=1")
	wait("EX-006")
	report(recovered.id, "before-teardown", "created=4 deleted=0 present=4 gaps=0")
	api.Publish(t, watch.Deleted, recovered.ns)
	api.Publish(t, watch.Deleted, recovered.pvc)
	api.Publish(t, watch.Deleted, recovered.binding)
	at := metav1.Now()
	recovered.pv.DeletionTimestamp = &at
	api.Publish(t, watch.Modified, recovered.pv)
	blocked()
	late := &storagev1.VolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: "late", UID: "late"}, Spec: storagev1.VolumeAttachmentSpec{Source: storagev1.VolumeAttachmentSource{PersistentVolumeName: &recovered.pv.Name}}}
	late.SetGroupVersionKind(storagev1.SchemeGroupVersion.WithKind("VolumeAttachment"))
	api.Publish(t, watch.Added, late)
	api.Publish(t, watch.Deleted, recovered.pv)
	blocked()
	api.Publish(t, watch.Deleted, late)
	last := next()
	if last.id == recovered.id || recovered.id == "" {
		t.Fatal("attempts shared an execution ID")
	}
	report(recovered.id, "finish", "created=5 deleted=5 present=0 gaps=0")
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
	api.CheckSharedWatches(t)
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
		{name: "timeout stops by default", status: "timeout", hold: true, policy: config.Cleanup{Timeout: 200 * time.Millisecond}},
		{name: "timeout continues", status: "timeout", hold: true, next: true, policy: config.Cleanup{Timeout: 200 * time.Millisecond, OnTimeout: config.CleanupContinue}},
		{name: "cancel unlimited wait", status: "cancelled", hold: true, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var kinds []schema.GroupVersionKind
			for _, c := range inventory.WorkloadCollections() {
				if tc.gap && c.Kind.Kind == "VolumeAttachment" {
					continue
				}
				kinds = append(kinds, c.Kind)
			}
			api := inventory.NewFeederTestAPI(t, kinds...)
			tool, _ := registry.Get("example")
			tool.Name = fmt.Sprintf("%s-%d", t.Name(), time.Now().UnixNano())
			tool.Provides = nil
			tool.LiveCluster = func(tr core.TestRequirement) (string, bool) { return api.Kubeconfig(), tr.ID == "EX-006" }
			var id string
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
			if tc.gap && !strings.Contains(string(b), "VolumeAttachment") {
				t.Fatalf("missing coverage detail: %s", b)
			}
		})
	}
}
