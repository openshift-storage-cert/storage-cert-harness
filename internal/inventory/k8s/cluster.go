package k8s

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
)

// Cluster holds the client and discovery factory shared by executions on a cluster.
type Cluster struct {
	tracker   *K8sTracker
	discovery DiscoveryFactory
	workloads WorkloadDiscovery
	sampleDir string
	logger    *slog.Logger
}

func OpenCluster(ctx context.Context, cfg *rest.Config, logger *slog.Logger, factory DiscoveryFactory) (*Cluster, error) {
	if nilImplementation(factory) {
		return nil, fmt.Errorf("missing inventory discovery factory")
	}
	trackerConfig := rest.CopyConfig(cfg)
	// Allow shared watch startup and discovery reads to use the same client budget.
	trackerConfig.Burst = max(trackerConfig.Burst, 100)
	trackerConfig.QPS = max(trackerConfig.QPS, 50)
	client, err := dynamic.NewForConfig(trackerConfig)
	if err != nil {
		return nil, err
	}
	metaClient, err := metadata.NewForConfig(trackerConfig)
	if err != nil {
		return nil, err
	}
	workloads, err := DiscoverWorkloadKinds(ctx, trackerConfig, logger)
	if err != nil {
		return nil, err
	}
	tracker := NewTracker(client, metaClient, RESTMapper(), factory.Projector())
	if logger != nil {
		tracker.logger = logger
	}
	tracker.watchRules = factory.WatchRules()
	if err := tracker.Start(ctx, slices.AppendSeq(slices.Clone(workloads.Kinds), maps.Keys(tracker.watchRules))); err != nil {
		return nil, err
	}
	return &Cluster{tracker: tracker, discovery: factory, workloads: workloads, logger: logger}, nil
}

func (c *Cluster) WithInventorySamples(dir string) *Cluster {
	configured := *c
	configured.sampleDir = dir
	return &configured
}

func (c *Cluster) BeginExecution(ctx context.Context, id string, names []string, executionLabel string) (inventory.Execution, error) {
	execution, err := beginExecution(ctx, c.tracker, id, names, c.discovery, executionLabel, c.workloads, c.logger)
	if err != nil {
		return nil, err
	}
	if c.sampleDir != "" {
		path := filepath.Join(c.sampleDir, "inventory-"+id+".jsonl")
		execution.workers.Go(func() { execution.sampleInventory(path) })
	}
	return execution, nil
}

func (c *Cluster) Close() { c.tracker.Close() }
