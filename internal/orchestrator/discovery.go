package orchestrator

import (
	"context"
	"fmt"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/stages"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

type Runner struct {
	ProvisionDiscovery func(context.Context, *rest.Config) (k8s.DiscoveryService, error)
}

type discoverySetup struct {
	runner  Runner
	path    string
	cluster *cleanupCluster
}

func (s *discoverySetup) SetupInfo() stages.SetupInfo {
	return stages.SetupInfo{Scope: stages.ScopeRun, Key: "discovery"}
}

func (s *discoverySetup) Setup(ctx context.Context, rc *core.RunCtx, _ []core.TestRequirement) error {
	if s.runner.ProvisionDiscovery == nil {
		return fmt.Errorf("live runs require a discovery provider")
	}
	cfg, err := kube.Config(s.path)
	if err != nil {
		return err
	}
	trackerConfig := rest.CopyConfig(cfg)
	trackerConfig.Burst = max(trackerConfig.Burst, 64)
	s.cluster.client, err = dynamic.NewForConfig(trackerConfig)
	if err != nil {
		return err
	}
	s.cluster.workloads, err = k8s.DiscoverWorkloadKinds(ctx, trackerConfig, rc.Logger)
	if err != nil {
		return err
	}
	service, err := s.runner.ProvisionDiscovery(ctx, cfg)
	if err != nil {
		return err
	}
	if service == nil {
		return fmt.Errorf("discovery provider returned no service")
	}
	s.cluster.discovery = service
	return nil
}

func (s *discoverySetup) Teardown(ctx context.Context, _ *core.RunCtx, _ []core.TestRequirement) error {
	return s.cluster.discovery.Close(ctx)
}

// Keep setup state local to this plan and scope failures to the affected live TRs.
func (r Runner) discoverySetups(trs []core.TestRequirement, clusters map[string]*cleanupCluster) []scopedSetup {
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
			cluster := &cleanupCluster{}
			clusters[path] = cluster
			provider := &discoverySetup{runner: r, path: path, cluster: cluster}
			setups = append(setups, scopedSetup{provider: provider, label: fmt.Sprintf("run/%s-%d", provider.SetupInfo().Key, i+1)})
		}
		setups[i].trs = append(setups[i].trs, tr)
	}
	return setups
}
