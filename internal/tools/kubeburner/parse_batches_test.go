package kubeburner

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

func TestSnapshotParserPoolsAndCountsBothBatches(t *testing.T) {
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
	for _, trID := range []string{"TR-VIRT-010", "TR-VIRT-027"} {
		res, err := parseResults(trID, data, 100)
		if err != nil || res.Native != core.OutcomePass {
			t.Fatalf("%s: native = %s, error = %v", trID, res.Native, err)
		}
		for _, want := range []struct {
			name, percentile string
			value            float64
		}{
			{MetricSnapshotReadyTime, "p99", 99},
			{MetricSnapshotMeasuredCount, "", 100},
			{MetricSnapshotReadyCount, "", 100},
		} {
			if got, ok := metricAt(res, want.name, want.percentile); !ok || got != want.value {
				t.Errorf("%s: %s@%s = %v, %t; want %v, true", trID, want.name, want.percentile, got, ok, want.value)
			}
		}
	}
}
