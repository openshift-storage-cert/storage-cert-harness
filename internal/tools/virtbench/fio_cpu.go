package virtbench

import (
	"fmt"
	"strconv"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/manifest"
)

// Virtbench's FIO command overrides a VM template's CPU configuration whenever
// --vm-cpus and --vm-cpu-request are omitted: prepare_deployment() substitutes
// its DEFAULT_VM_CPUS (4) and set_vm_cpus() rewrites both domain.cpu.cores and
// resources.requests.cpu (ECOPROJECT-5701). The harness therefore derives the
// flags from the rendered template, which stays the single source of truth for
// guest CPU sizing.

// fioCPUConfig is the CPU sizing declared by a rendered FIO VM manifest.
type fioCPUConfig struct {
	instancetype bool   // spec.instancetype present: it sizes the VM
	vcpus        int    // sockets × cores × threads; 0 when the template declares no sizing
	cpuRequest   string // resources.requests.cpu; "" when absent
}

// fioCPUArgs derives --vm-cpus/--vm-cpu-request from a rendered FIO VM
// manifest. It returns the flags to append, a warning when the template
// declares no CPU sizing (virtbench's default will apply), or an error for
// invalid CPU fields. Explicit flags already present in args always win: when
// either flag is present, nothing is derived.
func fioCPUArgs(rendered []byte, args []string) (flags []string, warning string, err error) {
	if _, explicit := argument(args, "--vm-cpus"); explicit {
		return nil, "", nil
	}
	if _, explicit := argument(args, "--vm-cpu-request"); explicit {
		return nil, "", nil
	}
	cfg, err := readFIOCPUConfig(rendered)
	if err != nil {
		return nil, "", err
	}
	switch {
	case cfg.instancetype:
		// Virtbench rejects --vm-cpus for instancetype templates and keeps
		// the instancetype's size.
		return nil, "", nil
	case cfg.vcpus == 0:
		return nil, "FIO VM template declares no CPU configuration; virtbench will apply its default (4 vCPUs, CPU request 4)", nil
	case cfg.cpuRequest == "":
		// Without --vm-cpu-request virtbench sizes the request to the vCPU count.
		return []string{"--vm-cpus", strconv.Itoa(cfg.vcpus)}, "", nil
	default:
		return []string{"--vm-cpus", strconv.Itoa(cfg.vcpus), "--vm-cpu-request", cfg.cpuRequest}, "", nil
	}
}

// readFIOCPUConfig extracts the CPU sizing from a rendered VM manifest.
func readFIOCPUConfig(rendered []byte) (fioCPUConfig, error) {
	documents, err := manifest.Documents(rendered)
	if err != nil {
		return fioCPUConfig{}, fmt.Errorf("virtbench: read FIO VM CPU config: %w", err)
	}
	for _, object := range documents {
		if object["kind"] != "VirtualMachine" {
			continue
		}
		spec := mapping(object, "spec")
		if len(spec) == 0 {
			return fioCPUConfig{}, fmt.Errorf("virtbench: FIO VM template requires a spec mapping")
		}
		if _, present := spec["instancetype"]; present {
			return fioCPUConfig{instancetype: true}, nil
		}
		domain := mapping(mapping(mapping(spec, "template"), "spec"), "domain")
		return readDomainCPU(domain)
	}
	return fioCPUConfig{}, fmt.Errorf("virtbench: FIO VM template must contain one VirtualMachine")
}

// readDomainCPU reads domain.cpu sizing and the CPU request. Sizing defaults
// follow KubeVirt (sockets/cores/threads default to 1); a cpu section without
// any sizing field counts as "no configuration".
func readDomainCPU(domain map[string]any) (fioCPUConfig, error) {
	cpu := mapping(domain, "cpu")
	if len(cpu) == 0 {
		return fioCPUConfig{}, nil
	}
	cores, coresSet, err := cpuSizeField(cpu, "cores")
	if err != nil {
		return fioCPUConfig{}, err
	}
	sockets, socketsSet, err := cpuSizeField(cpu, "sockets")
	if err != nil {
		return fioCPUConfig{}, err
	}
	threads, threadsSet, err := cpuSizeField(cpu, "threads")
	if err != nil {
		return fioCPUConfig{}, err
	}
	if !coresSet && !socketsSet && !threadsSet {
		return fioCPUConfig{}, nil
	}
	var cfg fioCPUConfig
	cfg.vcpus = sockets * cores * threads
	if raw, present := mapping(mapping(domain, "resources"), "requests")["cpu"]; present {
		request, ok := quantity(raw)
		if !ok {
			return fioCPUConfig{}, fmt.Errorf("virtbench: FIO VM template requests.cpu %v is not a CPU quantity", raw)
		}
		cfg.cpuRequest = request
	}
	return cfg, nil
}

// cpuSizeField reads a domain.cpu sizing field. Absent fields default to 1
// (KubeVirt's default); present fields must be whole numbers >= 1.
func cpuSizeField(cpu map[string]any, field string) (value int, present bool, err error) {
	raw, ok := cpu[field]
	if !ok || raw == nil {
		return 1, false, nil
	}
	switch typed := raw.(type) {
	case int:
		value = typed
	case float64:
		if typed != float64(int(typed)) {
			return 0, true, fmt.Errorf("virtbench: FIO VM template cpu.%s must be a whole number, got %v", field, raw)
		}
		value = int(typed)
	default:
		return 0, true, fmt.Errorf("virtbench: FIO VM template cpu.%s must be an integer, got %v", field, raw)
	}
	if value < 1 {
		return 0, true, fmt.Errorf("virtbench: FIO VM template cpu.%s must be >= 1, got %d", field, value)
	}
	return value, true, nil
}

// quantity renders a Kubernetes CPU quantity (string or number) as a string.
func quantity(raw any) (string, bool) {
	switch typed := raw.(type) {
	case string:
		return typed, typed != ""
	case int:
		return strconv.Itoa(typed), true
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64), true
	default:
		return "", false
	}
}

// mapping returns object[key] as a mapping; nil when absent or not a mapping.
func mapping(object map[string]any, key string) map[string]any {
	value, _ := object[key].(map[string]any)
	return value
}
