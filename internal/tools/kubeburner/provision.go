package kubeburner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/clustercheck"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/safefs"
)

type provisioner struct{}

func (provisioner) Provision(ctx context.Context, rc *core.RunCtx, bag *core.Bag, trs []core.TestRequirement) error {
	execution, err := executionFor(bag, trs)
	if err != nil {
		return err
	}
	if err := provisionSnapshotStorage(ctx, rc, bag); err != nil {
		return err
	}
	dir := rc.WorkDir
	if dir == "" {
		dir = os.TempDir()
	}
	resultsDir := filepath.Join(dir, resultsSubdir)
	if err := safefs.MkdirAll(resultsDir, 0o755); err != nil {
		return fmt.Errorf("kube-burner: results dir: %w", err)
	}
	bag.Set("results_dir", resultsDir)
	if provision := scenarioFor(execution.trID).ProvisionNamespace; provision != nil {
		if err := provision(ctx, rc, bag, execution); err != nil {
			return err
		}
	}
	rc.Logger.Info("kube-burner: provisioned results dir", "dir", resultsDir)
	return nil
}

func provisionSnapshotStorage(ctx context.Context, rc *core.RunCtx, bag *core.Bag) error {
	selection, ok := core.GetAs[clustercheck.SnapshotSelection](bag, "snapshot_selection")
	if !ok || rc.Backend == nil || rc.Backend.SnapshotClass == "" {
		return nil
	}
	// Pin the resolved class for the whole run through a private profile.
	created, err := prepareVMStorage(ctx, selection)
	bag.Set("snapshot_storage_class", created)
	if err != nil {
		if rc.Logger != nil {
			rc.Logger.Error("kube-burner: storage setup failed", "storage_class", selection.StorageClass, "storage_profile", created, "err", err)
		}
		return fmt.Errorf("prepare snapshot storage: %w", err)
	}
	return nil
}
