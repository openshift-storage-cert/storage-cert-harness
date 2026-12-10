package report

import (
	"encoding/json"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

func v(level int, tr string, o core.Outcome) core.Verdict {
	return core.Verdict{TR: tr, Level: level, Item: "item", Outcome: o}
}

func TestBuildCertifiedLevel(t *testing.T) {
	cases := []struct {
		name     string
		verdicts []core.Verdict
		want     int
	}{
		// Today's reality: every TR is Level 2. An all-L2 pass must read as level 2,
		// not 0 (L1 is a separate external suite, not tested here).
		{"l2 only pass", []core.Verdict{v(2, "A", core.OutcomePass)}, 2},
		{"l2 fail", []core.Verdict{v(2, "A", core.OutcomeFail)}, 0},
		{"l2 pass, l3 fail", []core.Verdict{
			v(2, "B", core.OutcomePass), v(3, "C", core.OutcomeFail),
		}, 2},
		{"l2 error blocks", []core.Verdict{v(2, "A", core.OutcomeError)}, 0},
		{"l2 all skip is not earned", []core.Verdict{v(2, "A", core.OutcomeSkip)}, 0},
		{"untested lower level does not block", []core.Verdict{
			v(2, "A", core.OutcomeSkip), v(3, "B", core.OutcomePass),
		}, 3},
		{"l2 pass despite a skip sibling", []core.Verdict{
			v(2, "A", core.OutcomePass), v(2, "A", core.OutcomeSkip),
		}, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := Build("run", "2.0", core.Provenance{}, c.verdicts)
			if r.Summary.CertifiedLevel != c.want {
				t.Fatalf("certified level = %d, want %d (levels=%+v)", r.Summary.CertifiedLevel, c.want, r.Levels)
			}
		})
	}
}

func TestNewRunningPreservesExplicitUserParameters(t *testing.T) {
	selected := []core.RunExecution{{
		TR: "TR-001",
		UserParameters: FormatUserParameters(map[string]any{
			"replicas": 5,
			"password": "provided-value",
			"settings": map[string]any{"api_token": "also-private", "mode": "fast"},
		}),
	}}
	r := NewRunning("run", "2.0", core.Provenance{}, selected, "initial", "")
	params := map[string]string{}
	for _, parameter := range r.Executions[0].UserParameters {
		params[parameter.Name] = string(parameter.Value)
	}
	if params["replicas"] != "5" || params["password"] != `"provided-value"` {
		t.Fatalf("explicit values were not preserved: %+v", params)
	}
	if params["settings"] != `{"api_token":"also-private","mode":"fast"}` {
		t.Fatalf("nested parameter was not formatted as JSON: %+v", params)
	}
}

func TestMergeExecutionsUsesLatestUserParameters(t *testing.T) {
	base := []core.RunExecution{
		{TR: "TR-001", State: core.ExecutionAborted, UserParameters: core.UserParameterList{{Name: "replicas", Value: json.RawMessage("5")}}},
		{TR: "TR-002", State: core.ExecutionAborted, UserParameters: core.UserParameterList{{Name: "replicas", Value: json.RawMessage("3")}}},
	}
	next := []core.RunExecution{{TR: "TR-001", State: core.ExecutionCompleted}}

	got := mergeExecutions(base, next)
	if len(got) != 2 {
		t.Fatalf("got %d executions, want 2", len(got))
	}
	if got[0].TR != "TR-001" || len(got[0].UserParameters) != 0 {
		t.Fatalf("latest empty parameters were not preserved: %+v", got[0])
	}
	if got[1].TR != "TR-002" || got[1].UserParameters[0].Name != "replicas" || string(got[1].UserParameters[0].Value) != "3" {
		t.Fatalf("execution absent from latest snapshot was not retained: %+v", got[1])
	}
}

func TestRunExecutionReadsLegacyUserParameterObjects(t *testing.T) {
	var execution core.RunExecution
	if err := json.Unmarshal([]byte(`{"tr":"TR-001","state":"aborted","user_parameters":{"replicas":5,"mode":"fast"}}`), &execution); err != nil {
		t.Fatal(err)
	}
	if len(execution.UserParameters) != 2 || execution.UserParameters[0].Name != "mode" || string(execution.UserParameters[0].Value) != `"fast"` || execution.UserParameters[1].Name != "replicas" || string(execution.UserParameters[1].Value) != "5" {
		t.Fatalf("legacy parameters did not decode into typed values: %+v", execution.UserParameters)
	}
}
