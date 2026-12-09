package kubeburner

import (
	"context"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/clustercheck"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

// checksForVirt010 performs TR-VIRT-010 specific preflight checks.
// Parameter validation and storage checks are done unconditionally in preflight.go.
// This function only contains checks genuinely specific to TR-VIRT-010.
func checksForVirt010(ctx context.Context, tr core.TestRequirement, rc *core.RunCtx, cli string) []core.Finding {
	var findings []core.Finding
	params := resolveParams([]core.TestRequirement{tr})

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
