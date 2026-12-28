package kubeburnerocp

import (
	"fmt"
	"maps"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

const (
	WorkloadPVCDensity    = "pvc-density"
	WorkloadVirtMigration = "virt-migration"
	WorkloadVirtParallel  = "virt-parallel"
	resultsSubdir         = "kubeburner-results"
)

// Params identifies the workload; per-flag values stay in Raw (the plan's TR
// params) and are type-checked as they render via workloadSpecs.
type Params struct {
	Workload string
	Raw      map[string]any
}

func resolveParams(trs []core.TestRequirement) Params {
	if len(trs) == 0 || trs[0].Params == nil {
		return Params{}
	}
	p := Params{Raw: trs[0].Params}
	if v, ok := core.AsString(p.Raw["workload"]); ok {
		p.Workload = v
	}
	return p
}

// normalized checks the workload's scale params and derives the upstream flags from them.
func (p Params) normalized() (Params, workloadSpec, error) {
	if p.Workload == "" {
		return p, workloadSpec{}, fmt.Errorf("kube-burner-ocp: missing required param %q", "workload")
	}
	spec, ok := workloadSpecs[p.Workload]
	if !ok {
		return p, workloadSpec{}, fmt.Errorf("kube-burner-ocp: unknown workload %q", p.Workload)
	}
	if spec.normalize != nil {
		raw, err := spec.normalize(p.Raw)
		if err != nil {
			return p, workloadSpec{}, err
		}
		p.Raw = raw
	}
	return p, spec, nil
}

func (p Params) validate() error {
	p, spec, err := p.normalized()
	if err != nil {
		return err
	}
	for _, set := range [][]argSpec{spec.args, globalArgs} {
		for _, a := range set {
			if _, err := renderArg(p.Raw, a); err != nil {
				return err
			}
		}
	}
	return nil
}

// Upstream migrates iterations * iteration_vms VMs in one job, so concurrency fixes both other flags.
func virtMigrationParams(raw map[string]any) (map[string]any, error) {
	concurrency, ok := core.AsInt(raw["concurrency"])
	if !ok || concurrency <= 0 {
		return nil, fmt.Errorf("virt-migration: concurrency must be a positive integer")
	}
	iterations, ok := core.AsInt(raw["iterations"])
	if !ok || iterations <= 0 || concurrency%iterations != 0 {
		return nil, fmt.Errorf("virt-migration: iterations must be a positive divisor of concurrency")
	}
	p := maps.Clone(raw)
	for key, want := range map[string]int{"iteration_vms": concurrency / iterations, "migration_qps": concurrency} {
		if value, present := raw[key]; present {
			if n, ok := core.AsInt(value); !ok || n != want {
				return nil, fmt.Errorf("virt-migration: %s must be %d for concurrency %d", key, want, concurrency)
			}
		}
		p[key] = want
	}
	return p, nil
}

// vms sizes the first iteration; initial_vms is its upstream spelling.
func virtParallelParams(raw map[string]any) (map[string]any, error) {
	vms, ok := core.AsInt(raw["vms"])
	if !ok || vms <= 0 {
		return nil, fmt.Errorf("virt-parallel: vms must be a positive integer")
	}
	p := maps.Clone(raw)
	for key, def := range map[string]int{"initial_vms": vms, "increment": 0, "max_iterations": 1} {
		if _, ok := p[key]; !ok {
			p[key] = def
		}
		n, valid := core.AsInt(p[key])
		if !valid || n < 0 || (key != "increment" && n == 0) {
			return nil, fmt.Errorf("virt-parallel: %s must be a valid bounded integer", key)
		}
		if key == "initial_vms" && n != vms {
			return nil, fmt.Errorf("virt-parallel: initial_vms must match vms")
		}
	}
	for _, flag := range []string{"skip_migration_job", "skip_resize_job", "skip_restart_job", "skip_snapshot_job"} {
		if val, exists := p[flag]; exists {
			b, ok := core.AsBool(val)
			if !ok || b {
				return nil, fmt.Errorf("virt-parallel: certification requires %s=false", flag)
			}
		}
	}
	return p, nil
}
