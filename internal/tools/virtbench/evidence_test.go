package virtbench

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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
		{"explicit range start", map[string]any{"num_vms": 2, "start": 2}, 2, 3, false},
		{"missing", map[string]any{}, 0, 0, true},
		{"zero", map[string]any{"num_vms": 0}, 0, 0, true},
		{"fractional", map[string]any{"num_vms": 2.5}, 0, 0, true},
		{"invalid", map[string]any{"num_vms": "invalid"}, 0, 0, true},
		{"overflow", map[string]any{"num_vms": int(^uint(0) >> 1), "start": 2}, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, end, err := vmRange(core.TestRequirement{ID: "TR-VIRT-001", Params: tc.params})
			if (err != nil) != tc.invalid || start != tc.start || end != tc.end {
				t.Fatalf("range=%d..%d err=%v", start, end, err)
			}
		})
	}
}

func TestUnpublishedScenariosRequirePopulationEvidence(t *testing.T) {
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

func TestDrainCheckFollowsThresholdScale(t *testing.T) {
	sc, _ := scenarioFor(core.TestRequirement{ID: "TR-VIRT-008"})
	limit := 10.0
	for _, tc := range []struct {
		n, bar int
		want   core.Outcome
	}{{2, 2, core.OutcomePass}, {50, 50, core.OutcomePass}, {2, 50, core.OutcomeSkip}} {
		tr := core.TestRequirement{ID: sc.ProvidesTR, AutomationTool: sc.AutomationTool,
			Params: map[string]any{"num_vms": tc.n},
			SLAs:   []core.SLA{{Metric: "evacuation_time"}},
			Bars: []core.SLA{{Metric: "evacuation_time", Unit: "s", Operator: "<=", Value: &limit,
				When: map[string]any{"num_vms": tc.bar}}},
			Checks: []core.Check{{ID: checkAllEvacuated, Kind: core.CheckCapability}},
		}
		res := core.TestResult{Native: core.OutcomePass,
			Metrics: []core.Metric{{Name: "vms_total", Value: float64(tc.n)}, {Name: "evacuation_time", Value: 1, Unit: "s"}},
			Checks:  map[string]core.Outcome{checkAllEvacuated: core.OutcomePass},
		}
		vs, err := (scenarioEvaluator{sc: sc}).Evaluate(context.Background(), tr, res)
		if err != nil || len(vs) != 2 || vs[0].Outcome != tc.want || vs[1].Outcome != tc.want {
			t.Errorf("%+v verdicts=%+v err=%v", tc, vs, err)
		}
	}
}

func TestDrainPlacementRequiresOnlyTestVMs(t *testing.T) {
	for _, tc := range []struct{ name, vmis, wantError string }{
		{"exact", "drain-1:a drain-2:a other:b", ""},
		{"spilled", "drain-1:a drain-2:b", "1 of 2 VMs"},
		{"spill hidden by another VM", "drain-1:a drain-2:b other:a", "other/vm"},
		{"extra VM", "drain-1:a drain-2:a other:a", "other/vm"},
		{"outside range", "drain-1:a drain-2:a drain-3:a", "drain-3/vm"},
		{"second VM in a test namespace", "drain-1:a drain-1:a", "drain-1/vm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeVMIs(t, tc.vmis)
			err := verifyDrainPlacement(context.Background(), "", "a", "drain", 1, 2)
			if tc.wantError == "" && err != nil || tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Fatalf("err=%v, want %q", err, tc.wantError)
			}
		})
	}
}

func TestDrainRefusesOccupiedTargetBeforeCloning(t *testing.T) {
	fakeVMIs(t, "production:a")
	tr := core.TestRequirement{ID: "TR-VIRT-008", Params: map[string]any{"target_node": "a", "num_vms": 2, "storage_class": "sc"}}
	err := drainProvision(context.Background(), &core.RunCtx{}, nil, tr, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "production/vm") {
		t.Fatalf("err=%v", err)
	}
}

func fakeVMIs(t *testing.T, vmis string) {
	t.Helper()
	var items []string
	for _, vmi := range strings.Fields(vmis) {
		ns, node, _ := strings.Cut(vmi, ":")
		items = append(items, fmt.Sprintf(`{"metadata":{"namespace":%q,"name":"vm"},"status":{"nodeName":%q}}`, ns, node))
	}
	dir := t.TempDir()
	script := "#!/bin/sh\necho '{\"items\":[" + strings.Join(items, ",") + "]}'\n"
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

func TestFailedCloneReportsFail(t *testing.T) {
	sc, _ := scenarioFor(core.TestRequirement{ID: "TR-VIRT-018"})
	logs := core.LogBundle{Data: map[string][]byte{
		SummaryFileName:     []byte(`{"total_vms":2,"successful":1,"failed":1}`),
		DetailCloneFileName: []byte(`[{"namespace":"vm-1","clone_duration_sec":1},{"namespace":"vm-2","clone_duration_sec":2}]`),
	}}
	res, err := (parser{sc: sc}).Parse(context.Background(), nil, core.NewBag(), logs)
	if err != nil {
		t.Fatal(err)
	}
	vs, err := (scenarioEvaluator{sc: sc}).Evaluate(context.Background(), core.TestRequirement{ID: "TR-VIRT-018"}, res[0])
	if err != nil || len(vs) != 1 || vs[0].Outcome != core.OutcomeFail {
		t.Fatalf("verdicts=%+v err=%v", vs, err)
	}
}
