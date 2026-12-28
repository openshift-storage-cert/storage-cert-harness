package kubeburnerocp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/grader"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/stages"
)

func TestMigrationPopulationCLI(t *testing.T) {
	for _, tc := range []struct {
		name    string
		params  map[string]any
		invalid bool
	}{
		{"canonical count", map[string]any{"concurrency": 20, "iterations": 1}, false},
		{"conflicting iteration_vms", map[string]any{"concurrency": 20, "iteration_vms": 2, "iterations": 1}, true},
		{"missing concurrency", map[string]any{"iterations": 1, "iteration_vms": 20}, true},
		{"iterations do not divide", map[string]any{"concurrency": 20, "iterations": 3}, true},
		{"zero", map[string]any{"concurrency": 0, "iterations": 1}, true},
		{"fractional", map[string]any{"concurrency": 2.5, "iterations": 1}, true},
		{"consistent two iterations", map[string]any{"concurrency": 20, "iterations": 2, "iteration_vms": 10}, false},
		{"conflicting migration_qps", map[string]any{"concurrency": 50, "iterations": 1, "migration_qps": 20}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := buildCLIArgs(Params{Workload: WorkloadVirtMigration, Raw: tc.params}, "example-sc")
			if (err != nil) != tc.invalid {
				t.Fatalf("args=%v err=%v", args, err)
			}
			if !tc.invalid {
				iterations, _ := core.AsInt(tc.params["iterations"])
				rendered := strings.Join(args, " ")
				if !strings.Contains(rendered, fmt.Sprintf("--iteration-vms %d ", 20/iterations)) || !strings.Contains(rendered, "--migration-qps 20 ") {
					t.Fatal(args)
				}
			}
		})
	}
}

func TestMigrationQuantilesDoNotProvePopulation(t *testing.T) {
	res, err := ParseResults(WorkloadVirtMigration, "TR-VIRT-004", readFixtures(t, "virt-migration", "jobSummary.json", "vmimLatencyQuantilesMeasurement-migrate-vms.json"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Native == core.OutcomePass {
		t.Fatal("quantile-only migration passed")
	}
}

func TestPVCCheckFollowsThresholdScale(t *testing.T) {
	data := readFixtures(t, "pvc-density", "jobSummary.json", "pvcLatencyQuantilesMeasurement-pvc-density.json")
	limit := 60.0
	for _, n := range []int{5, 10, 1000} {
		var summaries []jobSummary
		if err := json.Unmarshal(data["jobSummary.json"], &summaries); err != nil {
			t.Fatal(err)
		}
		summaries[0].JobConfig.JobIterations = n
		blob, err := json.Marshal(summaries)
		if err != nil {
			t.Fatal(err)
		}
		data["jobSummary.json"] = blob
		res, err := ParseResults(WorkloadPVCDensity, "TR-STOR-006", data)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name      string
			plan, bar int
			want      core.Outcome
		}{
			{"bar covers scale", n, n, core.OutcomePass},
			{"no bar for scale", n, n + 1, core.OutcomeSkip},
			{"plan larger than run", n + 1, n + 1, core.OutcomeError},
		} {
			tr := core.TestRequirement{ID: "TR-STOR-006", Params: map[string]any{"iterations": tc.plan},
				Bars:   []core.SLA{{Metric: "pvc_bind_latency", Percentile: "p99", Unit: "s", Operator: "<=", Value: &limit, When: map[string]any{"iterations": tc.bar}}},
				Checks: []core.Check{{ID: pvcBoundCheck, Kind: core.CheckSuite}}}
			vs := grader.New().GradeTR(context.Background(), tr, res, map[string]stages.Evaluator{tr.ID: populationEvaluator{workload: WorkloadPVCDensity, scaleParams: []string{"iterations"}}})
			if len(vs) != 1 || vs[0].Outcome != tc.want {
				t.Errorf("n=%d %s: %+v", n, tc.name, vs)
			}
			if tc.want != core.OutcomeError && !strings.Contains(vs[0].Reason, fmt.Sprintf("observed iterations=%d", n)) {
				t.Errorf("n=%d %s: reason %q hides the observed scale", n, tc.name, vs[0].Reason)
			}
		}
	}
}

func TestMigrationRequiresEveryIteration(t *testing.T) {
	for _, tc := range []struct {
		name    string
		records string
		want    core.Outcome
	}{
		{"complete", `[{"metricName":"vmimLatencyMeasurement","uuid":"run","namespace":"ns","vmiName":"vm","jobName":"migrate-vms","vmimName":"migration-1","succeededLatency":1},{"metricName":"vmimLatencyMeasurement","uuid":"run","namespace":"ns","vmiName":"vm-2","jobName":"migrate-vms","vmimName":"migration-2","succeededLatency":1}]`, core.OutcomePass},
		{"blank VM identity", `[{"metricName":"vmimLatencyMeasurement","uuid":"run","namespace":"","vmiName":"","jobName":"migrate-vms","vmimName":"migration-1","succeededLatency":1},{"metricName":"vmimLatencyMeasurement","uuid":"run","namespace":"ns","vmiName":"vm-2","jobName":"migrate-vms","vmimName":"migration-2","succeededLatency":1}]`, core.OutcomeError},
		{"VM from another creation iteration missing", `[{"metricName":"vmimLatencyMeasurement","uuid":"run","namespace":"ns","vmiName":"vm","jobName":"migrate-vms","vmimName":"migration-1","succeededLatency":1}]`, core.OutcomeError},
		{"duplicate is not another migration", `[{"metricName":"vmimLatencyMeasurement","uuid":"run","namespace":"ns","vmiName":"vm","jobName":"migrate-vms","vmimName":"migration-1","succeededLatency":1},{"metricName":"vmimLatencyMeasurement","uuid":"run","namespace":"ns","vmiName":"vm","jobName":"migrate-vms","vmimName":"migration-1","succeededLatency":1}]`, core.OutcomeError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := map[string][]byte{
				"jobSummary.json":                         []byte(`[{"passed":true,"uuid":"run","elapsedTime":1,"workloadFlags":{"iterationVms":"1","iterations":"2"},"jobConfig":{"name":"migrate-vms","jobIterations":1,"qps":2,"burst":2}}]`),
				"vmimLatencyMeasurement-migrate-vms.json": []byte(tc.records),
			}
			res, err := ParseResults(WorkloadVirtMigration, "TR-VIRT-004", data)
			if err != nil || res.Native != tc.want {
				t.Fatalf("native=%s err=%v", res.Native, err)
			}
		})
	}
}

func TestLifecycleCheckFollowsThresholdScale(t *testing.T) {
	res, err := ParseResults(WorkloadVirtParallel, "TR-VIRT-019", lifecycleFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	limit := 30.0
	for bar, want := range map[int]core.Outcome{2: core.OutcomePass, 20: core.OutcomeSkip} {
		tr := core.TestRequirement{ID: "TR-VIRT-019", Params: map[string]any{"vms": 2},
			Bars: []core.SLA{{Metric: virtParallelMetric, Unit: "min", Operator: "<=", Value: &limit, When: map[string]any{"vms": bar}}}}
		vs, err := (virtParallelEvaluator{}).Evaluate(context.Background(), tr, res)
		if err != nil || len(vs) != 1 || vs[0].Outcome != want {
			t.Errorf("bar for %d VMs: %+v err=%v", bar, vs, err)
		}
	}
}

func TestFailedMigrationReportsFail(t *testing.T) {
	data := map[string][]byte{
		"jobSummary.json":                         []byte(`[{"passed":false,"uuid":"run","elapsedTime":1,"workloadFlags":{"iterationVms":"2","iterations":"1"},"jobConfig":{"name":"migrate-vms","jobIterations":1,"qps":2,"burst":2}}]`),
		"vmimLatencyMeasurement-migrate-vms.json": []byte(`[{"metricName":"vmimLatencyMeasurement","uuid":"run","namespace":"ns","vmiName":"vm-1","jobName":"migrate-vms","vmimName":"migration-1","succeededLatency":1}]`),
	}
	res, err := ParseResults(WorkloadVirtMigration, "TR-VIRT-004", data)
	if err != nil || res.Native != core.OutcomeFail || res.Checks["jobs_passed"] != core.OutcomeFail {
		t.Fatalf("native=%s checks=%v err=%v", res.Native, res.Checks, err)
	}
}
