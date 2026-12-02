package report

import (
	"html/template"
	"io"
	"sort"
	"strings"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

var htmlReportTemplate = template.Must(template.New("report").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Certification report {{.RunID}}</title>
<style>
:root{color-scheme:light dark;font-family:system-ui,sans-serif}body{max-width:1200px;margin:2rem auto;padding:0 1rem;line-height:1.5}h1{margin-bottom:.25rem}.meta{color:GrayText;margin-top:0}.summary{display:flex;flex-wrap:wrap;gap:.5rem 1.25rem;margin:1.5rem 0}table{border-collapse:collapse;width:100%;table-layout:fixed}th,td{border:1px solid #8886;padding:.65rem;text-align:left;vertical-align:top}th:first-child,td:first-child{width:18%}th{position:sticky;top:0;background:Canvas}th.pass{background:#176b35;color:#fff}th.fail{background:#8a6500;color:#fff}th.skip{background:#a84b00;color:#fff}th.error{background:#9b2424;color:#fff}.item{margin:.25rem 0;padding:.4rem;border-radius:.3rem;background:color-mix(in srgb, currentColor 8%, Canvas)}.item strong{display:block}.detail{font-size:.9em;white-space:pre-wrap;overflow-wrap:anywhere}.empty{color:GrayText;font-style:italic}
</style>
</head>
<body>
<h1>Certification report</h1>
<p class="meta">Run {{.RunID}} · Status: {{.Status}} · Health: {{.Health}}</p>
<div class="summary" aria-label="Report summary">
<span>TR items: {{.Summary.Total}}</span><span>Passed: {{.Summary.Pass}}</span><span>SLA failed: {{.Summary.Fail}}</span><span>Skipped: {{.Summary.Skip}}</span><span>Errors: {{.Summary.Error}}</span><span>Certified level: {{.Summary.CertifiedLevel}}</span>
</div>
<table>
<thead><tr><th scope="col">Test requirement</th><th scope="col" class="pass">Passed</th><th scope="col" class="fail">SLA failed</th><th scope="col" class="skip">Skipped</th><th scope="col" class="error">Error / incomplete</th></tr></thead>
<tbody>
{{range .Rows}}<tr><th scope="row">{{.Label}}</th>
{{range .Cells}}<td>{{if .}}<ul>{{range .}}<li class="item"><strong>{{.Item}}</strong>{{if .Detail}}<div class="detail">{{.Detail}}</div>{{end}}</li>{{end}}</ul>{{else}}<span class="empty">—</span>{{end}}</td>{{end}}
</tr>{{else}}<tr><td colspan="5" class="empty">No test requirements are present in this report.</td></tr>{{end}}
</tbody>
</table>
</body>
</html>
`))

type htmlReportData struct {
	RunID   string
	Status  core.RunStatus
	Health  core.RunHealth
	Summary core.Summary
	Rows    []htmlReportRow
}

type htmlReportRow struct {
	Label string
	Cells [4][]htmlReportItem
}

type htmlReportItem struct {
	Item   string
	Detail string
}

// WriteHTML renders one row per TR execution and preserves each graded item's outcome.
func WriteHTML(w io.Writer, r core.Report) error {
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
	for _, v := range r.Verdicts {
		index := outcomeColumn(v.Outcome)
		item := htmlReportItem{Item: v.Item, Detail: verdictDetail(v)}
		row := rowFor(core.ExecutionKey{TR: v.TR, Variant: v.Variant, Scenario: v.Scenario})
		row.Cells[index] = append(row.Cells[index], item)
	}
	for _, execution := range r.Executions {
		key := core.ExecutionKey{TR: execution.TR, Variant: execution.Variant, Scenario: execution.Scenario}
		row := rowFor(key)
		if rowHasItems(row) {
			continue
		}
		row.Cells[3] = append(row.Cells[3], htmlReportItem{Item: "Test did not complete", Detail: execution.Reason})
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
	data := htmlReportData{RunID: r.RunID, Status: r.Status, Health: r.Health, Summary: r.Summary}
	for _, key := range keys {
		data.Rows = append(data.Rows, *rowsByKey[key])
	}
	return htmlReportTemplate.Execute(w, data)
}

func outcomeColumn(outcome core.Outcome) int {
	switch outcome {
	case core.OutcomePass:
		return 0
	case core.OutcomeFail:
		return 1
	case core.OutcomeSkip:
		return 2
	default:
		return 3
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

func rowHasItems(row *htmlReportRow) bool {
	for _, cell := range row.Cells {
		if len(cell) > 0 {
			return true
		}
	}
	return false
}
