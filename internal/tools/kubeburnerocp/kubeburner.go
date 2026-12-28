// Package kubeburnerocp integrates kube-burner-ocp (many workloads, one adapter; the workload is selected per TR by the plan).
package kubeburnerocp

import (
	"github.com/openshift-storage-cert/storage-cert-harness/internal/registry"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/stages"
)

func init() {
	registry.Register(stages.ToolIntegration{
		Name:         "kube-burner-ocp",
		Provides:     []string{"TR-STOR-006", "TR-VIRT-004", "TR-VIRT-019"},
		Preflight:    preflight{},
		Provisioner:  provisioner{},
		Runner:       runner{},
		LogCollector: collector{},
		ResultParser: parser{},
		Teardown:     teardown{},
		Evaluators: map[string]stages.Evaluator{
			"TR-STOR-006": populationEvaluator{workload: WorkloadPVCDensity, scaleParams: []string{"iterations"}},
			"TR-VIRT-004": populationEvaluator{workload: WorkloadVirtMigration, scaleParams: []string{"concurrency", "iterations", "iteration_vms"}},
			"TR-VIRT-019": virtParallelEvaluator{},
		},
		ParallelSafe:      false,
		ExclusivityGroups: []string{"kube-burner", "cdi", "storage"},
	})
}
