// Package kubeburnerocp integrates kube-burner-ocp (many workloads, one adapter; the workload is selected per TR by the plan).
package kubeburnerocp

import (
	"github.com/openshift-storage-cert/storage-cert-harness/internal/registry"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/stages"
)

func init() {
	provides := []string{"TR-STOR-006", "TR-VIRT-004", "TR-VIRT-019"}

	evals := map[string]stages.Evaluator{
		"TR-STOR-006": populationEvaluator{workload: WorkloadPVCDensity},
		"TR-VIRT-004": populationEvaluator{workload: WorkloadVirtMigration},
	}
	evals["TR-VIRT-019"] = virtParallelEvaluator{}
	registry.Register(stages.ToolIntegration{
		Name:              "kube-burner-ocp",
		Provides:          provides,
		Preflight:         preflight{},
		Provisioner:       provisioner{},
		Runner:            runner{},
		LogCollector:      collector{},
		ResultParser:      parser{},
		Teardown:          teardown{},
		Evaluators:        evals,
		ParallelSafe:      false,
		ExclusivityGroups: []string{"kube-burner", "cdi", "storage"},
	})
}
