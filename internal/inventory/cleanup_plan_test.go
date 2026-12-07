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

	"github.com/openshift-storage-cert/storage-cert-harness/internal/config"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/orchestrator"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/registry"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
)

type cleanupProvisioner func(context.Context, *core.RunCtx, *core.Bag, []core.TestRequirement) error

func (f cleanupProvisioner) Provision(ctx context.Context, rc *core.RunCtx, bag *core.Bag, trs []core.TestRequirement) error {
	return f(ctx, rc, bag, trs)
}

func TestHarnessCleanupGate(t *testing.T) {
	for _, tc := range []struct {
		name       string
		action     string
		release    bool
		secondRuns bool
	}{
		{name: "deletion allows next test", release: true, secondRuns: true},
		{name: "timeout continues", action: config.CleanupContinue, secondRuns: true},
		{name: "timeout stops", action: config.CleanupStop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var kinds []schema.GroupVersionKind
			for _, collection := range inventory.WorkloadCollections() {
				kinds = append(kinds, collection.Kind)
			}
			api := inventory.NewTrackerTestAPI(t, kinds...)
			tool, ok := registry.Get("example")
			if !ok {
				t.Fatal("example tool not registered")
			}
			tool.Name = fmt.Sprintf("cleanup-gate-%d", time.Now().UnixNano())
			tool.Provides = nil
			tool.ExecutionLabel = func(core.TestRequirement) string { return "fixture.example/run-id" }
			tool.LiveCluster = func(core.TestRequirement) (string, bool) { return api.Kubeconfig(), true }
			tool.WorkloadNamespaces = func(_ core.TestRequirement, id string) ([]string, error) {
				return []string{"example-" + id}, nil
			}
			type fixture struct {
				id    string
				ns    *corev1.Namespace
				claim *corev1.PersistentVolumeClaim
			}
			started := make(chan string, 2)
			first := make(chan fixture, 1)
			var firstFixture fixture
			tool.Provisioner = cleanupProvisioner(func(ctx context.Context, rc *core.RunCtx, bag *core.Bag, trs []core.TestRequirement) error {
				started <- trs[0].ID
				if trs[0].ID != "EX-006" {
					if tc.action == config.CleanupContinue {
						api.Publish(t, watch.Deleted, firstFixture.claim)
						api.Publish(t, watch.Deleted, firstFixture.ns)
						select {
						case <-ctx.Done():
							return ctx.Err()
						case <-time.After(250 * time.Millisecond):
						}
					}
					return nil
				}
				f := fixture{id: rc.ExecutionID}
				f.ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
					Name: "example-" + f.id, UID: types.UID("ns-" + f.id),
					Labels: map[string]string{"fixture.example/run-id": f.id},
				}}
				f.ns.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Namespace"))
				f.claim = &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
					Name: "data", Namespace: f.ns.Name, UID: types.UID("claim-" + f.id),
				}}
				f.claim.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PersistentVolumeClaim"))
				api.Publish(t, watch.Added, f.ns)
				api.Publish(t, watch.Added, f.claim)
				api.WaitForRead(t, string(f.ns.UID))
				// Let the namespaced watch deliver the claim before the example runner returns.
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(200 * time.Millisecond):
				}
				firstFixture = f
				first <- f
				return nil
			})
			registry.Register(tool)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			workdir := t.TempDir()
			cleanup := make(chan string, 2)
			rc := &core.RunCtx{RunID: "test", WorkDir: workdir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
				SetStage: func(stage string, trs []core.TestRequirement) {
					if stage == "cleanup" {
						cleanup <- trs[0].ID
					}
				},
			}
			trs := []core.TestRequirement{
				{ID: "EX-006", AutomationTool: tool.Name, Params: map[string]any{"sample_value": 8}},
				{ID: "EX-001", AutomationTool: tool.Name},
			}
			cfg := config.Config{Cleanup: config.Cleanup{Timeout: 2 * time.Second, OnTimeout: tc.action}}
			type outcome struct {
				report core.Report
				err    error
			}
			done := make(chan outcome, 1)
			go func() {
				report, err := orchestrator.Run(ctx, cfg, trs, core.Provenance{}, "2.0", rc)
				done <- outcome{report, err}
			}()
			select {
			case id := <-started:
				if id != "EX-006" {
					t.Fatalf("first TR = %s", id)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var f fixture
			select {
			case f = <-first:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			select {
			case id := <-cleanup:
				if id != "EX-006" {
					t.Fatalf("cleanup TR = %s", id)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			before, err := os.ReadFile(filepath.Join(workdir, "inventory", f.id+"-before-teardown.txt"))
			if err != nil || !strings.Contains(string(before), string(f.claim.UID)) {
				t.Fatalf("claim missing before teardown: %v\n%s", err, before)
			}
			select {
			case id := <-started:
				t.Fatalf("TR %s started while the first claim was present", id)
			case <-time.After(200 * time.Millisecond):
			}
			if tc.release {
				api.Publish(t, watch.Deleted, f.ns)
				api.Publish(t, watch.Deleted, f.claim)
			}
			var result outcome
			select {
			case result = <-done:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if result.err != nil {
				t.Fatal(result.err)
			}
			secondStarted := false
			select {
			case id := <-started:
				secondStarted = id == "EX-001"
			default:
			}
			if secondStarted != tc.secondRuns {
				t.Fatalf("second started = %t, report = %+v", secondStarted, result.report)
			}
			if (result.report.Status == core.RunStatusComplete) != tc.secondRuns {
				t.Fatalf("unexpected plan status %s", result.report.Status)
			}
			finish, err := os.ReadFile(filepath.Join(workdir, "inventory", f.id+"-finish.txt"))
			if err != nil {
				t.Fatal(err)
			}
			want := "cleanup=timeout"
			claimState := "present"
			if tc.release {
				want = "cleanup=deleted"
				claimState = "deleted"
			}
			if !strings.Contains(string(finish), want) || !strings.Contains(string(finish), fmt.Sprintf("%s\t%s", f.claim.UID, claimState)) {
				t.Fatalf("finish inventory:\n%s", finish)
			}
			if tc.action == config.CleanupContinue {
				late, err := os.ReadFile(filepath.Join(workdir, "inventory", f.id+"-plan-end.txt"))
				if err != nil || !strings.Contains(string(late), fmt.Sprintf("%s\tdeleted", f.claim.UID)) {
					t.Fatalf("late deletion missing from plan-end inventory: %v\n%s", err, late)
				}
			}
			api.CheckScopedRequests(t)
		})
	}
}
