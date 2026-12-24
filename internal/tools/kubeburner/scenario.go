package kubeburner

import (
	"context"
	"fmt"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

type snapshotScenario struct {
	TemplateDir        string
	SnapshotsPerVolume bool
	SingleSourceVolume bool
	AllowZeroSnapshots bool

	ResolveSnapshots   func(map[string]any, Params) (Params, error)
	Preflight          func(context.Context, core.TestRequirement, *core.RunCtx, string, Params) []core.Finding
	ProvisionNamespace func(context.Context, *core.RunCtx, *core.Bag, snapshotExecution) error
	Teardown           func(context.Context, *core.RunCtx, *core.Bag, snapshotExecution) error
}

var snapshotScenarios = map[string]snapshotScenario{
	"TR-VIRT-010": {
		TemplateDir:        workloadTemplatesDir,
		ResolveSnapshots:   resolveVirt010Snapshots,
		Preflight:          checksForVirt010,
		ProvisionNamespace: provisionOwnedNamespace,
		Teardown:           teardownOwnedNamespace,
	},
	"TR-VIRT-027": {
		TemplateDir:        workloadTemplatesDir,
		SnapshotsPerVolume: true,
		SingleSourceVolume: true,
		AllowZeroSnapshots: true,
		Preflight:          checksForVirt027,
		Teardown:           teardownLegacyNamespace,
	},
}

func scenarioFor(trID string) snapshotScenario {
	return snapshotScenarios[trID]
}

// snapshotExecution is set only by preflight for a single TR. The standalone
// preflight command can check several TRs but does not provision or run them.
type snapshotExecution struct {
	trID   string
	params Params
	cli    string
}

const executionKey = "snapshot_execution"

func executionFor(bag *core.Bag, trs []core.TestRequirement) (snapshotExecution, error) {
	if len(trs) != 1 {
		return snapshotExecution{}, fmt.Errorf("kube-burner: expected exactly 1 TR, got %d", len(trs))
	}
	if trs[0].ID == "" {
		return snapshotExecution{}, fmt.Errorf("kube-burner: TR has empty id")
	}
	execution, ok := core.GetAs[snapshotExecution](bag, executionKey)
	if !ok || execution.trID != trs[0].ID {
		return snapshotExecution{}, fmt.Errorf("kube-burner: resolved parameters missing for %s (preflight first)", trs[0].ID)
	}
	return execution, nil
}
