package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/config"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/registry"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/stages"
)

type variantProbe struct{ dirs []string }

func TestReportUserParametersRedactsSensitiveValues(t *testing.T) {
	tool := "sensitive-parameter-report-test"
	registry.Register(stages.ToolIntegration{Name: tool, SensitiveParameters: []string{"vm_password"}})
	tr := core.TestRequirement{
		ID: "TR-SECRET", AutomationTool: tool,
		UserParams: map[string]any{"vm_password": "private-value", "num_vms": 3},
	}

	got := ReportUserParameters(tr)
	if len(got) != 2 {
		t.Fatalf("got %d parameters, want 2", len(got))
	}
	if got[0].Name != "num_vms" || string(got[0].Value) != "3" || got[0].ShowInClearText != nil {
		t.Fatalf("ordinary parameter was not preserved with default visibility: %+v", got[0])
	}
	if got[1].Name != "vm_password" || string(got[1].Value) != `"VALUE_HIDDEN"` || got[1].ShowInClearText == nil || *got[1].ShowInClearText {
		t.Fatalf("sensitive parameter was not redacted: %+v", got[1])
	}
	if tr.UserParams["vm_password"] != "private-value" {
		t.Fatal("report formatting mutated the parameter used by the tool")
	}
	serialized, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(serialized), "private-value") {
		t.Fatal("serialized report parameters exposed the sensitive value")
	}
}

func (p *variantProbe) Run(_ context.Context, rc *core.RunCtx, bag *core.Bag, trs []core.TestRequirement) (stages.RunHandle, error) {
	if len(trs) != 1 {
		return stages.RunHandle{}, fmt.Errorf("expected isolated execution")
	}
	if _, ok := bag.Get("result"); ok {
		return stages.RunHandle{}, fmt.Errorf("bag reused")
	}
	tr := trs[0]
	p.dirs = append(p.dirs, rc.WorkDir)
	if err := os.WriteFile(filepath.Join(rc.WorkDir, "artifact"), []byte(tr.Variant), 0o600); err != nil {
		return stages.RunHandle{}, err
	}
	bag.Set("result", core.TestResult{TRID: tr.ID, ObservedParams: map[string]any{"load": tr.Params["load"]}, Metrics: []core.Metric{{Name: "latency", Value: tr.Params["load"].(float64), Unit: "s"}}})
	return stages.RunHandle{}, nil
}
func (*variantProbe) Parse(_ context.Context, _ *core.RunCtx, bag *core.Bag, _ core.LogBundle) ([]core.TestResult, error) {
	r, _ := core.GetAs[core.TestResult](bag, "result")
	return []core.TestResult{r}, nil
}

func TestVariantsRunAndGradeIndependently(t *testing.T) {
	probe := &variantProbe{}
	tool := "variant-probe"
	registry.Register(stages.ToolIntegration{Name: tool, Runner: probe, ResultParser: probe})
	// fake workload values and gates exercise conditional grading.
	small, large, gate := 10.0, 100.0, 50.0
	tr := core.TestRequirement{ID: "TR-VARIANT", AutomationTool: tool,
		Params: map[string]any{"load": small, "default": "kept"},
		SLAs:   []core.SLA{{Metric: "latency", Unit: "s"}},
		Bars: []core.SLA{
			{Metric: "latency", Unit: "s", Operator: "<=", Value: &gate, When: map[string]any{"load": small}},
			{Metric: "latency", Unit: "s", Operator: "<=", Value: &gate, When: map[string]any{"load": large}},
		},
	}
	cfg := config.Config{Overrides: map[string]map[string]any{tr.ID: {"load": large, "override": "kept"}}, Variants: map[string][]config.Variant{tr.ID: {
		{Name: "small", Params: map[string]any{"load": small}}, {Name: "large"},
	}}}
	resolved, err := ResolveExecutions([]core.TestRequirement{tr}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if resolved[0].Params["default"] != "kept" || resolved[0].Params["override"] != "kept" || resolved[0].Params["load"] != small || resolved[1].Params["load"] != large {
		t.Fatalf("incorrect precedence: %+v", resolved)
	}
	if resolved[0].UserParams["load"] != small || resolved[0].UserParams["override"] != "kept" || resolved[1].UserParams["load"] != large {
		t.Fatalf("explicit overrides were not retained per variant: %+v", resolved)
	}
	resolved[0].Params["default"] = "changed"
	if tr.Params["default"] != "kept" || resolved[1].Params["default"] != "kept" {
		t.Fatal("parameter maps shared")
	}
	rc := &core.RunCtx{WorkDir: t.TempDir(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	rep, err := Run(context.Background(), cfg, []core.TestRequirement{tr}, core.Provenance{}, "test", rc)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Verdicts) != 2 || len(rep.Measurements) != 2 {
		t.Fatalf("missing executions: %+v", rep)
	}
	outcomes := map[string]core.Outcome{}
	for _, v := range rep.Verdicts {
		if v.TR != tr.ID {
			t.Fatal("catalog ID changed")
		}
		outcomes[v.Variant] = v.Outcome
	}
	if outcomes["small"] != core.OutcomePass || outcomes["large"] != core.OutcomeFail {
		t.Fatalf("results crossed variants: %v", outcomes)
	}
	if len(rep.Executions) != 2 || !hasUserParameter(rep.Executions[0].UserParameters, "load") || !hasUserParameter(rep.Executions[1].UserParameters, "load") {
		t.Fatalf("execution report lost supplied variant values: %+v", rep.Executions)
	}
	if probe.dirs[0] == probe.dirs[1] {
		t.Fatal("artifact directories shared")
	}
	for i, name := range []string{"small", "large"} {
		data, err := os.ReadFile(filepath.Join(probe.dirs[i], "artifact"))
		if err != nil || string(data) != name {
			t.Fatalf("artifact overwritten: %s, %v", data, err)
		}
	}
}

func hasUserParameter(params core.UserParameterList, name string) bool {
	for _, parameter := range params {
		if parameter.Name == name {
			return true
		}
	}
	return false
}

func TestVariantSelectionAndErrors(t *testing.T) {
	trs := []core.TestRequirement{{ID: "a"}, {ID: "b"}}
	cfg := config.Config{Filter: config.Filter{IDs: []string{"a", "a"}}, Variants: map[string][]config.Variant{"b": {{Name: "only"}}}}
	got, err := ResolveExecutions(trs, cfg)
	if err != nil || len(got) != 1 || got[0].ID != "a" || got[0].Variant != "" {
		t.Fatalf("selection changed: %+v, %v", got, err)
	}
	cfg.Variants["unknown"] = []config.Variant{{Name: "only"}}
	if _, err := ResolveExecutions(trs, cfg); err == nil {
		t.Fatal("accepted unknown TR")
	}
}

func TestVariantFailureIdentity(t *testing.T) {
	cfg := config.Config{Variants: map[string][]config.Variant{"manual": {{Name: "first"}, {Name: "second"}}}}
	rep, err := Run(context.Background(), cfg, []core.TestRequirement{{ID: "manual"}}, core.Provenance{}, "test", &core.RunCtx{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Verdicts) != 2 {
		t.Fatalf("missing skips: %+v", rep.Verdicts)
	}
	for _, v := range rep.Verdicts {
		if v.Variant == "" || v.Outcome != core.OutcomeSkip {
			t.Fatalf("unidentified skip: %+v", v)
		}
	}
}
