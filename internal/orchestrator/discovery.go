package orchestrator

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/stages"
)

type Runner struct {
	OpenInventory func(context.Context, string, *slog.Logger) (inventory.Cluster, error)
}

type discoverySetup struct {
	runner   Runner
	path     string
	clusters map[string]inventory.Cluster
}

func (s *discoverySetup) SetupInfo() stages.SetupInfo {
	return stages.SetupInfo{Scope: stages.ScopeRun, Key: "discovery"}
}

func (s *discoverySetup) Setup(ctx context.Context, rc *core.RunCtx, _ []core.TestRequirement) error {
	if s.runner.OpenInventory == nil {
		return fmt.Errorf("live runs require an inventory opener")
	}
	cluster, err := s.runner.OpenInventory(ctx, s.path, rc.Logger)
	if err != nil {
		return err
	}
	if cluster == nil {
		return fmt.Errorf("inventory opener returned no cluster")
	}
	s.clusters[s.path] = cluster
	return nil
}

func (s *discoverySetup) Teardown(context.Context, *core.RunCtx, []core.TestRequirement) error {
	s.clusters[s.path].Close()
	return nil
}

// Keep setup state local to this plan and scope failures to the affected live TRs.
func (r Runner) discoverySetups(trs []core.TestRequirement, clusters map[string]inventory.Cluster) []scopedSetup {
	var setups []scopedSetup
	index := map[string]int{}
	for _, tr := range trs {
		path, live := liveCluster(tr)
		if !live {
			continue
		}
		i, exists := index[path]
		if !exists {
			i = len(setups)
			index[path] = i
			provider := &discoverySetup{runner: r, path: path, clusters: clusters}
			setups = append(setups, scopedSetup{provider: provider, label: fmt.Sprintf("run/%s-%d", provider.SetupInfo().Key, i+1)})
		}
		setups[i].trs = append(setups[i].trs, tr)
	}
	return setups
}
