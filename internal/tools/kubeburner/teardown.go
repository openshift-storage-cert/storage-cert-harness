package kubeburner

import (
	"context"
	"os/exec"
	"strings"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/clustercheck"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

const cleanupTimeout = 30 * time.Second

type teardown struct{}

func (teardown) Teardown(ctx context.Context, rc *core.RunCtx, bag *core.Bag) error {
	defer cleanupSnapshotStorage(context.WithoutCancel(ctx), rc, bag)
	execution, ok := core.GetAs[snapshotExecution](bag, executionKey)
	if !ok {
		return nil
	}
	cleanup := scenarioFor(execution.trID).Teardown
	if cleanup == nil {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	return cleanup(cleanupCtx, rc, bag, execution)
}

func cleanupSnapshotStorage(ctx context.Context, rc *core.RunCtx, bag *core.Bag) {
	selection, _ := core.GetAs[clustercheck.SnapshotSelection](bag, "snapshot_selection")
	created, _ := core.GetAs[string](bag, "snapshot_storage_class")
	cleanupCtx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	if err := selection.CleanupVMStorage(cleanupCtx, created); err != nil {
		rc.Logger.Warn("kube-burner: remove snapshot storage class", "err", err)
	}
}

func teardownLegacyNamespace(ctx context.Context, rc *core.RunCtx, _ *core.Bag, execution snapshotExecution) error {
	if execution.cli == "" || execution.params.NS == "" {
		return nil
	}
	ns := execution.params.NS
	rc.Logger.Info("kube-burner: removing run namespace", "ns", ns)
	if output, err := exec.CommandContext(ctx, execution.cli, "delete", "ns", ns, "--wait=false", "--ignore-not-found").CombinedOutput(); err != nil { // #nosec G204 -- CLI is resolved by clustercheck and arguments are structured.
		rc.Logger.Warn("kube-burner: remove run namespace", "ns", ns, "err", err, "output", strings.TrimSpace(string(output)))
	}
	return nil
}
