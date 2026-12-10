package report

import (
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"sort"
	"strconv"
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
:root{color-scheme:light dark;font-family:system-ui,sans-serif}body{max-width:1250px;margin:2rem auto;padding:0 1rem;line-height:1.5}h1{margin-bottom:.25rem}.notice{padding:.75rem 1rem;border-left:4px solid #52606d;background:color-mix(in srgb,currentColor 7%,Canvas)}.run{margin:2rem 0 3rem}.run h2{border-bottom:1px solid #8886;padding-bottom:.35rem}.metadata{display:grid;grid-template-columns:max-content 1fr;gap:.25rem 1rem}.metadata dt{font-weight:650}.metadata dd{margin:0;overflow-wrap:anywhere}.summary{display:flex;flex-wrap:wrap;gap:.5rem 1.25rem;margin:1.25rem 0}table{border-collapse:collapse;width:100%;table-layout:fixed}th,td{border:1px solid #8886;padding:.7rem;text-align:left;vertical-align:top}th{background:Canvas}th:first-child,td:first-child{width:17%}th:nth-child(2),td:nth-child(2){width:15%}th:nth-child(3),td:nth-child(3){width:43%}tbody tr.pass{background:#e8f5e9;color:#174b24}tbody tr.fail{background:#fff8e1;color:#5d4800}tbody tr.skip{background:#fff0e5;color:#743600}tbody tr.error{background:#ffebee;color:#781e27}.status{font-weight:700}.status.pass{color:#176b35}.status.fail{color:#8a6500}.status.skip{color:#a84b00}.status.error{color:#9b2424}.details{margin:0;padding-left:1.2rem}.details li+li{margin-top:.25rem}.parameter-list summary{cursor:pointer;font-weight:600}.parameter-list[open] summary{margin-bottom:.35rem}.empty{color:GrayText;font-style:italic}@media(prefers-color-scheme:dark){tbody tr.pass{background:#17381e;color:#d8f4dc}tbody tr.fail{background:#403719;color:#ffedaf}tbody tr.skip{background:#472919;color:#ffd8bc}tbody tr.error{background:#471d22;color:#ffd9dd}.status.pass{color:#91d69b}.status.fail{color:#ffd95a}.status.skip{color:#ffb076}.status.error{color:#ff9aa5}}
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
<dt>Storage classes</dt><dd>{{if .StorageClasses}}{{.StorageClasses}}{{else}}—{{end}}</dd>
</dl>
<div class="summary" aria-label="Run summary">
<span>Verdict items: {{.Summary.Total}}</span><span>Passed: {{.Summary.Pass}}</span><span>Failed: {{.Summary.Fail}}</span><span>Skipped: {{.Summary.Skip}}</span><span>Errors: {{.Summary.Error}}</span><span>Certified level: {{.Summary.CertifiedLevel}}</span>
</div>
<table>
<thead><tr><th scope="col">Test requirement</th><th scope="col">Outcome</th><th scope="col">Reason</th><th scope="col">User-supplied parameters</th></tr></thead>
<tbody>
{{range .Rows}}<tr class="{{.Category}}"><th scope="row">{{.Label}}</th><td><span class="status {{.Category}}">{{.Outcome}}</span></td><td>{{if .Details}}<ul class="details">{{range .Details}}<li>{{.}}</li>{{end}}</ul>{{else}}<span class="empty">No additional details.</span>{{end}}</td><td>{{if .Parameters}}{{if .CollapseParameters}}<details class="parameter-list"><summary>Show all {{len .Parameters}} parameters</summary><ul class="details">{{range .Parameters}}<li>{{.}}</li>{{end}}</ul></details>{{else}}<ul class="details">{{range .Parameters}}<li>{{.}}</li>{{end}}</ul>{{end}}{{else}}<span class="empty">—</span>{{end}}</td></tr>{{else}}<tr><td colspan="4" class="empty">No test requirements are present in this report.</td></tr>{{end}}
</tbody>
</table>
</section>{{end}}</body>
</html>
`))

type htmlReportData struct {
	Runs []htmlReportRun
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
	Summary        core.Summary
	Rows           []htmlReportRow
}

type htmlFinalRun struct {
	PartID         string
	Status         core.RunStatus
	StartedAt      string
	EndedAt        string
	HarnessVersion string
	Backend        string
	StorageClasses []string
	ToolVersions   []core.ToolVersion
	Summary        core.Summary
	Executions     []core.RunExecution
	Verdicts       []core.Verdict
}

type htmlToolVersion struct {
	Label   string
	Version string
}

type htmlReportRow struct {
	Label              string
	Outcome            string
	Category           string
	Details            []string
	Parameters         []string
	CollapseParameters bool
	hasPass            bool
	hasSLAFail         bool
	hasCheckFail       bool
	hasTestFail        bool
	hasOtherFail       bool
	hasSkip            bool
	hasError           bool
}

// WriteHTML renders one row per TR execution and preserves each graded item's outcome.
func WriteHTML(w io.Writer, r core.Report) error {
	if r.Status != core.RunStatusComplete {
		return fmt.Errorf("HTML report is generated only for completed runs")
	}
	parts := htmlRunParts(r)
	data := htmlReportData{}
	runCount := len(r.Composition.Parts)
	if runCount == 0 {
		runCount = r.Composition.PartsCount
	}
	if len(parts) > 0 {
		parts[0].ToolVersions = toolVersionsFromJUnitMetadata(runProperties(r))
	}
	for _, part := range parts {
		label := fmt.Sprintf("Final report (%d run(s))", runCount)
		if runCount == 0 {
			label = "Final report"
		}
		versions := make([]htmlToolVersion, 0, len(part.ToolVersions))
		for _, tool := range part.ToolVersions {
			versions = append(versions, htmlToolVersion{Label: toolLabel(tool.Name), Version: tool.Version})
		}
		data.Runs = append(data.Runs, htmlReportRun{
			Label:          label,
			RunID:          part.PartID,
			Status:         part.Status,
			StartedAt:      formatRunTime(part.StartedAt),
			EndedAt:        formatRunTime(part.EndedAt),
			HarnessVersion: part.HarnessVersion,
			Backend:        part.Backend,
			StorageClasses: strings.Join(part.StorageClasses, ", "),
			ToolVersions:   versions,
			Summary:        part.Summary,
			Rows:           buildHTMLRows(part.Executions, part.Verdicts),
		})
	}
	return htmlReportTemplate.Execute(w, data)
}

func htmlRunParts(r core.Report) []htmlFinalRun {
	part := htmlFinalRun{
		PartID: r.RunID, Status: r.Status, Backend: r.Environment.Platform.Backend,
		Summary: r.Summary, Executions: r.Executions, Verdicts: r.Verdicts,
		StorageClasses: storageClassNames(&r),
	}
	if len(r.Composition.Parts) > 0 {
		part.StartedAt = firstRunStart(r.Composition.Parts)
		part.EndedAt = lastRunEnd(r.Composition.Parts)
		for _, run := range r.Composition.Parts {
			if run.HarnessVersion != "" {
				part.HarnessVersion = run.HarnessVersion
			}
			if part.Backend == "" && run.Backend != "" {
				part.Backend = run.Backend
			}
			part.StorageClasses = append(part.StorageClasses, run.StorageClasses...)
		}
	}
	part.StorageClasses = sortedUnique(part.StorageClasses)
	return []htmlFinalRun{part}
}

func toolVersionsFromJUnitMetadata(properties *juProps) []core.ToolVersion {
	type toolKey struct{ part, tool int }
	versions := map[toolKey]*core.ToolVersion{}
	const prefix = "harness.composition.part."
	for _, property := range properties.Property {
		if !strings.HasPrefix(property.Name, prefix) {
			continue
		}
		path := strings.Split(strings.TrimPrefix(property.Name, prefix), ".")
		if len(path) != 4 || path[1] != "tool_versions" {
			continue
		}
		partIndex, partErr := strconv.Atoi(path[0])
		toolIndex, toolErr := strconv.Atoi(path[2])
		if partErr != nil || toolErr != nil {
			continue
		}
		key := toolKey{part: partIndex, tool: toolIndex}
		version := versions[key]
		if version == nil {
			version = &core.ToolVersion{}
			versions[key] = version
		}
		switch path[3] {
		case "name":
			version.Name = property.Value
		case "version":
			version.Version = property.Value
		case "source":
			version.Source = property.Value
		}
	}
	keys := make([]toolKey, 0, len(versions))
	for key := range versions {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].part == keys[j].part {
			return keys[i].tool < keys[j].tool
		}
		return keys[i].part < keys[j].part
	})
	result := make([]core.ToolVersion, 0, len(keys))
	for _, key := range keys {
		version := versions[key]
		if version.Name != "" && version.Version != "" {
			result = append(result, *version)
		}
	}
	return uniqueToolVersions(result)
}

func uniqueToolVersions(versions []core.ToolVersion) []core.ToolVersion {
	seen := map[string]bool{}
	unique := make([]core.ToolVersion, 0, len(versions))
	for _, version := range versions {
		key := version.Name + "\x00" + version.Version
		if !seen[key] {
			seen[key] = true
			unique = append(unique, version)
		}
	}
	sort.Slice(unique, func(i, j int) bool {
		if unique[i].Name == unique[j].Name {
			return unique[i].Version < unique[j].Version
		}
		return unique[i].Name < unique[j].Name
	})
	return unique
}

func firstRunStart(parts []core.RunPart) string {
	for _, part := range parts {
		if part.StartedAt != "" {
			return part.StartedAt
		}
	}
	return ""
}

func lastRunEnd(parts []core.RunPart) string {
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i].EndedAt != "" {
			return parts[i].EndedAt
		}
	}
	return ""
}

func formatRunTime(value string) string {
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return parsed.UTC().Format("2006-01-02 15:04:05 UTC")
	}
	return value
}

func toolLabel(name string) string {
	switch name {
	case "virtbench":
		return "VirtBench"
	case "kube-burner":
		return "kube-burner"
	case "kube-burner-ocp":
		return "kube-burner-ocp"
	default:
		return name
	}
}

func buildHTMLRows(executions []core.RunExecution, verdicts []core.Verdict) []htmlReportRow {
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
		row.addOutcome(v.Outcome, v.Item)
		detail := outcomeName(v.Outcome, v.Item) + " — " + v.Item
		if why := verdictDetail(v); why != "" {
			detail += ": " + why
		}
		row.Details = append(row.Details, detail)
	}
	for _, execution := range executions {
		key := core.ExecutionKey{TR: execution.TR, Variant: execution.Variant, Scenario: execution.Scenario}
		row := rowFor(key)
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

func (row *htmlReportRow) addOutcome(outcome core.Outcome, item string) {
	switch outcome {
	case core.OutcomePass:
		row.hasPass = true
	case core.OutcomeFail:
		switch {
		case strings.HasPrefix(item, "sla:"):
			row.hasSLAFail = true
		case strings.HasPrefix(item, "check:"):
			row.hasCheckFail = true
		case strings.HasPrefix(item, "native:"):
			row.hasTestFail = true
		default:
			row.hasOtherFail = true
		}
	case core.OutcomeSkip:
		row.hasSkip = true
	default:
		row.hasError = true
	}
}

func (row *htmlReportRow) setOutcome() {
	switch {
	case row.hasError:
		row.Category, row.Outcome = "error", "Error / incomplete"
	case row.hasSLAFail || row.hasCheckFail || row.hasTestFail || row.hasOtherFail:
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
	count := 0
	for _, failed := range []bool{row.hasSLAFail, row.hasCheckFail, row.hasTestFail, row.hasOtherFail} {
		if failed {
			count++
		}
	}
	if count > 1 {
		return "Failed"
	}
	switch {
	case row.hasSLAFail:
		return "SLA failed"
	case row.hasCheckFail:
		return "Check failed"
	case row.hasTestFail:
		return "Test failed"
	default:
		return "Failed"
	}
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
		value := string(parameter.Value)
		if len(parameter.Value) > 0 && parameter.Value[0] == '"' {
			var text string
			if err := json.Unmarshal(parameter.Value, &text); err == nil {
				value = text
			}
		}
		lines = append(lines, parameter.Name+" = "+value)
	}
	return lines
}
