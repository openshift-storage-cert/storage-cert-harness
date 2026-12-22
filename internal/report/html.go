package report

import (
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

var htmlReportTemplate = template.Must(template.New("report").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>CSI Certification Results</title>
<style>
:root{color-scheme:light dark;font-family:system-ui,sans-serif}body{max-width:1250px;margin:2rem auto;padding:0 1rem;line-height:1.5}h1{margin-bottom:.25rem}.notice{padding:.75rem 1rem;border-left:4px solid #52606d;background:color-mix(in srgb,currentColor 7%,Canvas)}.run{margin:2rem 0 3rem}.run h2{border-bottom:1px solid #8886;padding-bottom:.35rem}.metadata{display:grid;grid-template-columns:max-content 1fr;gap:.25rem 1rem}.metadata dt{font-weight:650}.metadata dd{margin:0;overflow-wrap:anywhere}.summary{display:flex;flex-wrap:wrap;gap:.5rem 1.25rem;margin:1.25rem 0}.incidents{margin:1rem 0;padding:.5rem 1rem;border:1px solid #a44;border-radius:.25rem}.incidents ul{margin:.35rem 0;padding-left:1.2rem}table{border-collapse:collapse;width:100%;table-layout:fixed}th,td{border:1px solid #8886;padding:.7rem;text-align:left;vertical-align:top}th{background:Canvas}th:first-child,td:first-child{width:17%}th:nth-child(2),td:nth-child(2){width:15%}th:nth-child(3),td:nth-child(3){width:43%}tbody tr.pass{background:#e8f5e9;color:#174b24}tbody tr.fail{background:#fff8e1;color:#5d4800}tbody tr.skip{background:#fff0e5;color:#743600}tbody tr.error{background:#ffebee;color:#781e27}.status{font-weight:700}.status.pass{color:#176b35}.status.fail{color:#8a6500}.status.skip{color:#a84b00}.status.error{color:#9b2424}.details{margin:0;padding-left:1.2rem}.details li+li{margin-top:.25rem}.parameter-list summary{cursor:pointer;font-weight:600}.parameter-list[open] summary{margin-bottom:.35rem}.empty{color:GrayText;font-style:italic}@media(prefers-color-scheme:dark){tbody tr.pass{background:#17381e;color:#d8f4dc}tbody tr.fail{background:#403719;color:#ffedaf}tbody tr.skip{background:#472919;color:#ffd8bc}tbody tr.error{background:#471d22;color:#ffd9dd}.status.pass{color:#91d69b}.status.fail{color:#ffd95a}.status.skip{color:#ffb076}.status.error{color:#ff9aa5}}
</style>
</head>
<body>
<h1>CSI Certification Results</h1>
<p class="notice"><strong>For informational use by the test operator.</strong> This report is not an official certification decision and does not guarantee certification.</p>
{{range .Runs}}<section class="run">
<h2>{{.Label}}</h2>
<dl class="metadata">
<dt>Run ID</dt><dd>{{.RunID}}</dd>
<dt>Status</dt><dd>{{.Status}}</dd>
<dt>Started</dt><dd>{{if .StartedAt}}{{.StartedAt}}{{else}}—{{end}}</dd>
<dt>Finished</dt><dd>{{if .EndedAt}}{{.EndedAt}}{{else}}—{{end}}</dd>
<dt>Harness version</dt><dd>{{if .HarnessVersion}}{{.HarnessVersion}}{{else}}—{{end}}</dd>
<dt>Tool versions</dt><dd>{{if .ToolVersions}}<ul class="details">{{range .ToolVersions}}<li>{{.Label}}: {{.Version}}</li>{{end}}</ul>{{else}}—{{end}}</dd>
<dt>Backend</dt><dd>{{if .Backend}}{{.Backend}}{{else}}—{{end}}</dd>
<dt>Configured storage classes</dt><dd>{{if .StorageClasses}}{{.StorageClasses}}{{else}}—{{end}}</dd>
</dl>
</section>{{end}}
<section class="run">
<h2>Shared environment</h2>
{{if gt .RunCount 1}}<p>Environment details may be carried forward from an earlier run.</p>{{end}}
<dl class="metadata">
<dt>Backend</dt><dd>{{if .Environment.Platform.Backend}}{{.Environment.Platform.Backend}}{{else}}—{{end}}</dd>
<dt>Observed storage classes</dt><dd>{{if .ObservedStorageClasses}}{{.ObservedStorageClasses}}{{else}}—{{end}}</dd>
<dt>OpenShift version</dt><dd>{{if .Environment.Platform.OCPVersion}}{{.Environment.Platform.OCPVersion}}{{else}}—{{end}}</dd>
<dt>OpenShift Virtualization version</dt><dd>{{if .Environment.Platform.CNVVersion}}{{.Environment.Platform.CNVVersion}}{{else}}—{{end}}</dd>
<dt>CSI driver</dt><dd>{{if .Environment.Platform.CSIDriver.Name}}{{.Environment.Platform.CSIDriver.Name}}{{else}}—{{end}}</dd>
<dt>CSI driver version</dt><dd>{{if .Environment.Platform.CSIDriver.Version}}{{.Environment.Platform.CSIDriver.Version}}{{else}}—{{end}}</dd>
</dl>
</section>
<section class="run">
<h2>Report ({{.RunCount}} run(s))</h2>
<dl class="metadata">
<dt>Report status</dt><dd>{{.Status}}</dd>
</dl>
<div class="summary" aria-label="Report summary">
<span>Verdict items: {{.Summary.Total}}</span><span>Passed: {{.Summary.Pass}}</span><span>Failed: {{.Summary.Fail}}</span><span>Skipped: {{.Summary.Skip}}</span><span>Errors: {{.Summary.Error}}</span><span>Certified level: {{.Summary.CertifiedLevel}}</span><span>Health: {{.Health}}</span><span>Certification eligibility: {{if eq .Status "running"}}Pending{{else if .Certifiable}}Eligible{{else}}Not certifiable{{end}}</span>
</div>
{{if eq .Status "running"}}<p>Verdict counts may include results from previous attempts while retries are in progress.</p>{{end}}
{{if .Incidents}}<div class="incidents"><strong>Run incidents</strong><ul>{{range .Incidents}}<li>{{if .BlocksCertification}}Blocks certification: {{else}}Incident: {{end}}{{.Message}}{{if .TR}} ({{.TR}}{{if .Stage}}, {{.Stage}}{{end}}){{end}}{{if .Resolved}} (resolved){{end}}</li>{{end}}</ul></div>{{end}}
{{if .Cleanup}}<h3>Cleanup</h3>{{range .Cleanup}}<section><h4>{{.TR}}{{if .Variant}} [{{.Variant}}]{{end}} ({{.ExecutionID}})</h4><p>Status: {{.Status}}</p><ul>{{range .NotDeleted}}<li>Remaining: {{.Kind}} {{.Namespace}}/{{.Name}} ({{.UID}})</li>{{end}}{{range .ExcludedFromWait}}<li>Excluded: {{.Resource.Kind}} {{.Resource.Namespace}}/{{.Resource.Name}} ({{.Resource.UID}}) — {{.Reason}}</li>{{end}}{{range .Unknown}}<li>Coverage gap: {{.}}</li>{{end}}</ul></section>{{end}}{{end}}
<table>
<thead><tr><th scope="col">Test requirement</th><th scope="col">Outcome</th><th scope="col">Reason</th><th scope="col">User-supplied parameters</th></tr></thead>
<tbody>
{{range .Rows}}<tr class="{{.Category}}"><th scope="row">{{.Label}}</th><td><span class="status {{.Category}}">{{.Outcome}}</span></td><td>{{if .Details}}<ul class="details">{{range .Details}}<li>{{.}}</li>{{end}}</ul>{{else}}<span class="empty">No additional details.</span>{{end}}</td><td>{{if .Parameters}}{{if .CollapseParameters}}<details class="parameter-list"><summary>Show all {{len .Parameters}} parameters</summary><ul class="details">{{range .Parameters}}<li>{{.}}</li>{{end}}</ul></details>{{else}}<ul class="details">{{range .Parameters}}<li>{{.}}</li>{{end}}</ul>{{end}}{{else}}<span class="empty">—</span>{{end}}</td></tr>{{else}}<tr><td colspan="4" class="empty">No test requirements are present in this report.</td></tr>{{end}}
</tbody>
</table>
</section></body>
</html>
`))

type htmlReportData struct {
	Cleanup                []core.CleanupResources
	Status                 core.RunStatus
	Environment            core.Environment
	RunCount               int
	ObservedStorageClasses string
	Runs                   []htmlReportRun
	Summary                core.Summary
	Health                 core.RunHealth
	Certifiable            bool
	Incidents              []htmlReportIncident
	Rows                   []htmlReportRow
}

type htmlReportRun struct {
	Label          string
	RunID          string
	Status         core.RunStatus
	StartedAt      string
	EndedAt        string
	HarnessVersion string
	Backend        string
	StorageClasses string
	ToolVersions   []htmlToolVersion
}

type htmlToolVersion struct {
	Label   string
	Version string
}

type htmlReportIncident struct {
	Message             string
	TR                  string
	Stage               string
	Resolved            bool
	BlocksCertification bool
}

type htmlReportRow struct {
	Label              string
	Outcome            string
	Category           string
	Details            []string
	Parameters         []string
	CollapseParameters bool
	hasPass            bool
	failures           map[string]struct{}
	hasSkip            bool
	hasError           bool
	pending            core.ExecutionState
}

// WriteHTML renders one row per TR execution and preserves each graded item's outcome.
func WriteHTML(w io.Writer, r core.Report) error {
	RefreshLifecycle(&r)
	runCount := len(r.Composition.Parts)
	if runCount == 0 {
		runCount = r.Composition.PartsCount
	}
	if runCount == 0 {
		runCount = 1
	}
	data := htmlReportData{
		Status:                 r.Status,
		Environment:            r.Environment,
		RunCount:               runCount,
		ObservedStorageClasses: strings.Join(storageClassNames(&r), ", "),
		Runs:                   htmlRunParts(r),
		Summary:                r.Summary,
		Health:                 r.Health,
		Certifiable:            r.Certifiable,
		Incidents:              htmlReportIncidents(r.Incidents),
		Cleanup:                r.Cleanup,
		Rows:                   buildHTMLRows(r.Executions, r.Verdicts, r.Status),
	}
	return htmlReportTemplate.Execute(w, data)
}

func htmlReportIncidents(incidents []core.Incident) []htmlReportIncident {
	if len(incidents) == 0 {
		return nil
	}
	rows := make([]htmlReportIncident, 0, len(incidents))
	for _, incident := range incidents {
		rows = append(rows, htmlReportIncident{
			Message: incident.Message, TR: incident.TR, Stage: incident.Stage,
			Resolved: incident.Resolved, BlocksCertification: incident.BlocksCertification,
		})
	}
	return rows
}

func htmlRunParts(r core.Report) []htmlReportRun {
	parts := make([]htmlReportRun, 0, len(r.Composition.Parts))
	for i, part := range r.Composition.Parts {
		run := htmlReportRun{
			Label:     fmt.Sprintf("Run %d", i+1),
			RunID:     part.PartID,
			Status:    part.Status,
			StartedAt: formatRunTime(part.StartedAt),
			EndedAt:   formatRunTime(part.EndedAt),
		}
		if part.Metadata != nil {
			run.HarnessVersion = part.Metadata.HarnessVersion
			run.Backend = part.Metadata.Backend
			run.StorageClasses = strings.Join(sortedUnique(part.Metadata.StorageClasses), ", ")
			for _, tool := range uniqueToolVersions(part.Metadata.ToolVersions) {
				run.ToolVersions = append(run.ToolVersions, htmlToolVersion{Label: tool.Name, Version: tool.Version})
			}
		}
		parts = append(parts, run)
	}
	if len(parts) == 0 {
		parts = append(parts, htmlReportRun{
			Label:  "Run 1",
			RunID:  r.RunID,
			Status: r.Status,
		})
	}
	return parts
}

func uniqueToolVersions(versions []core.ToolVersion) []core.ToolVersion {
	versions = slices.Clone(versions)
	slices.SortFunc(versions, func(a, b core.ToolVersion) int {
		if nameOrder := strings.Compare(a.Name, b.Name); nameOrder != 0 {
			return nameOrder
		}
		return strings.Compare(a.Version, b.Version)
	})
	return slices.CompactFunc(versions, func(a, b core.ToolVersion) bool {
		return a.Name == b.Name && a.Version == b.Version
	})
}

func formatRunTime(value string) string {
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return parsed.UTC().Format("2006-01-02 15:04:05 UTC")
	}
	return value
}

func buildHTMLRows(executions []core.RunExecution, verdicts []core.Verdict, status core.RunStatus) []htmlReportRow {
	rowsByKey := make(map[core.ExecutionKey]*htmlReportRow)
	keys := make([]core.ExecutionKey, 0)
	rowFor := func(key core.ExecutionKey) *htmlReportRow {
		row := rowsByKey[key]
		if row != nil {
			return row
		}
		label := core.ExecutionLabel(key.TR, key.Variant)
		if key.Scenario != "" {
			label += " · " + key.Scenario
		}
		row = &htmlReportRow{Label: label}
		rowsByKey[key] = row
		keys = append(keys, key)
		return row
	}
	for _, execution := range executions {
		row := rowFor(core.ExecutionKey{TR: execution.TR, Variant: execution.Variant, Scenario: execution.Scenario})
		row.Parameters = parameterLines(execution.UserParameters)
		row.CollapseParameters = len(row.Parameters) > 3
	}
	for _, v := range verdicts {
		row := rowFor(core.ExecutionKey{TR: v.TR, Variant: v.Variant, Scenario: v.Scenario})
		label := outcomeName(v.Outcome, v.Item)
		row.addOutcome(v.Outcome, label)
		detail := label + " — " + v.Item
		if why := verdictDetail(v); why != "" {
			detail += ": " + why
		}
		row.Details = append(row.Details, detail)
	}
	for _, execution := range executions {
		key := core.ExecutionKey{TR: execution.TR, Variant: execution.Variant, Scenario: execution.Scenario}
		row := rowFor(key)
		if status == core.RunStatusRunning && (execution.State == core.ExecutionQueued || execution.State == core.ExecutionRunning) {
			row.pending = execution.State
			if len(row.Details) > 0 {
				row.Details = append([]string{"Results below may be from a previous attempt; this execution has not finished."}, row.Details...)
			}
			continue
		}
		incomplete := execution.State == core.ExecutionAborted || execution.State == core.ExecutionQueued || execution.State == core.ExecutionRunning
		if !incomplete && len(row.Details) > 0 {
			continue
		}
		row.addOutcome(core.OutcomeError, "")
		detail := "No verdict was produced"
		if len(row.Details) > 0 {
			detail = "Execution did not complete"
		}
		switch execution.State {
		case core.ExecutionAborted:
			detail += "; execution aborted"
		case core.ExecutionQueued:
			detail += "; execution remained queued"
		case core.ExecutionRunning:
			detail += "; execution was still running when the run ended"
		}
		if execution.Reason != "" {
			detail += ": " + execution.Reason
		}
		row.Details = append(row.Details, detail)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].TR != keys[j].TR {
			return keys[i].TR < keys[j].TR
		}
		if keys[i].Variant != keys[j].Variant {
			return keys[i].Variant < keys[j].Variant
		}
		return keys[i].Scenario < keys[j].Scenario
	})
	rows := make([]htmlReportRow, 0, len(keys))
	for _, key := range keys {
		row := rowsByKey[key]
		row.setOutcome()
		rows = append(rows, *row)
	}
	return rows
}

func (row *htmlReportRow) addOutcome(outcome core.Outcome, label string) {
	switch outcome {
	case core.OutcomePass:
		row.hasPass = true
	case core.OutcomeFail:
		if row.failures == nil {
			row.failures = make(map[string]struct{})
		}
		row.failures[label] = struct{}{}
	case core.OutcomeSkip:
		row.hasSkip = true
	default:
		row.hasError = true
	}
}

func (row *htmlReportRow) setOutcome() {
	switch {
	case row.pending == core.ExecutionQueued:
		row.Category, row.Outcome = "pending", "Queued"
	case row.pending == core.ExecutionRunning:
		row.Category, row.Outcome = "pending", "Running"
	case row.hasError:
		row.Category, row.Outcome = "error", "Error / incomplete"
	case len(row.failures) > 0:
		row.Category, row.Outcome = "fail", row.failureLabel()
	case row.hasPass:
		row.Category, row.Outcome = "pass", "Passed"
	case row.hasSkip:
		row.Category, row.Outcome = "skip", "Skipped"
	default:
		row.Category, row.Outcome = "pass", "Passed"
	}
}

func (row *htmlReportRow) failureLabel() string {
	if len(row.failures) == 1 {
		for label := range row.failures {
			return label
		}
	}
	return "Failed"
}

func outcomeName(outcome core.Outcome, item string) string {
	switch outcome {
	case core.OutcomePass:
		return "Passed"
	case core.OutcomeFail:
		switch {
		case strings.HasPrefix(item, "sla:"):
			return "SLA failed"
		case strings.HasPrefix(item, "check:"):
			return "Check failed"
		case strings.HasPrefix(item, "native:"):
			return "Test failed"
		default:
			return "Failed"
		}
	case core.OutcomeSkip:
		return "Skipped"
	default:
		return "Error / incomplete"
	}
}

func verdictDetail(v core.Verdict) string {
	var details []string
	if v.Reason != "" {
		details = append(details, v.Reason)
	}
	if v.Expected != "" || v.Actual != "" {
		if v.Expected != "" {
			details = append(details, "Expected: "+v.Expected)
		}
		if v.Actual != "" {
			details = append(details, "Actual: "+v.Actual)
		}
	}
	return strings.Join(details, " · ")
}

func parameterLines(params core.UserParameterList) []string {
	ordered := append(core.UserParameterList(nil), params...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Name < ordered[j].Name })
	lines := make([]string, 0, len(ordered))
	for _, parameter := range ordered {
		value := "VALUE_HIDDEN"
		if parameter.ShowInClearText == nil || *parameter.ShowInClearText {
			value = string(parameter.Value)
			if len(parameter.Value) > 0 && parameter.Value[0] == '"' {
				var text string
				if err := json.Unmarshal(parameter.Value, &text); err == nil {
					value = text
				}
			}
		}
		lines = append(lines, parameter.Name+" = "+value)
	}
	return lines
}
