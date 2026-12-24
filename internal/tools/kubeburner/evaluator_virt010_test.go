package kubeburner

import (
	"strings"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

func TestTR010SampleWarningPreservesSLAGrading(t *testing.T) {
	bar := 25.0
	tr := core.TestRequirement{
		ID:             "TR-VIRT-010",
		AutomationTool: "kube-burner",
		SLAs:           []core.SLA{{Metric: MetricSnapshotReadyTime, Unit: "s", Percentile: "p99", MeasuredBy: []string{"kube-burner"}}},
		Bars:           []core.SLA{{Metric: MetricSnapshotReadyTime, Operator: "<=", Value: &bar, Unit: "s", Percentile: "p99"}},
	}
	for _, tc := range []struct {
		count   int
		p99     float64
		outcome core.Outcome
		warning string
	}{
		{6, 10, core.OutcomePass, "small sample"},
		{6, 30, core.OutcomeFail, "small sample"},
		{100, 10, core.OutcomePass, ""},
		{-1, 10, core.OutcomePass, "snapshot sample count unavailable"},
	} {
		result := core.TestResult{TRID: tr.ID, Native: core.OutcomePass, Metrics: []core.Metric{
			{Name: MetricSnapshotReadyTime, Value: tc.p99, Unit: "s", Percentile: "p99"},
		}}
		if tc.count >= 0 {
			result.Metrics = append(result.Metrics, core.Metric{Name: MetricSnapshotMeasuredCount, Value: float64(tc.count), Unit: "count"})
		}
		verdicts, err := (virt010Evaluator{}).Evaluate(t.Context(), tr, result)
		if err != nil || len(verdicts) != 2 || verdicts[1].Outcome != tc.outcome {
			t.Fatalf("%+v: verdicts=%+v err=%v", tc, verdicts, err)
		}
		if reason := verdicts[1].Reason; (tc.warning == "" && reason != "") || !strings.Contains(reason, tc.warning) {
			t.Fatalf("%+v: reason=%q", tc, reason)
		}
	}
}
