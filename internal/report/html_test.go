package report

import (
	"strings"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

func TestWriteHTMLGroupsItemsByTRAndOutcome(t *testing.T) {
	r := core.Report{
		RunID:  "html-test",
		Status: core.RunStatusPartial,
		Executions: []core.RunExecution{
			{TR: "TR-001", State: core.ExecutionAborted, Reason: "tool stopped"},
		},
		Verdicts: []core.Verdict{
			{TR: "TR-002", Variant: "large", Scenario: "under-pressure", Item: "sla:latency", Outcome: core.OutcomePass},
			{TR: "TR-002", Variant: "large", Scenario: "under-pressure", Item: "check:<script>", Outcome: core.OutcomeFail, Reason: "<unsafe>"},
			{TR: "TR-003", Item: "check:capacity", Outcome: core.OutcomeSkip, Expected: "ready", Actual: "pending"},
			{TR: "TR-004", Item: "sla:throughput", Outcome: core.OutcomeError, Reason: "measurement recorded", Actual: "84 MiB/s"},
		},
	}
	var output strings.Builder
	if err := WriteHTML(&output, r); err != nil {
		t.Fatal(err)
	}
	html := output.String()
	for _, want := range []string{
		"TR-001", "tool stopped", "TR-002 [large] · under-pressure", "sla:latency",
		"SLA failed", "check:&lt;script&gt;", "&lt;unsafe&gt;", "TR-003", "Expected: ready · Actual: pending",
		"TR-004", "Error / incomplete", "measurement recorded · Actual: 84 MiB/s",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("HTML missing %q: %s", want, html)
		}
	}
	if strings.Contains(html, "<script>") {
		t.Fatalf("HTML did not escape report content: %s", html)
	}
}
