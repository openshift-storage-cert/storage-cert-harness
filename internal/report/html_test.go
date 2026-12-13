package report

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

func TestWriteHTMLGroupsItemsByTRAndOutcome(t *testing.T) {
	r := core.Report{
		RunID:   "html-test",
		Status:  core.RunStatusComplete,
		Summary: core.Summary{Total: 5, Pass: 1, Fail: 2, Skip: 1, Error: 1},
		Executions: []core.RunExecution{
			{TR: "TR-001", State: core.ExecutionAborted, Reason: "tool stopped", UserParameters: core.UserParameterList{{Name: "num_vms", Value: json.RawMessage("100")}}},
			{TR: "TR-004", State: core.ExecutionAborted, Reason: "stopped after partial output"},
		},
		Verdicts: []core.Verdict{
			{TR: "TR-002", Variant: "large", Scenario: "under-pressure", Item: "sla:latency", Outcome: core.OutcomePass},
			{TR: "TR-002", Variant: "large", Scenario: "under-pressure", Item: "check:<script>", Outcome: core.OutcomeFail, Reason: "<unsafe>"},
			{TR: "TR-003", Item: "check:capacity", Outcome: core.OutcomeSkip, Expected: "ready", Actual: "pending"},
			{TR: "TR-004", Item: "sla:throughput", Outcome: core.OutcomeError, Reason: "measurement recorded", Actual: "84 MiB/s"},
			{TR: "TR-005", Item: "sla:read_throughput", Outcome: core.OutcomeFail, Reason: "below limit", Expected: ">= 500 MiB/s", Actual: "420 MiB/s"},
		},
	}
	var output strings.Builder
	if err := WriteHTML(&output, r); err != nil {
		t.Fatal(err)
	}
	html := output.String()
	for _, want := range []string{
		"TR-001", "tool stopped", "No verdict was produced; execution aborted", "num_vms = 100",
		"TR-002 [large] · under-pressure", "sla:latency", "Check failed — check:&lt;script&gt;", "&lt;unsafe&gt;",
		"TR-003", "Expected: ready · Actual: pending", "TR-004", "Error / incomplete",
		"measurement recorded · Actual: 84 MiB/s", "Execution did not complete; execution aborted: stopped after partial output",
		"TR-005", "SLA failed — sla:read_throughput",
		"Actual: 420 MiB/s", "Failed: 2", "Verdict items: 5",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("HTML missing %q: %s", want, html)
		}
	}
	if strings.Contains(html, "<script>") {
		t.Fatalf("HTML did not escape report content: %s", html)
	}
	if strings.Count(html, "<tr class=") != 5 {
		t.Fatalf("expected one row per TR execution, got %d rows: %s", strings.Count(html, "<tr class="), html)
	}
}

func TestWriteHTMLPassTakesPrecedenceOverSkip(t *testing.T) {
	r := core.Report{
		Status: core.RunStatusComplete,
		Verdicts: []core.Verdict{
			{TR: "TR-006", Item: "sla:latency", Outcome: core.OutcomePass},
			{TR: "TR-006", Item: "check:manual", Outcome: core.OutcomeSkip},
		},
	}
	var output strings.Builder
	if err := WriteHTML(&output, r); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), `<tr class="pass"><th scope="row">TR-006</th>`) {
		t.Fatalf("mixed pass/skip execution should be shown as passed: %s", output.String())
	}
}

func TestWriteHTMLShowsRunningExecutions(t *testing.T) {
	r := core.Report{Status: core.RunStatusRunning, Executions: []core.RunExecution{
		{TR: "TR-QUEUED", State: core.ExecutionQueued},
		{TR: "TR-RUNNING", State: core.ExecutionRunning},
	}, Verdicts: []core.Verdict{{TR: "TR-RUNNING", Item: "sla:latency", Outcome: core.OutcomeFail}}}
	var output strings.Builder
	if err := WriteHTML(&output, r); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<dd>running</dd>", "Certification eligibility: Pending", ">Queued</span>", ">Running</span>", "Results below may be from a previous attempt", "Verdict counts may include results from previous attempts"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("HTML missing %q", want)
		}
	}
}

func TestWriteHTMLShowsCertificationIncidentsAndHidesMarkedParameters(t *testing.T) {
	showSecret := false
	r := core.Report{
		RunID: "incident-report", Status: core.RunStatusComplete,
		Summary: core.Summary{Total: 1, Pass: 1, CertifiedLevel: 3},
		Executions: []core.RunExecution{{
			TR: "TR-001", State: core.ExecutionCompleted,
			UserParameters: core.UserParameterList{{Name: "vm_password", Value: json.RawMessage(`"actual-secret"`), ShowInClearText: &showSecret}},
		}},
		Verdicts: []core.Verdict{{TR: "TR-001", Item: "sla:boot", Outcome: core.OutcomePass}},
		Incidents: []core.Incident{{
			ID: "provision-stall", Type: "stall", TR: "TR-001", Stage: "provision",
			Message: "worker did not become ready", BlocksCertification: true,
		}},
	}
	var output strings.Builder
	if err := WriteHTML(&output, r); err != nil {
		t.Fatal(err)
	}
	html := output.String()
	for _, want := range []string{"Health: degraded", "Certification eligibility: Not certifiable", "Blocks certification: worker did not become ready", "VALUE_HIDDEN"} {
		if !strings.Contains(html, want) {
			t.Errorf("HTML missing %q", want)
		}
	}
	if strings.Contains(html, "actual-secret") {
		t.Fatalf("HTML exposed a parameter marked as hidden: %s", html)
	}
}

func TestWriteHTMLUsesFinalMergedReportWithoutCopyingPerRunResults(t *testing.T) {
	first := core.Report{
		RunID: "run-a", Status: core.RunStatusPartial,
		Executions: []core.RunExecution{{TR: "TR-001", State: core.ExecutionCompleted, UserParameters: core.UserParameterList{{Name: "num_vms", Value: json.RawMessage("100")}}}},
		Verdicts:   []core.Verdict{{TR: "TR-001", Item: "sla:latency", Outcome: core.OutcomeFail, Reason: "first run failed"}},
		Environment: core.Environment{Platform: core.Platform{
			Backend:        "backend-a",
			OCPVersion:     "4.22",
			CNVVersion:     "4.21",
			CSIDriver:      core.CSIDriverInfo{Name: "csi.example", Version: "1.2"},
			StorageClasses: []core.StorageClassInfo{{Name: "class-a", UnderTest: true}},
		}},
		Composition: core.RunComposition{Parts: []core.RunPart{{
			PartID: "run-a", Kind: "initial", StartedAt: "2026-12-01T10:00:00Z", Status: core.RunStatusPartial,
			Metadata: &core.RunMetadata{
				HarnessVersion: "1.2.3", Backend: "backend-a", StorageClasses: []string{"class-a"},
				ToolVersions: []core.ToolVersion{{Name: "virtbench", Version: "v2.0.0"}},
			},
		}}},
	}
	second := core.Report{
		RunID: "run-b", Status: core.RunStatusComplete,
		Executions:  []core.RunExecution{{TR: "TR-001", State: core.ExecutionCompleted}},
		Verdicts:    []core.Verdict{{TR: "TR-001", Item: "sla:latency", Outcome: core.OutcomePass, Reason: "retry passed"}},
		Environment: core.Environment{Platform: core.Platform{Backend: "backend-b", StorageClasses: []core.StorageClassInfo{{Name: "class-a", UnderTest: true}}}},
		Composition: core.RunComposition{Parts: []core.RunPart{{
			PartID: "run-b", Kind: "resume", StartedAt: "2026-12-02T10:00:00Z", Status: core.RunStatusComplete,
			Metadata: &core.RunMetadata{HarnessVersion: "1.2.4", Backend: "backend-b", StorageClasses: []string{"class-a"}},
		}}},
	}
	merged, err := Merge(first, second)
	if err != nil {
		t.Fatal(err)
	}

	var output strings.Builder
	if err := WriteHTML(&output, merged); err != nil {
		t.Fatal(err)
	}
	html := output.String()
	for _, want := range []string{
		"Run 1", "Run 2", "Report (2 run(s))", "run-a", "1.2.3", "1.2.4", "backend-a", "backend-b", "class-a", "virtbench: v2.0.0", "Shared environment", "Environment details may be carried forward", "<dd>4.22</dd>", "<dd>4.21</dd>", "<dd>csi.example</dd>",
		"Passed — sla:latency: retry passed", "retry passed",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("continued report HTML missing %q: %s", want, html)
		}
	}
	if strings.Contains(html, "first run failed") || strings.Count(html, "<table>") != 1 {
		t.Fatalf("final HTML should contain one aggregate result table: %s", html)
	}
}

func TestWriteHTMLUsesAggregateForLegacyComposedReports(t *testing.T) {
	r := core.Report{
		RunID: "legacy-composed", Status: core.RunStatusComplete,
		Composition: core.RunComposition{Parts: []core.RunPart{
			{PartID: "old-run-a", Status: core.RunStatusPartial},
			{PartID: "new-run-b", Status: core.RunStatusComplete},
		}},
		Executions: []core.RunExecution{{TR: "TR-001", State: core.ExecutionCompleted}},
		Verdicts:   []core.Verdict{{TR: "TR-001", Item: "check:legacy", Outcome: core.OutcomeFail, Reason: "retained aggregate result"}},
	}
	var output strings.Builder
	if err := WriteHTML(&output, r); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "Report (2 run(s))") || !strings.Contains(output.String(), "retained aggregate result") {
		t.Fatalf("legacy composed report should retain its aggregate results: %s", output.String())
	}
}
