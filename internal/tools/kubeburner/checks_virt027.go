package kubeburner

import (
	"context"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/clustercheck"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

// checksForVirt027 performs TR-VIRT-027 specific preflight checks.
// Parameter validation and storage checks are done unconditionally in preflight.go.
// This function only contains checks genuinely specific to TR-VIRT-027.
func checksForVirt027(ctx context.Context, tr core.TestRequirement, rc *core.RunCtx, cli string) []core.Finding {
	var findings []core.Finding
	params := resolveParams([]core.TestRequirement{tr})

	// TR-VIRT-027 specific: warn about reduced mode
	if params.SnapshotCount == 0 {
		findings = append(findings, core.Finding{
			Check:   "snapshot_readiness",
			Level:   core.FindingLevelSkip,
			Message: "TR-VIRT-027 snapshot readiness: reduced mode creates the source volume without snapshots; the 250-snapshot SLA will fail",
		})
	}

	// Snapshot CRD and wait-for-create checks (only if snapshots are needed)
	if params.SnapshotCount > 0 {
		finding := rc.CheckOnce(ctx, "crd:virtualmachinesnapshots.snapshot.kubevirt.io",
			func(ctx context.Context) core.Finding {
				return clustercheck.CheckCRD(ctx, cli, "virtualmachinesnapshots.snapshot.kubevirt.io")
			})
		if finding.Level == "error" {
			finding.BlocksTRs = []string{tr.ID}
		}
		findings = append(findings, finding)

		// Wait-for-create support check
		finding = clustercheck.WaitForCreateSupported(ctx, "")
		if finding.Level == "error" {
			finding.BlocksTRs = []string{tr.ID}
		}
		findings = append(findings, finding)
	}

	return findings
}
