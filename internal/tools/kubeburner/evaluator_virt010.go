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
	warning := snapshotSampleWarning(res)
	if warning == "" {
		return verdicts, nil
	}
	item := grader.SLAItem(core.SLA{Metric: MetricSnapshotReadyTime, Percentile: "p99"})
	for i := range verdicts {
		if verdicts[i].Item != item {
			continue
		}
		if verdicts[i].Reason != "" {
			verdicts[i].Reason += "; "
		}
		verdicts[i].Reason += warning
	}
	return verdicts, nil
}

func snapshotSampleWarning(res core.TestResult) string {
	for _, metric := range res.Metrics {
		if metric.Name == MetricSnapshotMeasuredCount {
			if metric.Value < minP99SnapshotSamples {
				return fmt.Sprintf("small sample: p99 based on %d snapshots", int(metric.Value))
			}
			return ""
		}
	}
	// Older logs or quantile-only results cannot establish a sample count.
	return "snapshot sample count unavailable"
}
