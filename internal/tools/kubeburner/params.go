package kubeburner

import (
	"fmt"
	"strconv"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

const (
	resultsSubdir = "kubeburner-results"

	// DefaultVMImage is the neutral fallback containerDisk when no vm_image is set.
	DefaultVMImage  = "quay.io/kubevirt/cirros-container-disk-demo:latest"
	defaultNS       = "storage-cert-vmsnapshot"
	defaultMaxWait  = "1h"
	defaultQPS      = 20
	defaultBurst    = 20
	defaultDiskSize = "10Gi"
)

// Params holds resolved workload inputs. The backend supplies the storage class.
type Params struct {
	Replicas       int
	SnapshotCount  int
	SnapshotsPerVM int
	VMImage        string
	DiskSize       string
	QPS            int
	Burst          int
	MaxWait        string
	NS             string
	UsePopulator   bool

	legacySnapshotJob bool
}

func resolveParams(tr core.TestRequirement) (Params, error) {
	raw := tr.Params
	p := Params{
		VMImage: DefaultVMImage, DiskSize: defaultDiskSize, QPS: defaultQPS,
		Burst: defaultBurst, MaxWait: defaultMaxWait, NS: defaultNS, UsePopulator: true,
	}
	p.Replicas, _ = core.AsInt(raw["replicas"])
	if s, ok := core.AsString(raw["disk_size"]); ok && s != "" {
		p.DiskSize = s
	}
	if s, ok := core.AsString(raw["vm_image"]); ok && s != "" {
		p.VMImage = s
	}
	if n, ok := core.AsInt(raw["qps"]); ok {
		p.QPS = n
	}
	if n, ok := core.AsInt(raw["burst"]); ok {
		p.Burst = n
	}
	if s, ok := core.AsString(raw["max_wait"]); ok && s != "" {
		p.MaxWait = s
	}
	if s, ok := core.AsString(raw["namespace"]); ok && s != "" {
		p.NS = s
	}
	if p.Replicas < 1 {
		return p, fmt.Errorf("kube-burner: param %q must be >= 1", "replicas")
	}
	scenario := scenarioFor(tr.ID)
	if scenario.ResolveSnapshots != nil {
		return scenario.ResolveSnapshots(raw, p)
	}
	return resolveSnapshotCount(raw, p, scenario)
}

func resolveSnapshotCount(raw map[string]any, p Params, scenario snapshotScenario) (Params, error) {
	if scenario.SingleSourceVolume && p.Replicas != 1 {
		return p, fmt.Errorf("kube-burner: TR-VIRT-027 requires exactly one source volume (replicas=1)")
	}
	if value, present := raw["snapshot_count"]; present {
		count, ok := core.AsInt(value)
		if !ok || count < 0 || (count == 0 && !scenario.AllowZeroSnapshots) {
			minimum := 1
			if scenario.AllowZeroSnapshots {
				minimum = 0
			}
			return p, fmt.Errorf("kube-burner: param %q must be >= %d", "snapshot_count", minimum)
		}
		p.SnapshotCount = count
		return p, nil
	}
	p.SnapshotCount = p.Replicas
	p.legacySnapshotJob = true
	return p, nil
}

// buildEnv supplies scalar workload values to kube-burner's native renderer.
func buildEnv(p Params, storageClass string, ownsNamespace bool) []string {
	return []string{
		"REPLICAS=" + strconv.Itoa(p.Replicas),
		"SNAPSHOT_COUNT=" + strconv.Itoa(p.SnapshotCount),
		"LEGACY_SNAPSHOT_JOB=" + strconv.FormatBool(p.legacySnapshotJob),
		"HARNESS_OWNS_NAMESPACE=" + strconv.FormatBool(ownsNamespace),
		"VM_IMAGE=" + p.VMImage,
		"DISK_SIZE=" + p.DiskSize,
		"STORAGE_CLASS=" + storageClass,
		"NAMESPACE=" + p.NS,
		"USE_POPULATOR=" + strconv.FormatBool(p.UsePopulator),
		"MAX_WAIT=" + p.MaxWait,
		"QPS=" + strconv.Itoa(p.QPS),
		"BURST=" + strconv.Itoa(p.Burst),
	}
}
