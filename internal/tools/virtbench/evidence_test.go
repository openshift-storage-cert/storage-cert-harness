package virtbench

import (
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
