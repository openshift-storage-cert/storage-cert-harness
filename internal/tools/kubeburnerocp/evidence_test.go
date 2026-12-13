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
		{"conflicting alias", map[string]any{"concurrency": 20, "iteration_vms": 2, "iterations": 1}, true},
		{"zero", map[string]any{"concurrency": 0, "iterations": 1}, true},
		{"fractional", map[string]any{"concurrency": 2.5, "iterations": 1}, true},
		{"consistent two iterations", map[string]any{"concurrency": 20, "iterations": 2, "iteration_vms": 10}, false},
		{"wrong parallelism", map[string]any{"concurrency": 50, "iterations": 1, "migration_qps": 20}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := buildCLIArgs(Params{Workload: WorkloadVirtMigration, Raw: tc.params}, "example-sc")
			if (err != nil) != tc.invalid {
				t.Fatalf("args=%v err=%v", args, err)
			}
			if !tc.invalid {
				iterations, _ := asInt(tc.params["iterations"])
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

func TestPVCFixedScaleCheck(t *testing.T) {
	data := readFixtures(t, "pvc-density", "jobSummary.json", "pvcLatencyQuantilesMeasurement-pvc-density.json")
	for _, n := range []int{5, 1000, 1001} {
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
		expected := core.OutcomeSkip
		if n == 1000 {
			expected = core.OutcomePass
		}
		tr := core.TestRequirement{ID: "TR-STOR-006", Params: map[string]any{"iterations": n}, Checks: []core.Check{{ID: pvcBoundCheck, Kind: core.CheckSuite}}}
		vs, err := (populationEvaluator{workload: WorkloadPVCDensity}).Evaluate(context.Background(), tr, res)
		if err != nil || len(vs) != 1 || vs[0].Outcome != expected {
			t.Fatalf("n=%d: %v %+v", n, err, vs)
		}
		tr.Params["iterations"] = n + 1
		vs = grader.New().GradeTR(context.Background(), tr, res, map[string]stages.Evaluator{tr.ID: populationEvaluator{workload: WorkloadPVCDensity}})
		for _, v := range vs {
			if v.Outcome == core.OutcomePass {
				t.Fatal(v)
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

func TestLifecycleFixedCheckScale(t *testing.T) {
	for _, tc := range []struct {
		initial, increment, iterations string
		want                           bool
	}{
		{"20", "0", "1", true}, {"20", "0", "2", true},
		{"2", "0", "1", false}, {"21", "0", "1", false}, {"10", "10", "2", false},
	} {
		summaries := []jobSummary{{WorkloadFlags: map[string]string{"initialVms": tc.initial, "increment": tc.increment, "maxIterations": tc.iterations}}}
		if got := virtParallelReachesCheckScale(summaries); got != tc.want {
			t.Errorf("%+v: got %v", tc, got)
		}
	}
}
