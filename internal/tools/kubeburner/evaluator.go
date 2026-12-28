package kubeburner

import (
	"context"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/grader"
)

// snapshotEvaluator adds the native batch verdict to standard SLA and check grading.
type snapshotEvaluator struct{}

func (snapshotEvaluator) Evaluate(_ context.Context, tr core.TestRequirement, res core.TestResult) ([]core.Verdict, error) {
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
	// Measurability (which metrics kube-burner's volumeSnapshotLatency emits) is now
	// data — the catalog's measured_by — so the generic grader handles skips and
	// when-scoped bar selection (ADR-0013).
	out := []core.Verdict{batch}
	out = append(out, grader.GradeSLAs(tr, res)...)
	out = append(out, grader.GradeChecks(tr, res)...)
	return out, nil
}
