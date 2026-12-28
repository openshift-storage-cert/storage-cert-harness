package kubeburner

import (
	"strings"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

func TestTR010P99RequiresCompleteSampleEvidence(t *testing.T) {
	bar := 25.0
	tr := core.TestRequirement{
		ID:             "TR-VIRT-010",
		AutomationTool: "kube-burner",
		SLAs:           []core.SLA{{Metric: MetricSnapshotReadyTime, Unit: "s", Percentile: "p99", MeasuredBy: []string{"kube-burner"}}},
		Bars:           []core.SLA{{Metric: MetricSnapshotReadyTime, Operator: "<=", Value: &bar, Unit: "s", Percentile: "p99"}},
	}
	for _, tc := range []struct {
		name      string
		requested int
		ready     int
		measured  int
		p99       float64
		outcome   core.Outcome
		reason    string
	}{
		{"complete small sample passes", 6, 6, 6, 10, core.OutcomePass, "small sample"},
		{"complete small sample can fail the SLA", 6, 6, 6, 30, core.OutcomeFail, "small sample"},
		{"complete sample at warning threshold", minP99SnapshotSamples, minP99SnapshotSamples, minP99SnapshotSamples, 10, core.OutcomePass, ""},
		{"quantile without raw samples", 100, 100, 0, 10, core.OutcomeError, "incomplete snapshot latency evidence"},
		{"only one batch measured", 100, 50, 50, 10, core.OutcomeError, "incomplete snapshot latency evidence"},
		{"duplicate samples hide a missing snapshot", 100, 99, 100, 10, core.OutcomeError, "incomplete snapshot latency evidence"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := core.TestResult{TRID: tr.ID, Native: core.OutcomePass, Metrics: []core.Metric{
				{Name: MetricSnapshotReadyTime, Value: tc.p99, Unit: "s", Percentile: "p99"},
				{Name: MetricSnapshotRequestedCount, Value: float64(tc.requested), Unit: "count"},
				{Name: MetricSnapshotReadyCount, Value: float64(tc.ready), Unit: "count"},
			}}
			if tc.measured > 0 {
				result.Metrics = append(result.Metrics, core.Metric{Name: MetricSnapshotMeasuredCount, Value: float64(tc.measured), Unit: "count"})
			}
			verdicts, err := (virt010Evaluator{}).Evaluate(t.Context(), tr, result)
			if err != nil || len(verdicts) != 2 || verdicts[1].Outcome != tc.outcome {
				t.Fatalf("verdicts=%+v err=%v, want p99 outcome %s", verdicts, err, tc.outcome)
			}
			verdict := verdicts[1]
			if (tc.reason == "" && verdict.Reason != "") || !strings.Contains(verdict.Reason, tc.reason) {
				t.Errorf("reason=%q, want %q", verdict.Reason, tc.reason)
			}
			if tc.outcome == core.OutcomeError && verdict.Actual != "" {
				t.Errorf("reported an unverified p99 as actual: %q", verdict.Actual)
			}
		})
	}
}
