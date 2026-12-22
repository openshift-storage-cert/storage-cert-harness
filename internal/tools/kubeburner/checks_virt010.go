package kubeburner

import (
	"context"
	"fmt"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

const minP99SnapshotSamples = 100

func checksForVirt010(ctx context.Context, tr core.TestRequirement, rc *core.RunCtx, cli string, params Params) []core.Finding {
	findings := snapshotPrerequisites(ctx, rc, cli, tr.ID)
	if cli == "" {
		findings = append(findings, core.Finding{
			Level: core.FindingLevelError, Message: tr.ID + " namespace provisioning requires oc or kubectl", BlocksTRs: []string{tr.ID},
		})
	}
	if params.SnapshotCount < minP99SnapshotSamples {
		findings = append(findings, core.Finding{
			Level:   core.FindingLevelWarn,
			Message: fmt.Sprintf("%s requests %d snapshots; p99 from fewer than %d samples has limited statistical value", tr.ID, params.SnapshotCount, minP99SnapshotSamples),
		})
	}
	return findings
}
