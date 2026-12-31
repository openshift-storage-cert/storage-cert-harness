package kubeburnerocp

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/clustercheck"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/logging"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/safefs"
)

// trCheckFuncs maps TR IDs to their specific check functions.
// Currently empty - all kubeburnerocp TRs use the same generic param validation
// and workload prerequisite checks. Add entries here only for TRs with genuinely
// TR-specific checks beyond params and workload prereqs.
var trCheckFuncs = map[string]func(context.Context, core.TestRequirement, *core.RunCtx, string) []core.Finding{}

type preflight struct{}

func (preflight) Check(ctx context.Context, rc *core.RunCtx, bag *core.Bag, trs []core.TestRequirement) ([]core.Finding, error) {
	cli := clustercheck.KubeCLI()
	var findings []core.Finding

	// Tool-level checks
	findings = append(findings, commonChecks(ctx, rc, cli)...)

	// Per-TR checks: param validation + workload prereqs for all TRs
	for _, tr := range trs {
		params := resolveParams([]core.TestRequirement{tr})
		if err := params.validate(); err != nil {
			findings = append(findings, core.Finding{
				Check:     core.FindingCheckParameters,
				Level:     core.FindingLevelError,
				Message:   tr.ID + " parameters: " + err.Error(),
				BlocksTRs: []string{tr.ID},
			})
			findings = append(findings, core.Finding{
				Check:   "workload_prerequisites",
				Level:   core.FindingLevelSkip,
				Message: tr.ID + " workload prerequisites: cannot select checks without a valid workload",
			})
		} else {
			findings = append(findings, core.Finding{
				Check:   core.FindingCheckParameters,
				Level:   core.FindingLevelInfo,
				Message: tr.ID + " workload=" + params.Workload,
			})
			findings = append(findings, checkWorkloadPrereqs(ctx, tr, rc, cli, params.Workload)...)
		}

		// TR-specific checks (if any)
		if checkFunc, exists := trCheckFuncs[tr.ID]; exists {
			findings = append(findings, checkFunc(ctx, tr, rc, cli)...)
		}
	}

	// Store resolved params in Bag
	p := resolveParams(trs)
	bag.Set("params", p)

	return findings, nil
}

type provisioner struct{}

func (provisioner) Provision(ctx context.Context, rc *core.RunCtx, bag *core.Bag, _ []core.TestRequirement) error {
	log := logging.FromContext(ctx)
	dir := rc.WorkDir
	if dir == "" {
		dir = os.TempDir()
	}
	resultsDir := strings.TrimRight(dir, "/") + "/" + resultsSubdir
	if err := safefs.MkdirAll(resultsDir, 0o755); err != nil {
		return fmt.Errorf("kube-burner-ocp: results dir: %w", err)
	}
	bag.Set("results_dir", resultsDir)
	log.Debug("results directory ready", "dir", resultsDir)
	return nil
}
