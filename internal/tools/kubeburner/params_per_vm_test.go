package kubeburner

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/manifest"
)

func TestTR010SnapshotsPerVM(t *testing.T) {
	for _, tc := range []struct {
		replicas, perVM, total int
	}{
		{5, 5, 25},
		{50, 2, 100},
		{3, 2, 6},
	} {
		tr := core.TestRequirement{ID: "TR-VIRT-010", Params: map[string]any{
			"replicas": tc.replicas, "snapshots_per_vm": tc.perVM,
		}}
		p := resolveParams([]core.TestRequirement{tr})
		if err := p.validateFor(tr.ID); err != nil {
			t.Fatalf("%+v: %v", tc, err)
		}
		if p.SnapshotCount != tc.total || p.SnapshotsPerVM != tc.perVM {
			t.Fatalf("%+v: params = %+v", tc, p)
		}
	}
}

func TestTR010SnapshotBatchesCoverEveryVM(t *testing.T) {
	tr := core.TestRequirement{ID: "TR-VIRT-010", Params: map[string]any{
		"replicas": 5, "snapshots_per_vm": 5,
	}}
	p := resolveParams([]core.TestRequirement{tr})
	docs, err := manifest.Documents([]byte(renderConfig(t, p)))
	if err != nil {
		t.Fatal(err)
	}
	jobs := docs[0]["jobs"].([]any)
	if len(jobs) != 6 {
		t.Fatalf("got %d jobs, want one VM job and five snapshot batches", len(jobs))
	}
	for i, entry := range jobs[1:] {
		job := entry.(map[string]any)
		obj := job["objects"].([]any)[0].(map[string]any)
		if obj["replicas"] != 5 || obj["inputVars"].(map[string]any)["snapshotBatch"] != i+1 || job["waitWhenFinished"] != true {
			t.Fatalf("batch %d = %+v, want five VMs and sequential wait", i+1, job)
		}
	}
}

func TestTR010RejectsInvalidSnapshotsPerVM(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	for _, tc := range []struct {
		name   string
		params map[string]any
		want   string
	}{
		{"missing", map[string]any{"replicas": 5}, "snapshots_per_vm"},
		{"zero", map[string]any{"replicas": 5, "snapshots_per_vm": 0}, "snapshots_per_vm"},
		{"one", map[string]any{"replicas": 5, "snapshots_per_vm": 1}, "snapshots_per_vm"},
		{"negative", map[string]any{"replicas": 5, "snapshots_per_vm": -1}, "snapshots_per_vm"},
		{"fraction", map[string]any{"replicas": 5, "snapshots_per_vm": 2.5}, "snapshots_per_vm"},
		{"nan", map[string]any{"replicas": 5, "snapshots_per_vm": math.NaN()}, "snapshots_per_vm"},
		{"huge float", map[string]any{"replicas": 5, "snapshots_per_vm": 1e100}, "snapshots_per_vm"},
		{"old key", map[string]any{"replicas": 5, "snapshot_count": 10}, "no longer accepts"},
		{"both keys", map[string]any{"replicas": 5, "snapshot_count": 10, "snapshots_per_vm": 2}, "no longer accepts"},
		{"overflow", map[string]any{"replicas": maxInt, "snapshots_per_vm": 2}, "exceeds"},
		{"invalid namespace", map[string]any{"replicas": 5, "snapshots_per_vm": 2, "namespace": "Invalid_Name"}, "namespace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := resolveParams([]core.TestRequirement{{ID: "TR-VIRT-010", Params: tc.params}})
			if err := p.validateFor("TR-VIRT-010"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validate = %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func TestTR027SnapshotCountSemanticsUnchanged(t *testing.T) {
	for _, count := range []int{0, 1, 250} {
		p := resolveParams([]core.TestRequirement{{ID: "TR-VIRT-027", Params: map[string]any{
			"replicas": 1, "snapshot_count": count,
		}}})
		if err := p.validateFor("TR-VIRT-027"); err != nil || p.SnapshotCount != count {
			t.Fatalf("count %d: params %+v, error %v", count, p, err)
		}
	}
}

func TestTR010SmallSampleWarningDoesNotChangeSLAOutcome(t *testing.T) {
	bar := 25.0
	tr := core.TestRequirement{
		ID:             "TR-VIRT-010",
		AutomationTool: "kube-burner",
		SLAs:           []core.SLA{{Metric: MetricSnapshotReadyTime, Unit: "s", Percentile: "p99", MeasuredBy: []string{"kube-burner"}}},
		Bars:           []core.SLA{{Metric: MetricSnapshotReadyTime, Operator: "<=", Value: &bar, Unit: "s", Percentile: "p99"}},
	}
	for _, count := range []int{6, 100} {
		result := core.TestResult{TRID: tr.ID, Native: core.OutcomePass, Metrics: []core.Metric{
			{Name: MetricSnapshotReadyTime, Value: 10, Unit: "s", Percentile: "p99"},
			{Name: MetricSnapshotMeasuredCount, Value: float64(count), Unit: "count"},
		}}
		verdicts, err := (snapshotEvaluator{}).Evaluate(context.Background(), tr, result)
		if err != nil || len(verdicts) != 2 || verdicts[1].Outcome != core.OutcomePass {
			t.Fatalf("count %d: verdicts=%+v err=%v", count, verdicts, err)
		}
		warning := strings.Contains(verdicts[1].Reason, "small sample")
		if warning != (count < 100) {
			t.Fatalf("count %d: warning=%t, reason=%q", count, warning, verdicts[1].Reason)
		}
	}
}

func TestTR010P99PoolsBothSnapshotBatches(t *testing.T) {
	data := map[string][]byte{
		"jobSummary.json": []byte(`[
			{"elapsedTime":1,"passed":true,"jobConfig":{"name":"vmsnapshot-provision"}},
			{"elapsedTime":2,"passed":true,"jobConfig":{"name":"vmsnapshot-snapshot-1"}},
			{"elapsedTime":3,"passed":true,"jobConfig":{"name":"vmsnapshot-snapshot-2"}}
		]`),
	}
	for batch := 1; batch <= 2; batch++ {
		rows := make([]snapshotLatency, 0, 50)
		for i := 1; i <= 50; i++ {
			rows = append(rows, snapshotLatency{VSName: fmt.Sprintf("batch-%d-vm-%d", batch, i), VSReadyLatency: float64((batch-1)*50 + i)})
		}
		raw, err := json.Marshal(rows)
		if err != nil {
			t.Fatal(err)
		}
		data[fmt.Sprintf("volumeSnapshotLatencyMeasurement-batch-%d.json", batch)] = raw
	}
	result, err := parseResults("TR-VIRT-010", data, 100)
	if err != nil {
		t.Fatal(err)
	}
	if result.Native != core.OutcomePass {
		t.Fatalf("native outcome = %s, want pass", result.Native)
	}
	for _, want := range []struct {
		name, percentile string
		value            float64
	}{
		{MetricSnapshotReadyTime, "p99", 99},
		{MetricSnapshotMeasuredCount, "", 100},
		{MetricSnapshotReadyCount, "", 100},
	} {
		if got, ok := metricAt(result, want.name, want.percentile); !ok || got != want.value {
			t.Errorf("%s@%s = %v, %t; want %v", want.name, want.percentile, got, ok, want.value)
		}
	}
}
