package grader

import (
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"testing"
)

func TestThresholdRequiresObservedConditions(t *testing.T) {
	tr := core.TestRequirement{ID: "TR", Params: map[string]any{"num_vms": 100, "profile": "load-80"}, SLAs: []core.SLA{{Metric: "duration"}}, Bars: []core.SLA{{Metric: "duration", Unit: "s", Operator: "<", Value: f64(60), When: map[string]any{"num_vms": 100, "profile": "load-80"}}}}
	for _, tc := range []struct {
		name     string
		observed map[string]any
		want     core.Outcome
	}{
		{"missing", nil, core.OutcomeError},
		{"partial", map[string]any{"num_vms": 100}, core.OutcomeError},
		{"smaller", map[string]any{"num_vms": 2, "profile": "load-80"}, core.OutcomeError},
		{"larger", map[string]any{"num_vms": 101, "profile": "load-80"}, core.OutcomeError},
		{"wrong profile", map[string]any{"num_vms": 100, "profile": "idle"}, core.OutcomeError},
		{"matching", map[string]any{"num_vms": float64(100), "profile": "load-80"}, core.OutcomePass},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vs := GradeSLAs(tr, core.TestResult{ObservedParams: tc.observed, Native: core.OutcomePass, Metrics: []core.Metric{{Name: "duration", Value: 30, Unit: "s"}}})
			if len(vs) != 1 || vs[0].Outcome != tc.want {
				t.Fatalf("%+v", vs)
			}
		})
	}
}

func TestFailedWorkloadCannotPassMetricsOrChecks(t *testing.T) {
	tr := core.TestRequirement{ID: "TR", SLAs: []core.SLA{{Metric: "duration"}}, Bars: []core.SLA{{Metric: "duration", Operator: "<", Value: f64(60)}}, Checks: []core.Check{{ID: "complete", Kind: core.CheckCapability}}}
	for _, native := range []core.Outcome{core.OutcomeFail, core.OutcomeError, core.OutcomeSkip, "invalid"} {
		res := core.TestResult{Native: native, Metrics: []core.Metric{{Name: "duration", Value: 1}}, Checks: map[string]core.Outcome{"complete": core.OutcomePass}}
		for _, v := range append(GradeSLAs(tr, res), GradeChecks(tr, res)...) {
			if v.Outcome == core.OutcomePass {
				t.Errorf("native=%s: %+v", native, v)
			}
		}
	}
}
