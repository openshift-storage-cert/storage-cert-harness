package k8s

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
)

// Cluster holds the client and discovery factory shared by executions on a cluster.
type Cluster struct {
	client    dynamic.Interface
	meta      metadata.Interface
	discovery DiscoveryFactory
	workloads WorkloadDiscovery
	logger    *slog.Logger
}

func OpenCluster(ctx context.Context, cfg *rest.Config, logger *slog.Logger, factory DiscoveryFactory) (*Cluster, error) {
	if nilImplementation(factory) {
		return nil, fmt.Errorf("missing inventory discovery factory")
	}
	trackerConfig := rest.CopyConfig(cfg)
	// Twenty-three streams and lazy reads replace thousands of requests; a
	// generous token bucket keeps initial sync and lazy GETs off the floor.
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
	return &Cluster{client: client, meta: metaClient, discovery: factory, workloads: workloads, logger: logger}, nil
}

func (c *Cluster) BeginExecution(ctx context.Context, id string, names []string, executionLabel string) (inventory.Execution, error) {
	tracker := NewTracker(c.client, c.meta, RESTMapper(), c.discovery.Projector(), kube.ExecutionLabel, executionLabel)
	if c.logger != nil {
		tracker.logger = c.logger
	}
	return BeginExecution(ctx, tracker, id, names, c.discovery, executionLabel, c.workloads)
}
