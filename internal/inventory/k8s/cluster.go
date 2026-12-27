package k8s

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/kube"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// Cluster holds the client and discovery service shared by executions on a cluster.
type Cluster struct {
	client    dynamic.Interface
	discovery DiscoveryService
	workloads WorkloadDiscovery
	logger    *slog.Logger
}

func OpenCluster(ctx context.Context, cfg *rest.Config, logger *slog.Logger, provision func(context.Context, *rest.Config) (DiscoveryService, error)) (*Cluster, error) {
	trackerConfig := rest.CopyConfig(cfg)
	trackerConfig.Burst = max(trackerConfig.Burst, 64)
	client, err := dynamic.NewForConfig(trackerConfig)
	if err != nil {
		return nil, err
	}
	workloads, err := DiscoverWorkloadKinds(ctx, trackerConfig, logger)
	if err != nil {
		return nil, err
	}
	service, err := provision(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if nilImplementation(service) {
		return nil, fmt.Errorf("discovery provider returned no service")
	}
	return &Cluster{client: client, discovery: service, workloads: workloads, logger: logger}, nil
}

func (c *Cluster) BeginExecution(ctx context.Context, id string, names []string, executionLabel string) (*ExecutionInventory, error) {
	tracker := NewTracker(c.client, RESTMapper(), c.discovery.Projector(), kube.ExecutionLabel, executionLabel)
	if c.logger != nil {
		tracker.logger = c.logger
	}
	return BeginExecution(ctx, tracker, id, names, c.discovery, executionLabel, c.workloads)
}

func (c *Cluster) Close(ctx context.Context) error {
	return c.discovery.Close(ctx)
}
