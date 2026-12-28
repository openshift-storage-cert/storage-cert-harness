package kubeburner

import (
	"context"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/grader"
)

// snapshotEvaluator scores TR-VIRT-010: it emits the kube-burner native batch verdict, then defers SLA/check scoring to the generic grader (measured_by + when-scoped bars, ADR-0013). See decisions/0012.
type snapshotEvaluator struct{}

func (snapshotEvaluator) Evaluate(_ context.Context, tr core.TestRequirement, res core.TestResult) ([]core.Verdict, error) {
	if res.Native == core.OutcomePass {
		expected := map[string]any{"snapshot_count": tr.Params["snapshot_count"], "replicas": tr.Params["replicas"]}
		if err := grader.VerifyParams(expected, res.ObservedParams); err != nil {
			return nil, err
		}
	}
	batch := core.Verdict{
		TR:      tr.ID,
		Item:    "native:jobs_passed",
		Outcome: res.Native,
		Reason:  "kube-burner VM snapshot batch measurements",
		Actual:  snapshotBatchActual(res),
	}
	if batch.Outcome == "" {
		batch.Outcome = core.OutcomeError
	}
	if batch.Outcome == core.OutcomePass && scenarioFor(tr.ID).SnapshotsPerVolume && !grader.HasApplicableThreshold(tr, res) {
		batch.Outcome = core.OutcomeSkip
		batch.Reason = grader.NoScaleBarReason
	}
	if len(tr.SLAs) == 0 && len(tr.Checks) == 0 {
		return []core.Verdict{batch}, nil
	}

	out := []core.Verdict{batch}
	out = append(out, grader.GradeSLAs(tr, res)...)
	out = append(out, grader.GradeScaledChecks(tr, res)...)
	return out, nil
}
