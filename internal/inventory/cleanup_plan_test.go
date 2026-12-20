package k8s_test

import (
	"bytes"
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
	inventory "github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/orchestrator"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/registry"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/report"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"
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
		failLookup bool
		discovery  bool
		skipWait   bool
	}{
		{name: "deletion allows next test", release: true, secondRuns: true},
		{name: "shared Pod is reported with its reason", release: true, secondRuns: true, skipWait: true},
		{name: "REST discovery keeps the gate closed for a surviving PV", release: true, secondRuns: true, discovery: true},
		{name: "timeout continues", action: config.CleanupContinue, secondRuns: true},
		{name: "timeout stops", action: config.CleanupStop},
		{name: "failed lookup is reported as unknown", action: config.CleanupContinue, secondRuns: true, failLookup: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var kinds []schema.GroupVersionKind
			for _, collection := range inventory.WorkloadCollections() {
				kinds = append(kinds, collection.Kind)
			}
			api := inventory.NewTrackerTestAPI(t, kinds...)
			if tc.failLookup {
				api.FailNamedGet(corev1.SchemeGroupVersion.WithKind("PersistentVolume"), "pv-inaccessible")
			}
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
				id     string
				ns     *corev1.Namespace
				claim  *corev1.PersistentVolumeClaim
				pv     *corev1.PersistentVolume
				shared *corev1.Pod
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
				if tc.failLookup {
					f.claim.Spec.VolumeName = "pv-inaccessible"
				}
				if tc.discovery {
					f.pv = &corev1.PersistentVolume{
						ObjectMeta: metav1.ObjectMeta{Name: "pv-from-discovery", UID: "pv-provider-uid"},
						Spec: corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{
							Name: f.claim.Name, Namespace: f.claim.Namespace, UID: f.claim.UID,
						}},
					}
					f.pv.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PersistentVolume"))
					f.claim.Spec.VolumeName = f.pv.Name
					api.Publish(t, watch.Added, f.pv)
				}
				if tc.skipWait {
					f.ns.Labels = nil
					f.claim.Labels = map[string]string{inventory.ExecutionLabel: f.id}
					f.shared = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
						Name: "shared-helper", Namespace: f.ns.Name, UID: "shared-helper-uid",
						Labels:      map[string]string{inventory.ExecutionLabel: f.id, kube.SkipCleanupWaitLabel: "true"},
						Annotations: map[string]string{kube.CleanupWaitReasonAnnotation: "Shared across test requirements"},
					}}
					f.shared.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Pod"))
				}
				api.Publish(t, watch.Added, f.ns)
				api.Publish(t, watch.Added, f.claim)
				if f.shared != nil {
					api.Publish(t, watch.Added, f.shared)
				}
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
			timeout := 2 * time.Second
			if tc.discovery || tc.failLookup {
				// Allow for the discovery tick, named refresh and retry delays.
				timeout = 5 * time.Second
			}
			cfg := config.Config{Cleanup: config.Cleanup{Timeout: timeout, OnTimeout: tc.action}}
			type outcome struct {
				report core.Report
				err    error
			}
			done := make(chan outcome, 1)
			service := &fixtureService{Discovery: fixtureServer(t, api)}
			calls := 0
			runner := orchestrator.Runner{ProvisionDiscovery: func(context.Context, *rest.Config) (inventory.DiscoveryService, error) {
				calls++
				return service, nil
			}}
			go func() {
				report, err := runner.Run(ctx, cfg, trs, core.Provenance{}, "2.0", rc)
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
			if f.pv != nil {
				api.WaitForRead(t, string(f.pv.UID))
			}
			if tc.release {
				if f.shared == nil {
					api.Publish(t, watch.Deleted, f.ns)
				}
				api.Publish(t, watch.Deleted, f.claim)
			}
			if f.pv != nil {
				select {
				case id := <-started:
					t.Fatalf("TR %s started while the discovered PV was present", id)
				case <-time.After(250 * time.Millisecond):
				}
				api.Publish(t, watch.Deleted, f.pv)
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
			if len(result.report.Resources) == 0 || result.report.Resources[0].ExecutionID != f.id {
				t.Fatalf("missing cleanup resources: %+v", result.report.Resources)
			}
			resources := result.report.Resources[0]
			if f.shared != nil {
				if len(resources.ExcludedFromWait) != 1 || len(resources.NotDeleted) != 0 {
					t.Fatalf("expected one reported exclusion and no overdue resources: %+v", resources)
				}
				excluded := resources.ExcludedFromWait[0]
				if excluded.Resource.UID != string(f.shared.UID) || excluded.Reason != "Shared across test requirements" {
					t.Fatalf("unexpected cleanup exclusion: %+v", excluded)
				}
			}
			if tc.failLookup {
				if len(resources.Unknown) == 0 || !strings.Contains(strings.Join(resources.Unknown, " "), "pv-inaccessible") || !strings.Contains(strings.Join(resources.Unknown, " "), "not uniquely resolved") {
					t.Fatalf("missing failed lookup in unknown resources: %+v", resources)
				}
				var rendered bytes.Buffer
				if err := report.WriteMarkdown(&rendered, result.report); err != nil {
					t.Fatal(err)
				}
				text := rendered.String()
				if !strings.Contains(text, "#### Not deleted") || !strings.Contains(text, string(f.claim.UID)) || !strings.Contains(text, "#### Unknown") || !strings.Contains(text, "pv-inaccessible") {
					t.Fatalf("missing resource sections or details:\n%s", text)
				}
			} else if len(resources.Unknown) != 0 {
				t.Fatalf("unexpected unknown resources: %+v", resources.Unknown)
			}
			foundClaim := false
			for _, resource := range resources.NotDeleted {
				if resource.UID == string(f.claim.UID) {
					foundClaim = true
				}
			}
			if foundClaim == tc.release {
				t.Fatalf("claim presence in report = %t, release = %t: %+v", foundClaim, tc.release, resources)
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
			if f.pv != nil && !strings.Contains(string(finish), fmt.Sprintf("%s\tdeleted", f.pv.UID)) {
				t.Fatalf("discovered PV deletion missing from finish inventory:\n%s", finish)
			}
			if tc.action == config.CleanupContinue {
				late, err := os.ReadFile(filepath.Join(workdir, "inventory", f.id+"-plan-end.txt"))
				if err != nil || !strings.Contains(string(late), fmt.Sprintf("%s\tdeleted", f.claim.UID)) {
					t.Fatalf("late deletion missing from plan-end inventory: %v\n%s", err, late)
				}
			}
			if calls != 1 || !service.closed {
				t.Fatalf("provisioned %d times, closed=%t", calls, service.closed)
			}
			api.CheckScopedRequests(t)
		})
	}
}
