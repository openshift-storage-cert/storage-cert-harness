package kubeburner

import (
	"fmt"
	"math"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/util/validation"
)

func resolveVirt010Snapshots(raw map[string]any, p Params) (Params, error) {
	if _, present := raw["snapshot_count"]; present {
		return p, fmt.Errorf("kube-burner: TR-VIRT-010 no longer accepts %q; set %q instead", "snapshot_count", "snapshots_per_vm")
	}
	perVM, ok := exactInt(raw["snapshots_per_vm"])
	if !ok || perVM < 2 {
		return p, fmt.Errorf("kube-burner: param %q must be an integer >= 2", "snapshots_per_vm")
	}
	if p.Replicas > math.MaxInt/perVM {
		return p, fmt.Errorf("kube-burner: replicas multiplied by snapshots_per_vm exceeds the supported integer range")
	}
	if errs := validation.IsDNS1123Label(p.NS); len(errs) != 0 {
		return p, fmt.Errorf("kube-burner: invalid namespace prefix %q: %v", p.NS, errs)
	}
	p.SnapshotsPerVM = perVM
	p.SnapshotCount = p.Replicas * perVM
	return p, nil
}

func exactInt(value any) (int, bool) {
	switch n := value.(type) {
	case float64:
		if math.Trunc(n) != n || n < float64(math.MinInt) || n >= -float64(math.MinInt) {
			return 0, false
		}
	case int64:
		if n < int64(math.MinInt) || n > int64(math.MaxInt) {
			return 0, false
		}
	}
	return core.AsInt(value)
}
