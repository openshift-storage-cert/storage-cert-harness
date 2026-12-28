package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/catalog"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/grader"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kb"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/orchestrator"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/thresholds"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/tools/kubeburner"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/tools/kubeburnerocp"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/tools/virtbench"
)

// Exercise every published TR with workload evidence generated independently of the plan.
func TestCatalogCertificationEvidence(t *testing.T) {
	c, err := catalog.Load("../../catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	h, err := thresholds.Load("../../thresholds.json")
	if err != nil {
		t.Fatal(err)
	}
	trs, err := kb.Join(c, h)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		param       string
		count       int
		conditional bool
	}{
		"TR-STOR-002": {"num_vms", 10, false},
		"TR-STOR-006": {"iterations", 1000, true},
		"TR-VIRT-001": {"num_vms", 100, true},
		"TR-VIRT-004": {"concurrency", 20, true},
		"TR-VIRT-007": {"vm_count", 3, false},
		"TR-VIRT-008": {"num_vms", 50, true},
		"TR-VIRT-010": {"snapshot_count", 3, false},
		"TR-VIRT-013": {"attempt_vms", 100, true},
		"TR-VIRT-018": {"iteration_clones", 100, true},
		"TR-VIRT-019": {"vms", 20, true},
		"TR-VIRT-027": {"snapshot_count", 250, true},
	}
	for _, original := range trs {
		tc, ok := cases[original.ID]
		if !ok {
			t.Fatalf("missing evidence regression for catalog TR %s", original.ID)
		}
		t.Run(original.ID, func(t *testing.T) {
			tr := original
			tr.Params = maps.Clone(tr.Params)
			tr.Params[tc.param] = tc.count
			switch tr.ID {
			case "TR-STOR-002":
				tr.Params["profile"] = "load-80"
			case "TR-VIRT-004":
				tr.Params["iterations"] = 1
				tr.Params["iteration_vms"] = tc.count
			case "TR-VIRT-010":
				tr.Params["replicas"] = 3
			}
			tool, ok := orchestrator.ResolveTool(tr)
			if !ok {
				t.Fatal("unregistered tool", tr.AutomationTool)
			}
			grade := func(tr core.TestRequirement, res core.TestResult) []core.Verdict {
				return grader.New().GradeTR(context.Background(), tr, res, tool.Evaluators)
			}
			t.Run("matching evidence", func(t *testing.T) {
				res, err := certificationFixture(t, tr, tc.count)
				if err != nil {
					t.Fatal(err)
				}
				vs := grade(tr, res)
				passes := 0
				for _, v := range vs {
					if v.Outcome == core.OutcomePass {
						passes++
					}
					if v.Outcome == core.OutcomeError || v.Outcome == core.OutcomeFail {
						t.Errorf("valid evidence rejected: %+v", v)
					}
				}
				if passes == 0 {
					t.Fatalf("valid evidence earned no pass: %+v", vs)
				}
			})
			t.Run("other published scales", func(t *testing.T) {
				for _, bar := range tr.Bars {
					n, ok := core.AsInt(bar.When[tc.param])
					if !ok || n == tc.count {
						continue
					}
					other := tr
					other.Params = maps.Clone(tr.Params)
					other.Params[tc.param] = n
					if tr.ID == "TR-VIRT-004" {
						other.Params["iteration_vms"] = n
					}
					res, err := certificationFixture(t, other, n)
					if err != nil {
						t.Fatal(err)
					}
					passes := 0
					for _, v := range grade(other, res) {
						if v.Outcome == core.OutcomePass {
							passes++
						}
						if v.Outcome == core.OutcomeError || v.Outcome == core.OutcomeFail {
							t.Errorf("scale %d: %+v", n, v)
						}
					}
					if passes == 0 {
						t.Fatalf("scale %d earned no pass", n)
					}
				}
			})
			t.Run("smaller than requested", func(t *testing.T) {
				res, err := certificationFixture(t, tr, 1)
				if err != nil {
					return
				} // rejecting incomplete evidence during parsing is valid
				requireNoPass(t, grade(tr, res))
			})
			t.Run("larger than requested", func(t *testing.T) {
				res, err := certificationFixture(t, tr, tc.count+1)
				if err != nil {
					return
				}
				requireNoPass(t, grade(tr, res))
			})
			t.Run("missing evidence", func(t *testing.T) {
				requireNoPass(t, grade(tr, core.TestResult{TRID: tr.ID, Native: core.OutcomePass}))
			})
			t.Run("reduced plan", func(t *testing.T) {
				reduced := tr
				reduced.Params = maps.Clone(tr.Params)
				reduced.Params[tc.param] = 1
				if tr.ID == "TR-VIRT-004" {
					reduced.Params["iteration_vms"] = 1
				}
				res, err := certificationFixture(t, reduced, 1)
				if err != nil {
					t.Fatal(err)
				}
				vs := grade(reduced, res)
				if tc.conditional {
					requireNoPass(t, vs)
				} else {
					// Complete smaller workloads can still meet bars without a population condition.
					for _, v := range vs {
						if v.Outcome != core.OutcomePass && v.Outcome != core.OutcomeSkip {
							t.Fatalf("complete reduced run: %+v", vs)
						}
					}
				}
			})
			t.Run("reduced plan with its own bar", func(t *testing.T) {
				reduced := tr
				reduced.Params = maps.Clone(tr.Params)
				reduced.Params[tc.param] = 1
				if tr.ID == "TR-VIRT-004" {
					reduced.Params["iteration_vms"] = 1
				}
				reduced.Bars = slices.Clone(tr.Bars)
				for i, bar := range reduced.Bars {
					if n, ok := core.AsInt(bar.When[tc.param]); !ok || n != tc.count {
						continue
					}
					reduced.Bars[i].When = maps.Clone(bar.When)
					reduced.Bars[i].When[tc.param] = 1
					if bar.Operator == ">=" {
						one := 1.0
						reduced.Bars[i].Value = &one
					}
				}
				res, err := certificationFixture(t, reduced, 1)
				if err != nil {
					t.Fatal(err)
				}
				full, err := certificationFixture(t, tr, tc.count)
				if err != nil {
					t.Fatal(err)
				}
				want := map[string]core.Outcome{}
				for _, v := range grade(tr, full) {
					want[v.Item] = v.Outcome
				}
				vs := grade(reduced, res)
				if len(vs) != len(want) {
					t.Fatalf("verdicts=%+v, want items %v", vs, want)
				}
				for _, v := range vs {
					if v.Outcome != want[v.Item] {
						t.Errorf("a bar for this scale must grade like full scale (%s): %+v", want[v.Item], v)
					}
				}
			})
			t.Run("numeric threshold violated", func(t *testing.T) {
				res, err := certificationFixture(t, tr, tc.count)
				if err != nil {
					t.Fatal(err)
				}
				tested := map[string]bool{}
				for i, m := range res.Metrics {
					for _, bar := range tr.Bars {
						if bar.Metric != m.Name || bar.Percentile != m.Percentile || bar.Value == nil {
							continue
						}
						if err := grader.VerifyParams(bar.When, tr.Params); err != nil {
							continue
						}
						res.Metrics[i].Unit = bar.Unit
						res.Metrics[i].Value = *bar.Value + 1
						if bar.Operator == ">=" || bar.Operator == ">" {
							res.Metrics[i].Value = *bar.Value - 1
						}
						tested[grader.SLAItem(bar)] = true
					}
				}
				for _, v := range grade(tr, res) {
					if tested[v.Item] && v.Outcome == core.OutcomePass {
						t.Errorf("out-of-threshold metric passed: %+v", v)
					}
				}
				if len(tested) == 0 {
					t.Fatal("no applicable numeric threshold exercised")
				}
			})
		})
	}
}

func requireNoPass(t *testing.T, vs []core.Verdict) {
	t.Helper()
	if len(vs) == 0 {
		t.Fatal("missing verdicts")
	}
	for _, v := range vs {
		if v.Outcome == core.OutcomePass {
			t.Errorf("unproven certification pass: %+v", v)
		}
	}
}

func certificationFixture(t *testing.T, tr core.TestRequirement, n int) (core.TestResult, error) {
	t.Helper()
	encode := func(v any) []byte {
		b, e := json.Marshal(v)
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	summary := func(successful int) []byte {
		return encode(map[string]any{
			"total_vms": n, "successful": successful, "failed": n - successful, "total_test_duration_sec": 30,
			"metrics": []any{
				map[string]any{"metric": "clone_duration_sec", "avg": 1, "max": 1, "min": 1, "count": successful},
				map[string]any{"metric": "running_time_sec", "avg": 1, "max": 1, "min": 1, "count": successful},
				map[string]any{"metric": "ping_time_sec", "avg": 1, "max": 1, "min": 1, "count": successful},
			},
		})
	}
	tool, _ := orchestrator.ResolveTool(tr)
	bag := core.NewBag()
	bag.Set("tr_id", tr.ID)
	switch tr.ID {
	case "TR-VIRT-001", "TR-VIRT-018", "TR-VIRT-013", "TR-VIRT-007":
		successful := n
		if tr.ID == "TR-VIRT-013" {
			successful = min(n, 62)
		}
		file := virtbench.SummaryFileName
		if tr.ID == "TR-VIRT-001" {
			file = virtbench.BootStormFileName
		}
		if tr.ID == "TR-VIRT-007" {
			file = virtbench.FailureRecoveryFileName
		}
		data := map[string][]byte{file: summary(successful)}
		if tr.ID == "TR-VIRT-018" {
			samples := make([]any, n)
			for i := range samples {
				samples[i] = map[string]any{"namespace": fmt.Sprintf("vm-%d", i), "clone_duration_sec": 1}
			}
			data[virtbench.DetailCloneFileName] = encode(samples)
		}
		results, err := tool.ResultParser.Parse(context.Background(), nil, bag, core.LogBundle{Data: data})
		if err != nil {
			return core.TestResult{}, err
		}
		return results[0], nil
	case "TR-STOR-002":
		raw := encode(map[string]any{"jobs": []any{map[string]any{
			"error": 0,
			"read":  map[string]any{"clat_ns": map[string]any{"percentile": map[string]any{"99.000000": 1000000}}},
			"write": map[string]any{"clat_ns": map[string]any{"percentile": map[string]any{"99.000000": 1000000}}},
		}}})
		samples := make([]json.RawMessage, n)
		for i := range samples {
			samples[i] = raw
		}
		results, err := virtbench.ParseFIO(encode(map[string]any{"summary": json.RawMessage(summary(n)), "results": samples}), tr.ID)
		if err != nil {
			return core.TestResult{}, err
		}
		return results[0], nil
	case "TR-VIRT-008":
		log := fmt.Sprintf("2026-11-30 - INFO - Nodes: worker-a\n2026-11-30 - INFO - VMI DISTRIBUTION BEFORE DRAIN\n2026-11-30 - INFO - worker-a %d\n2026-11-30 - INFO - [worker-a] Drain completed in 30s\n2026-11-30 - INFO - VMI DISTRIBUTION AFTER DRAIN\n2026-11-30 - INFO - worker-b %d\n", n, n)
		results, err := virtbench.ParseDrain([]byte(log), tr.ID)
		if err != nil {
			return core.TestResult{}, err
		}
		return results[0], nil
	case "TR-STOR-006":
		jobs := []any{map[string]any{"passed": true, "elapsedTime": 1, "jobConfig": map[string]any{"name": "pvc-density", "jobIterations": n, "waitWhenFinished": true, "verifyObjects": true, "errorOnVerify": true}}}
		quants := []any{map[string]any{"metricName": "pvcLatencyQuantilesMeasurement", "quantileName": "Bound", "jobName": "pvc-density", "P99": 1}}
		return kubeburnerocp.ParseResults("pvc-density", tr.ID, map[string][]byte{"jobSummary.json": encode(jobs), "pvcLatencyQuantilesMeasurement.json": encode(quants)})
	case "TR-VIRT-004", "TR-VIRT-019":
		jobs := []any{}
		data := map[string][]byte{}
		flags := map[string]string{"iterations": "1", "iterationVms": fmt.Sprint(n), "initialVms": fmt.Sprint(n), "increment": "0", "maxIterations": "1"}
		stages := []string{"create-vms", "resize-volumes", "restart-vms", "snapshot-vms", "migrate-vms", "delete-vms"}
		for _, stage := range stages {
			name := "virt-parallel-" + stage + "-0"
			if tr.ID == "TR-VIRT-004" {
				name = stage
				if stage == "create-vms" {
					name = "create-migrating-vms"
				}
				if stage != "create-vms" && stage != "migrate-vms" {
					continue
				}
			}
			jobs = append(jobs, map[string]any{"passed": true, "uuid": "fixture-run", "elapsedTime": 1, "workloadFlags": flags, "jobConfig": map[string]any{"name": name, "jobIterations": 1, "qps": n, "burst": n}})
			metric := "vmiLatencyMeasurement"
			if stage == "migrate-vms" {
				metric = "vmimLatencyMeasurement"
			}
			if stage == "create-vms" || stage == "migrate-vms" {
				rows := make([]any, n)
				for i := range rows {
					rows[i] = map[string]any{"metricName": metric, "uuid": "fixture-run", "namespace": "fixture", "vmiName": fmt.Sprintf("vm-%d", i), "jobName": name, "vmimName": fmt.Sprintf("migration-%d", i), "succeededLatency": 1}
				}
				data[metric+"-"+name+".json"] = encode(rows)
			}
		}
		data["jobSummary.json"] = encode(jobs)
		workload := "virt-parallel"
		if tr.ID == "TR-VIRT-004" {
			workload = "virt-migration"
		}
		return kubeburnerocp.ParseResults(workload, tr.ID, data)
	case "TR-VIRT-010", "TR-VIRT-027":
		replicas := 1
		if tr.ID == "TR-VIRT-010" {
			replicas, _ = core.AsInt(tr.Params["replicas"])
		}
		jobs := []any{}
		for _, name := range []string{"vmsnapshot-provision", "vmsnapshot-snapshot-1"} {
			jobs = append(jobs, map[string]any{"passed": true, "elapsedTime": 1, "jobConfig": map[string]any{"name": name, "objects": []any{map[string]any{"replicas": replicas}}}})
		}
		rows := make([]any, n)
		for i := range rows {
			rows[i] = map[string]any{"namespace": "fixture", "vsName": fmt.Sprintf("snapshot-%d", i), "vsReadyLatency": 1, "jobName": "vmsnapshot-snapshot-1"}
		}
		count, _ := core.AsInt(tr.Params["snapshot_count"])
		bag.Set("kb_trid", tr.ID)
		bag.Set("params", kubeburner.Params{Replicas: replicas, SnapshotCount: count})
		results, err := tool.ResultParser.Parse(context.Background(), nil, bag, core.LogBundle{Data: map[string][]byte{"jobSummary.json": encode(jobs), "volumeSnapshotLatencyMeasurement.json": encode(rows)}})
		if err != nil {
			return core.TestResult{}, err
		}
		return results[0], nil
	}
	return core.TestResult{}, fmt.Errorf("missing parser fixture for %s", tr.ID)
}
