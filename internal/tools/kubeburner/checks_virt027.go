package kubeburner

import (
	"context"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

func checksForVirt027(ctx context.Context, tr core.TestRequirement, rc *core.RunCtx, cli string, params Params) []core.Finding {
	if params.SnapshotCount > 0 {
		return snapshotPrerequisites(ctx, rc, cli, tr.ID)
	}
	return []core.Finding{{
		Level:   core.FindingLevelSkip,
		Message: "TR-VIRT-027 snapshot readiness: reduced mode creates the source volume without snapshots; the 250-snapshot SLA will fail",
	}}
}
