package clustercheck

import (
	"context"
	"fmt"
	"os/exec"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

// CheckCRD returns a Finding indicating whether the specified CRD exists on the
// cluster. Use with RunCtx.CheckOnce() to cache results across tools.
func CheckCRD(ctx context.Context, cli, crdName string) core.Finding {
	cliOk, emptyCliFinding := isCliOk(cli, core.FindingCheckCRD, fmt.Sprintf("CRD %s", crdName))
	if !cliOk {
		return emptyCliFinding
	}
	return CRDExists(ctx, cli, crdName)
}

// CheckBinary returns a Finding indicating whether the specified binary is
// available on PATH. Use with RunCtx.CheckOnce() to cache results across tools.
func CheckBinary(binaryName string) core.Finding {
	_, err := exec.LookPath(binaryName)
	if err != nil {
		return core.Finding{
			Check:   core.FindingCheckBinary,
			Level:   core.FindingLevelError,
			Message: fmt.Sprintf("host execution needs %q on PATH: %v", binaryName, err),
		}
	}
	return core.Finding{
		Check:   core.FindingCheckBinary,
		Level:   core.FindingLevelInfo,
		Message: fmt.Sprintf("host binary found: %s", binaryName),
	}
}

// CheckStorageClass returns a Finding indicating whether the specified
// StorageClass exists on the cluster. Use with RunCtx.CheckOnce() to cache
// results across tools.
func CheckStorageClass(ctx context.Context, cli, scName string) core.Finding {
	if scName == "" {
		return core.Finding{
			Check:   core.FindingCheckStorageClass,
			Level:   core.FindingLevelSkip,
			Message: "storage class existence: no storage_class configured",
		}
	}
	cliOk, emptyCliFinding := isCliOk(cli, core.FindingCheckStorageClass, fmt.Sprintf("storage class %q existence", scName))
	if !cliOk {
		return emptyCliFinding
	}
	return StorageClassExists(ctx, cli, scName)
}

// CheckVolumePopulator returns a Finding indicating whether the cluster has
// registered a populator for the requested CDI source kind. Use with
// RunCtx.CheckOnce() to cache results across tools.
func CheckVolumePopulator(ctx context.Context, cli, group, kind string) core.Finding {
	const check = "volume_populator"
	cliOk, emptyCliFinding := isCliOk(cli, check, fmt.Sprintf("VolumePopulator %s/%s", group, kind))
	if !cliOk {
		return emptyCliFinding
	}
	hasPopulator, err := HasVolumePopulator(ctx, cli, group, kind)
	if err != nil {
		return core.Finding{
			Check:   check,
			Level:   core.FindingLevelError,
			Message: fmt.Sprintf("checking VolumePopulator %s/%s: %v", group, kind, err),
		}
	}
	if hasPopulator {
		return core.Finding{
			Check:   check,
			Level:   core.FindingLevelInfo,
			Message: fmt.Sprintf("VolumePopulator %s/%s registered", group, kind),
		}
	}
	return core.Finding{
		Check:   check,
		Level:   core.FindingLevelInfo,
		Message: fmt.Sprintf("VolumePopulator %s/%s not registered", group, kind),
	}
}
