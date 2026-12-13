package kubeburner

import (
	"context"
	"fmt"
	"maps"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/grader"
)

// snapshotEvaluator scores TR-VIRT-010: it emits the kube-burner native batch verdict, then defers SLA/check scoring to the generic grader (measured_by + when-scoped bars, ADR-0013). See decisions/0012.
type snapshotEvaluator struct{}

const snapshotDepthCheckCount = 250

func (snapshotEvaluator) Evaluate(_ context.Context, tr core.TestRequirement, res core.TestResult) ([]core.Verdict, error) {
	expected := map[string]any{}
	for _, key := range []string{"snapshot_count", "replicas"} {
		if value, present := tr.Params[key]; present {
			expected[key] = value
		}
	}
	scenario := scenarioFor(tr.ID)
	if scenario.SingleSourceVolume {
		expected["replicas"] = 1
	}
	countValue := res.ObservedParams["snapshot_count"]
	count, ok := core.AsInt(countValue)
	if res.Native == core.OutcomePass {
		number, isJSONNumber := countValue.(float64)
		if !ok || count <= 0 || (isJSONNumber && number != float64(count)) {
			return nil, fmt.Errorf("missing individual ready snapshot evidence")
		}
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
	if batch.Outcome == core.OutcomePass && scenario.SnapshotsPerVolume && count != snapshotDepthCheckCount {
		batch.Outcome = core.OutcomeSkip
		batch.Reason = fmt.Sprintf("report-only: snapshot depth check requires %d ready snapshots", snapshotDepthCheckCount)
		if res.Checks["jobs_passed"] == core.OutcomePass {
			res.Checks = maps.Clone(res.Checks)
			res.Checks["jobs_passed"] = core.OutcomeSkip
		}
	}
	if len(tr.SLAs) == 0 && len(tr.Checks) == 0 {
		return []core.Verdict{batch}, nil
	}

	out := []core.Verdict{batch}
	out = append(out, grader.GradeSLAs(tr, res)...)
	out = append(out, grader.GradeChecks(tr, res)...)
	return out, nil
}
