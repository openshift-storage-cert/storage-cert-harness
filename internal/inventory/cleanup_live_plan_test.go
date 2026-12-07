package inventory_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/config"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/orchestrator"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/registry"
)

func TestLiveHarnessCleanupGate(t *testing.T) {
	dir, kubeconfig := os.Getenv("HARNESS_CLEANUP_LIVE_DIR"), os.Getenv("HARNESS_CLEANUP_LIVE_KUBECONFIG")
	if dir == "" || kubeconfig == "" {
		t.Skip("set HARNESS_CLEANUP_LIVE_DIR and HARNESS_CLEANUP_LIVE_KUBECONFIG")
	}
	tool, ok := registry.Get("example")
	if !ok {
		t.Fatal("example tool not registered")
	}
	tool.Name = fmt.Sprintf("live-cleanup-gate-%d", time.Now().UnixNano())
	tool.Provides = nil
	tool.LiveCluster = func(core.TestRequirement) (string, bool) { return kubeconfig, true }
	tool.WorkloadNamespaces = func(_ core.TestRequirement, id string) ([]string, error) {
		return []string{"cleanup-live-" + id}, nil
	}
	tool.Provisioner = cleanupProvisioner(func(ctx context.Context, rc *core.RunCtx, _ *core.Bag, trs []core.TestRequirement) error {
		if trs[0].ID == "EX-001" {
			return os.WriteFile(filepath.Join(dir, "second-started"), []byte(rc.ExecutionID), 0600)
		}
		ready := fmt.Sprintf("%s\n%s\n", rc.ExecutionID, "cleanup-live-"+rc.ExecutionID)
		if err := os.WriteFile(filepath.Join(dir, "first-ready"), []byte(ready), 0600); err != nil {
			return err
		}
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for {
			if _, err := os.Stat(filepath.Join(dir, "release-workload")); err == nil {
				return nil
			} else if !os.IsNotExist(err) {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
			}
		}
	})
	registry.Register(tool)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()
	rc := &core.RunCtx{RunID: "live-cleanup-test", WorkDir: dir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		SetStage: func(stage string, trs []core.TestRequirement) {
			if stage == "cleanup" {
				if err := os.WriteFile(filepath.Join(dir, trs[0].ID+"-cleanup"), []byte("waiting"), 0600); err != nil {
					t.Error(err)
				}
			}
		},
	}
	trs := []core.TestRequirement{
		{ID: "EX-006", AutomationTool: tool.Name, Params: map[string]any{"sample_value": 8}},
		{ID: "EX-001", AutomationTool: tool.Name},
	}
	cfg := config.Config{Cleanup: config.Cleanup{Timeout: 4 * time.Minute, OnTimeout: config.CleanupStop}}
	report, err := orchestrator.Run(ctx, cfg, trs, core.Provenance{}, "2.0", rc)
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != core.RunStatusComplete {
		t.Fatalf("plan ended with %s: %+v", report.Status, report.Incidents)
	}
	if _, err := os.Stat(filepath.Join(dir, "second-started")); err != nil {
		t.Fatalf("second TR did not start: %v", err)
	}
}
