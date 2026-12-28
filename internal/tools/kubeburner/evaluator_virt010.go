package kubeburner

import (
	"context"
	"fmt"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/grader"
)

type virt010Evaluator struct{}

func (virt010Evaluator) Evaluate(ctx context.Context, tr core.TestRequirement, res core.TestResult) ([]core.Verdict, error) {
	verdicts, err := (snapshotEvaluator{}).Evaluate(ctx, tr, res)
	if err != nil {
		return nil, err
	}
	item := grader.SLAItem(core.SLA{Metric: MetricSnapshotReadyTime, Percentile: "p99"})
	for i := range verdicts {
		verdict := &verdicts[i]
		if verdict.Item == item && (verdict.Outcome == core.OutcomePass || verdict.Outcome == core.OutcomeFail) {
			checkSnapshotP99Evidence(verdict, res.Metrics)
		}
	}
	return verdicts, nil
}

func checkSnapshotP99Evidence(verdict *core.Verdict, metrics []core.Metric) {
	samples, err := completeSnapshotSampleCount(metrics)
	if err != nil {
		verdict.Outcome = core.OutcomeError
		verdict.Actual = ""
		verdict.Reason = err.Error()
		return
	}
	if samples >= minP99SnapshotSamples {
		return
	}
	if verdict.Reason != "" {
		verdict.Reason += "; "
	}
	verdict.Reason += fmt.Sprintf("small sample: p99 based on %d snapshots", int(samples))
}

func completeSnapshotSampleCount(metrics []core.Metric) (float64, error) {
	var requested, ready, measured float64
	for _, metric := range metrics {
		switch metric.Name {
		case MetricSnapshotRequestedCount:
			requested = metric.Value
		case MetricSnapshotReadyCount:
			ready = metric.Value
		case MetricSnapshotMeasuredCount:
			measured = metric.Value
		}
	}
	// Passing job summaries can imply readiness, but only raw samples prove
	// the p99 covers every requested snapshot.
	if requested < 1 || ready != requested || measured != requested {
		return 0, fmt.Errorf("incomplete snapshot latency evidence: requested %g, ready %g, measured %g", requested, ready, measured)
	}
	return measured, nil
}
