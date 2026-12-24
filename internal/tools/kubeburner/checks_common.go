package kubeburner

import (
	"context"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/clustercheck"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

// commonChecks performs tool-level preflight checks that all kubeburner TRs need.
// These checks are not TR-specific.
func commonChecks(ctx context.Context, rc *core.RunCtx, cli string, trs []core.TestRequirement) []core.Finding {
	var findings []core.Finding

	// Binary availability
	findings = append(findings, rc.CheckOnce(ctx, "binary:kube-burner",
		func(ctx context.Context) core.Finding {
			return clustercheck.CheckBinary("kube-burner")
		}))

	// Storage class existence
	sc := ""
	if rc.Backend != nil {
		sc = rc.Backend.StorageClass
	}
	if sc == "" {
		findings = append(findings, core.Finding{
			Level:   core.FindingLevelError,
			Message: "kube-burner: storage_class required (pass --backends/--backend)",
		})
	} else {
		findings = append(findings, rc.CheckOnce(ctx, "storageclass:"+sc,
			func(ctx context.Context) core.Finding {
				return clustercheck.CheckStorageClass(ctx, cli, sc)
			}))
		findings = append(findings, core.Finding{Level: core.FindingLevelInfo, Message: "storage_class=" + sc})
	}

	// Cluster capabilities needed by all kubeburner TRs
	findings = append(findings, rc.CheckOnce(ctx, "crd:kubevirts.kubevirt.io",
		func(ctx context.Context) core.Finding {
			return clustercheck.CheckCRD(ctx, cli, "kubevirts.kubevirt.io")
		}))

	findings = append(findings, rc.CheckOnce(ctx, "crd:datavolumes.cdi.kubevirt.io",
		func(ctx context.Context) core.Finding {
			return clustercheck.CheckCRD(ctx, cli, "datavolumes.cdi.kubevirt.io")
		}))

	// CDI VolumeImportSource populator check (cached for reuse in preflight.go)
	findings = append(findings, rc.CheckOnce(ctx, "populator:cdi.kubevirt.io/VolumeImportSource",
		func(ctx context.Context) core.Finding {
			return clustercheck.CheckVolumePopulator(ctx, cli, "cdi.kubevirt.io", "VolumeImportSource")
		}))

	return findings
}

func snapshotPrerequisites(ctx context.Context, rc *core.RunCtx, cli, trID string) []core.Finding {
	const snapshotCRD = "virtualmachinesnapshots.snapshot.kubevirt.io"
	crd := rc.CheckOnce(ctx, "crd:"+snapshotCRD, func(ctx context.Context) core.Finding {
		return clustercheck.CheckCRD(ctx, cli, snapshotCRD)
	})
	findings := []core.Finding{crd, clustercheck.WaitForCreateSupported(ctx, "")}
	for i := range findings {
		if findings[i].Level == core.FindingLevelError {
			findings[i].BlocksTRs = []string{trID}
		}
	}
	return findings
}
