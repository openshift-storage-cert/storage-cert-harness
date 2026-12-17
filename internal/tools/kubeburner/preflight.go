package kubeburner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/clustercheck"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/safefs"
	storagev1 "k8s.io/api/storage/v1"
)

// trCheckFuncs maps TR IDs to their specific check functions.
var trCheckFuncs = map[string]func(context.Context, core.TestRequirement, *core.RunCtx, string) []core.Finding{
	"TR-VIRT-010": checksForVirt010,
	"TR-VIRT-027": checksForVirt027,
}

type preflight struct{}

func (preflight) Check(ctx context.Context, rc *core.RunCtx, bag *core.Bag, trs []core.TestRequirement) ([]core.Finding, error) {
	cli := clustercheck.KubeCLI()
	var findings []core.Finding

	// Tool-level checks (all TRs need these)
	findings = append(findings, commonChecks(ctx, rc, cli, trs)...)

	// Determine which TRs need snapshots (for snapshot resolution later)
	var snapshotTRs []string
	for _, tr := range trs {
		params := resolveParams([]core.TestRequirement{tr})
		if params.SnapshotCount > 0 {
			snapshotTRs = append(snapshotTRs, tr.ID)
		}
	}

	// Per-TR checks: param validation + storage prereqs for all TRs
	for _, tr := range trs {
		params := resolveParams([]core.TestRequirement{tr})

		// Parameter validation (all TRs)
		if err := params.validateFor(tr.ID); err != nil {
			findings = append(findings, core.Finding{
				Level:     core.FindingLevelError,
				Message:   tr.ID + " parameters: " + err.Error(),
				BlocksTRs: []string{tr.ID},
			})
		} else {
			findings = append(findings, core.Finding{
				Level:   core.FindingLevelInfo,
				Message: tr.ID + " parameters valid",
			})
		}

		// Storage preflight (all TRs)
		if rc.Backend != nil && rc.Backend.StorageClass != "" {
			storageFindings := workloadStoragePreflight(ctx, tr, rc.Backend.StorageClass)
			for i := range storageFindings {
				if storageFindings[i].Level == "error" {
					storageFindings[i].BlocksTRs = []string{tr.ID}
				}
			}
			findings = append(findings, storageFindings...)
		}

		// TR-specific checks (if any)
		if checkFunc, exists := trCheckFuncs[tr.ID]; exists {
			findings = append(findings, checkFunc(ctx, tr, rc, cli)...)
		}
	}

	// Resolve parameters and store in Bag for later stages
	p := resolveParams(trs)

	// Extract UsePopulator from cached populator check finding
	if popFinding, ok := rc.CheckResults().Load("populator:cdi.kubevirt.io/VolumeImportSource"); ok {
		finding := popFinding.(core.Finding)
		// If check succeeded (info level) and message says populator is registered (not "not registered")
		p.UsePopulator = finding.Level == core.FindingLevelInfo && !strings.Contains(finding.Message, "not registered") && strings.Contains(finding.Message, "registered")
	}

	bag.Set("params", p)

	// Snapshot class resolution if any TR needs snapshots
	sc := ""
	if rc.Backend != nil {
		sc = rc.Backend.StorageClass
	}
	if sc != "" && len(snapshotTRs) > 0 {
		selection, err := clustercheck.ResolveSnapshot(ctx, sc, rc.Backend.SnapshotClass, "", true)
		if err != nil {
			findings = append(findings, core.Finding{
				Level:     core.FindingLevelError,
				Message:   err.Error(),
				BlocksTRs: snapshotTRs,
			})
		} else {
			bag.Set("snapshot_selection", selection)
			findings = append(findings, selection.Finding())
		}
	}

	return findings, nil
}

type provisioner struct{}

func (provisioner) Provision(ctx context.Context, rc *core.RunCtx, bag *core.Bag, _ []core.TestRequirement) error {
	if selection, ok := core.GetAs[clustercheck.SnapshotSelection](bag, "snapshot_selection"); ok && rc.Backend != nil && rc.Backend.SnapshotClass != "" {
		// Pin the resolved class for the whole run through a private profile.
		created, err := prepareVMStorage(ctx, selection, rc.ExecutionID)
		bag.Set("snapshot_storage_class", created)
		if created != "" && rc.Resources != nil {
			class := core.Resource{
				Source: "kubernetes", APIVersion: storagev1.SchemeGroupVersion.String(),
				Kind: "StorageClass", Name: created,
			}
			if trackErr := rc.Resources.TrackNamed(class); trackErr != nil {
				err = errors.Join(err, fmt.Errorf("track storage class %s: %w", created, trackErr))
			}
		}
		if err != nil {
			if rc.Logger != nil {
				rc.Logger.Error("kube-burner: storage setup failed", "storage_class", selection.StorageClass, "storage_profile", created, "err", err)
			}
			return fmt.Errorf("prepare snapshot storage: %w", err)
		}
	}
	dir := rc.WorkDir
	if dir == "" {
		dir = os.TempDir()
	}
	resultsDir := strings.TrimRight(dir, "/") + "/" + resultsSubdir
	if err := safefs.MkdirAll(resultsDir, 0o755); err != nil {
		return fmt.Errorf("kube-burner: results dir: %w", err)
	}
	bag.Set("results_dir", resultsDir)
	rc.Logger.Info("kube-burner: provisioned results dir", "dir", resultsDir)
	return nil
}
