package kubeburner

import (
	"math"
	"strings"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

func TestTR010SnapshotsPerVM(t *testing.T) {
	for _, tc := range []struct{ replicas, perVM, total int }{
		{5, 5, 25}, {50, 2, 100}, {3, 2, 6},
	} {
		tr := core.TestRequirement{ID: "TR-VIRT-010", Params: map[string]any{
			"replicas": tc.replicas, "snapshots_per_vm": tc.perVM,
		}}
		p, err := resolveParams(tr)
		if err != nil || p.SnapshotCount != tc.total || p.SnapshotsPerVM != tc.perVM {
			t.Fatalf("%+v: params = %+v, error = %v", tc, p, err)
		}
	}
}

func TestTR010RejectsInvalidSnapshotsPerVM(t *testing.T) {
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
		{"overflow", map[string]any{"replicas": math.MaxInt, "snapshots_per_vm": 2}, "exceeds"},
		{"invalid namespace", map[string]any{"replicas": 5, "snapshots_per_vm": 2, "namespace": "Invalid_Name"}, "namespace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolveParams(core.TestRequirement{ID: "TR-VIRT-010", Params: tc.params})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("resolveParams = %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func TestTR027SnapshotCountSemanticsUnchanged(t *testing.T) {
	for _, count := range []int{0, 1, 250} {
		p, err := resolveParams(core.TestRequirement{ID: "TR-VIRT-027", Params: map[string]any{
			"replicas": 1, "snapshot_count": count,
		}})
		if err != nil || p.Replicas != 1 || p.SnapshotCount != count || p.legacySnapshotJob {
			t.Fatalf("count %d: params %+v, error %v", count, p, err)
		}
	}
}

func TestLegacySnapshotCountDefaultsToReplicas(t *testing.T) {
	p, err := resolveParams(core.TestRequirement{Params: map[string]any{"replicas": 3}})
	if err != nil || p.Replicas != 3 || p.SnapshotCount != 3 || !p.legacySnapshotJob {
		t.Fatalf("params = %+v, err = %v, want legacy job with 3 snapshots", p, err)
	}
}

func TestInvalidSnapshotCounts(t *testing.T) {
	for _, tc := range []struct {
		trID            string
		replicas, count int
	}{
		{"", 0, 1}, {"", -1, 1}, {"", 1, 0}, {"", 1, -1}, {"TR-VIRT-027", 2, 250},
	} {
		_, err := resolveParams(core.TestRequirement{ID: tc.trID, Params: map[string]any{"replicas": tc.replicas, "snapshot_count": tc.count}})
		if err == nil {
			t.Errorf("%+v: invalid input accepted", tc)
		}
	}
}
