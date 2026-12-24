package kubeburner

import (
	"context"
	"strings"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/clustercheck"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

type preflight struct{}

func (preflight) Check(ctx context.Context, rc *core.RunCtx, bag *core.Bag, trs []core.TestRequirement) ([]core.Finding, error) {
	cli := clustercheck.KubeCLI()
	findings := commonChecks(ctx, rc, cli, trs)
	var snapshotTRs []string
	for _, tr := range trs {
		params, err := resolveParams(tr)
		params.UsePopulator = useCDIPopulator(rc)
		findings = append(findings, checkWorkload(ctx, rc, cli, tr, params, err)...)
		if err != nil {
			continue
		}
		if params.SnapshotCount > 0 {
			snapshotTRs = append(snapshotTRs, tr.ID)
		}
		if len(trs) == 1 {
			bag.Set(executionKey, snapshotExecution{trID: tr.ID, params: params, cli: cli})
		}
	}
	if rc.Backend != nil && rc.Backend.StorageClass != "" && len(snapshotTRs) > 0 {
		findings = append(findings, checkSnapshotSelection(ctx, rc, bag, snapshotTRs))
	}
	return findings, nil
}

func checkWorkload(ctx context.Context, rc *core.RunCtx, cli string, tr core.TestRequirement, params Params, paramErr error) []core.Finding {
	var findings []core.Finding
	if paramErr != nil {
		findings = append(findings, core.Finding{
			Level: core.FindingLevelError, Message: tr.ID + " parameters: " + paramErr.Error(), BlocksTRs: []string{tr.ID},
		})
	} else {
		findings = append(findings, core.Finding{Level: core.FindingLevelInfo, Message: tr.ID + " parameters valid"})
	}
	// Keep storage checks independent of parameter validity.
	if rc.Backend != nil && rc.Backend.StorageClass != "" {
		storageFindings := workloadStoragePreflight(ctx, tr, params, rc.Backend.StorageClass)
		for i := range storageFindings {
			if storageFindings[i].Level == core.FindingLevelError {
				storageFindings[i].BlocksTRs = []string{tr.ID}
			}
		}
		findings = append(findings, storageFindings...)
	}
	if check := scenarioFor(tr.ID).Preflight; paramErr == nil && check != nil {
		findings = append(findings, check(ctx, tr, rc, cli, params)...)
	}
	return findings
}

func useCDIPopulator(rc *core.RunCtx) bool {
	cached, ok := rc.CheckResults().Load("populator:cdi.kubevirt.io/VolumeImportSource")
	if !ok {
		return true
	}
	finding := cached.(core.Finding)
	return finding.Level == core.FindingLevelInfo && !strings.Contains(finding.Message, "not registered") && strings.Contains(finding.Message, "registered")
}

func checkSnapshotSelection(ctx context.Context, rc *core.RunCtx, bag *core.Bag, snapshotTRs []string) core.Finding {
	selection, err := clustercheck.ResolveSnapshot(ctx, rc.Backend.StorageClass, rc.Backend.SnapshotClass, "", true)
	if err != nil {
		return core.Finding{Level: core.FindingLevelError, Message: err.Error(), BlocksTRs: snapshotTRs}
	}
	bag.Set("snapshot_selection", selection)
	return selection.Finding()
}
