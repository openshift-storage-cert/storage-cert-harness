package virtbench

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

func TestCanonicalPopulationRange(t *testing.T) {
	for _, tc := range []struct {
		name       string
		params     map[string]any
		start, end int
		invalid    bool
	}{
		{"offset counts VMs", map[string]any{"num_vms": 100, "start": 99}, 99, 198, false},
		{"conflicting old end", map[string]any{"num_vms": 100, "end": 2}, 0, 0, true},
		{"conflicting old count", map[string]any{"num_vms": 100, "count": 2}, 0, 0, true},
		{"legacy aliases agree", map[string]any{"start": 2, "end": 4, "count": 3}, 2, 4, false},
		{"legacy aliases conflict", map[string]any{"start": 2, "end": 4, "count": 2}, 0, 0, true},
		{"consistent end", map[string]any{"num_vms": 2, "start": 2, "end": 3}, 2, 3, false},
		{"zero", map[string]any{"num_vms": 0}, 0, 0, true},
		{"fractional", map[string]any{"num_vms": 2.5}, 0, 0, true},
		{"invalid", map[string]any{"num_vms": "invalid"}, 0, 0, true},
		{"overflow", map[string]any{"num_vms": int(^uint(0) >> 1), "start": 2}, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, end, err := cloneVMRange(core.TestRequirement{ID: "TR-VIRT-001", Params: tc.params})
			if (err != nil) != tc.invalid || start != tc.start || end != tc.end {
				t.Fatalf("range=%d..%d err=%v", start, end, err)
			}
		})
	}
}

func TestLegacyScenariosRequirePopulationEvidence(t *testing.T) {
	for _, id := range []string{"TR-VIRT-002", "TR-STOR-001"} {
		tr := core.TestRequirement{ID: id, Params: map[string]any{"count": 100, "num_vms": 100}}
		sc, ok := scenarioFor(tr)
		if !ok {
			t.Fatal(id)
		}
		for _, n := range []int{0, 2, 100} {
			res := core.TestResult{Native: core.OutcomePass, Metrics: []core.Metric{{Name: "vms_total", Value: float64(n)}}}
			_, err := (scenarioEvaluator{sc: sc}).Evaluate(context.Background(), tr, res)
			if (err == nil) != (n == 100) {
				t.Errorf("%s count=%d err=%v", id, n, err)
			}
		}
	}
}

func TestSummaryRejectsInconsistentPopulations(t *testing.T) {
	for _, counts := range [][3]int{{100, 2, 0}, {2, 3, -1}, {-2, 0, 0}, {2, -1, 3}} {
		data := []byte(fmt.Sprintf(`{"total_vms":%d,"successful":%d,"failed":%d}`, counts[0], counts[1], counts[2]))
		if _, err := ParseSummary(data, "TR-VIRT-001"); err == nil {
			t.Errorf("accepted %s", data)
		}
	}
}

func TestDrainRequiresVMsAfterDrain(t *testing.T) {
	for _, after := range []string{"", "2026-11-30 - INFO - VMI DISTRIBUTION AFTER DRAIN\n2026-11-30 - INFO - worker-b 1\n"} {
		log := "2026-11-30 - INFO - Nodes: worker-a\n2026-11-30 - INFO - VMI DISTRIBUTION BEFORE DRAIN\n2026-11-30 - INFO - worker-a 2\n2026-11-30 - INFO - [worker-a] Drain completed in 1s\n" + after
		if _, err := ParseDrain([]byte(log), "TR-VIRT-008"); err == nil {
			t.Fatal("missing VMs passed evacuation")
		}
	}
}

func TestClonePercentileRequiresCompleteSamples(t *testing.T) {
	sc, _ := scenarioFor(core.TestRequirement{ID: "TR-VIRT-018"})
	bag := core.NewBag()
	for _, tc := range []struct{ name, detail, wantError string }{
		{"complete", `[{"namespace":"vm-1","clone_duration_sec":1},{"namespace":"vm-2","clone_duration_sec":2}]`, ""},
		{"missing details", "", "missing details file"},
		{"missing sample", `[{"namespace":"vm-1","clone_duration_sec":1}]`, "samples cover 1 VMs"},
		{"duplicate VM", `[{"namespace":"vm-1","clone_duration_sec":1},{"namespace":"vm-1","clone_duration_sec":2}]`, "duplicate clone sample"},
		{"missing identity", `[{"namespace":"vm-1","clone_duration_sec":1},{"clone_duration_sec":2}]`, "missing VM namespace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := core.LogBundle{Data: map[string][]byte{
				SummaryFileName: []byte(`{"total_vms":2,"successful":2,"failed":0}`),
			}}
			if tc.detail != "" {
				logs.Data[DetailCloneFileName] = []byte(tc.detail)
			}
			got, err := (parser{sc: sc}).Parse(context.Background(), nil, bag, logs)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("expected %q, got %v", tc.wantError, err)
				}
			} else if err != nil || metricValue(got[0].Metrics[len(got[0].Metrics)-1:], "clone_duration") != 2 {
				t.Fatalf("results=%+v err=%v", got, err)
			}
		})
	}
}

func TestDrainCheckScaleIndependentOfThreshold(t *testing.T) {
	sc, _ := scenarioFor(core.TestRequirement{ID: "TR-VIRT-008"})
	limit := 10.0
	for _, n := range []int{2, 50, 51} {
		tr := core.TestRequirement{ID: sc.ProvidesTR, AutomationTool: sc.AutomationTool,
			Params: map[string]any{"num_vms": n},
			SLAs:   []core.SLA{{Metric: "evacuation_time"}},
			Bars: []core.SLA{{Metric: "evacuation_time", Unit: "s", Operator: "<=", Value: &limit,
				When: map[string]any{"num_vms": n}}},
			Checks: []core.Check{{ID: checkAllEvacuated, Kind: core.CheckCapability}},
		}
		res := core.TestResult{Native: core.OutcomePass,
			Metrics: []core.Metric{{Name: "vms_total", Value: float64(n)}, {Name: "evacuation_time", Value: 1, Unit: "s"}},
			Checks:  map[string]core.Outcome{checkAllEvacuated: core.OutcomePass},
		}
		wantCheck := core.OutcomeSkip
		if n == 50 {
			wantCheck = core.OutcomePass
		}
		vs, err := (scenarioEvaluator{sc: sc}).Evaluate(context.Background(), tr, res)
		if err != nil || len(vs) != 2 || vs[0].Outcome != core.OutcomePass || vs[1].Outcome != wantCheck {
			t.Errorf("n=%d verdicts=%+v err=%v", n, vs, err)
		}
	}
}
