package virtbench

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/grader"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/registry"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/stages"
)

// Scenario is the per-subcommand config that the generic engine (engine.go) is
// parameterized over. Everything that differs between virtbench scenarios lives
// here; everything that is the same lives in the engine. Adding a scenario is a
// new row in scenarios below — no engine edits (decisions/0008).
type Scenario struct {
	// ScaleParam names the catalog population established by vms_total.
	ScaleParam string
	VMRange    func(core.TestRequirement) (int, int, error)
	Template   vmTemplateConfig
	// AutomationTool is the KB automation_tool string verbatim; it is the registry
	// key so orchestrator's registry.Get(tr.AutomationTool) resolves this scenario.
	AutomationTool string
	// ProvidesTR is the single TR id this scenario runs.
	ProvidesTR string
	// ResultFile is the JSON file virtbench writes for this scenario.
	ResultFile string
	// NSPrefix is the default namespace prefix virtbench uses for this scenario's
	// test namespaces (overridable per-TR via the "namespace_prefix" param). Used
	// both to build the CLI and by Teardown's leftover-namespace sweep.
	NSPrefix string
	// BuildArgs assembles the CLI from params/backend only (never a threshold).
	// resultsRoot is the harness workdir virtbench must write results into, passed
	// via the scenario's results flag so the collector can find the output.
	BuildArgs func(rc *core.RunCtx, bag *core.Bag, tr core.TestRequirement, resultsRoot string) ([]string, error)
	// Run optionally replaces the shared single-command runner for scenarios that
	// need a supported multi-command tool lifecycle. Nil uses the shared runner.
	Run func(ctx context.Context, rc *core.RunCtx, bag *core.Bag, trs []core.TestRequirement) (stages.RunHandle, error)
	// Parse turns the result file into normalized TestResults for the TR.
	Parse func(data []byte, trID string) ([]core.TestResult, error)
	// StorageClassOptional suppresses the storage_class preflight error for
	// scenarios that operate on existing VMs and don't provision storage.
	StorageClassOptional bool

	// The fields below are optional hooks a scenario sets when it needs more than
	// the generic plumbing; every clone/disk-ops scenario leaves them zero.

	// Preflight runs extra scenario-specific checks after the generic ones (binary,
	// storage_class). Hooks must report skips without contacting the cluster in
	// replay mode. Nil adds nothing.
	Preflight func(ctx context.Context, rc *core.RunCtx, trs []core.TestRequirement) []core.Finding
	// Provision runs after the generic provisioner made resultsRoot (never in
	// replay), for a scenario that must stage the cluster before Run — drain clones
	// the VMs onto the target here. It may stash bag state for Teardown. Nil skips.
	Provision func(ctx context.Context, rc *core.RunCtx, bag *core.Bag, tr core.TestRequirement, resultsRoot string) error
	// ProvisionVMs, when non-nil, is called by the Provisioner after the results
	// dir is ready and before virtbench runs — for scenarios that need to create
	// VMs on the cluster (e.g. failure-recovery places VMs with node affinity).
	ProvisionVMs func(ctx context.Context, rc *core.RunCtx, bag *core.Bag, trs []core.TestRequirement) error
	// Teardown adds scenario-specific cleanup that the generic engine runs in
	// addition to (before) its namespace sweep, on the same fresh bounded context —
	// drain uncordons the workers it cordoned. Nil adds nothing.
	Teardown func(ctx context.Context, rc *core.RunCtx, bag *core.Bag) error
	// TolerateRunError keeps a non-zero exit from the CLI a graded result, not a
	// pipeline error — drain-nodes exits 1 on a timeout, which is a FAIL to score
	// from the log, not a crash.
	TolerateRunError bool
	// Collect optionally replaces the default single-file collector for scenarios
	// whose result consists of several files.
	Collect func(root string, replay bool) (refs []string, data []byte, err error)
	// CommandCheck verifies that an installed virtbench supports the scenario before
	// the harness starts a live run. Nil means the shared binary check is sufficient.
	CommandCheck []string
	// Validate checks scenario-specific inputs before setup can create cluster resources.
	// Nil means the shared preflight checks are sufficient.
	Validate func(core.TestRequirement) error
	// DetailFile, when set, is a second (per-VM) result file the collector reads
	// so DetailParse can derive metrics the summary can't (e.g. a real
	// percentile from raw samples). Without DetailParse it is supplementary and
	// absence is not fatal; with DetailParse the scenario is graded from it, so
	// a file that cannot be found — or named unambiguously — fails the
	// execution rather than quietly dropping the metric it gates.
	DetailFile string
	// DetailParse returns metrics and the number of distinct VMs measured.
	DetailParse func(data []byte) ([]core.Metric, int, error)
	// DeriveMetrics computes metrics the parser can't, because they depend on TR
	// params the parser never sees (it gets only result bytes). The default
	// evaluator appends them before grading — single-node's max_luns_per_node is
	// successful VMs × num_disks. Nil adds nothing.
	DeriveMetrics func(tr core.TestRequirement, res core.TestResult) []core.Metric
}

// resultsSubdir is this tool's directory under the run's working directory;
// each execution gets its own subtree beneath it (core.RunCtx.ExecutionDir).
const resultsSubdir = "virtbench"

// Result file names virtbench writes with --save-results (see the tool's
// save_results()). Each scenario has its own; SummaryFileName is kept exported for
// the existing datasource-clone golden test.
const (
	SummaryFileName         = "summary_vm_creation_results.json"
	BootStormFileName       = "summary_boot_storm_results.json"
	DiskOpsFileName         = "disk_ops_results.json"
	FIOFileName             = "fio_raw.json"
	FIOSummaryFileName      = "summary_fio_benchmark.json"
	FailureRecoveryFileName = "summary_failure_recovery_results.json"
	// DrainFileName is the log drain-nodes writes with --log-file; it is not JSON —
	// ParseDrain reads the timing and VMI distribution from the human log.
	DrainFileName = "drain.log"
	// DetailCloneFileName is the per-VM detailed results the datasource-clone
	// engine writes alongside the summary; it holds the raw clone_duration_sec
	// samples a percentile is computed from.
	DetailCloneFileName = "vm_creation_results.json"
)

// scenarios is the registry-of-scenarios. Each becomes one ToolIntegration.
var scenarios []Scenario

func configureScenarios() {
	scenarios = []Scenario{
		{
			AutomationTool: "virtbench datasource-clone",
			ProvidesTR:     "TR-VIRT-002",
			ScaleParam:     "num_vms",
			VMRange:        cloneVMRange,
			Template:       vmTemplateConfig{Embedded: singleNodeVMTemplatePath},
			ResultFile:     SummaryFileName,
			NSPrefix:       "virtbench",
			BuildArgs:      datasourceCloneArgs(false, "virtbench"),
			Parse:          ParseSummary,
			// all SLAs (clone_duration / time_to_running / time_to_ping) are measured.
		},
		{
			AutomationTool: "virtbench datasource-clone --boot-storm",
			ProvidesTR:     "TR-VIRT-001",
			ScaleParam:     "num_vms",
			VMRange:        cloneVMRange,
			Template:       vmTemplateConfig{Embedded: singleNodeVMTemplatePath},
			ResultFile:     BootStormFileName,
			NSPrefix:       "virtbench",
			BuildArgs:      datasourceCloneArgs(true, "virtbench"),
			Parse:          ParseBootStorm,
		},
		{
			AutomationTool: "virtbench disk-ops",
			ProvidesTR:     "TR-STOR-001",
			ScaleParam:     "count",
			VMRange:        diskOpsVMRange,
			Template:       vmTemplateConfig{Upstream: "disk-ops-benchmark/vm-template.yaml"},
			ResultFile:     DiskOpsFileName,
			NSPrefix:       "disk-ops",
			BuildArgs:      diskOpsArgs("disk-ops"),
			Parse:          ParseDiskOps,
		},
		{
			// VDI Ready badge (TR-VIRT-018): clone VMs at scale with 2 disks each.
			// Same datasource-clone parser as TR-VIRT-002, but its own BuildArgs
			// (clone_at_scale.go): virtbench's --num-disks flag only labels output,
			// it never adds a disk, so a real 2-disk template is embedded by
			// default; a plan may swap in its own vm_template/num_disks, validated
			// against each other (cloneAtScaleValidate). Only gate: clone_duration.
			AutomationTool: "virtbench datasource-clone --num-disks 2",
			ProvidesTR:     "TR-VIRT-018",
			ScaleParam:     "iteration_clones",
			VMRange:        cloneAtScaleRange,
			Template:       vmTemplateConfig{Embedded: twoDiskVMTemplatePath},
			ResultFile:     SummaryFileName,
			NSPrefix:       "virtbench",
			BuildArgs: func(rc *core.RunCtx, _ *core.Bag, tr core.TestRequirement, resultsRoot string) ([]string, error) {
				return cloneAtScaleArgs("virtbench")(rc, tr, resultsRoot)
			},
			Parse:    ParseSummary,
			Validate: cloneAtScaleValidate,
			// TR-018's gate is p99 clone provisioning; compute it from the per-VM
			// samples (the summary carries only avg/max/min).
			DetailFile:  DetailCloneFileName,
			DetailParse: func(data []byte) ([]core.Metric, int, error) { return clonePercentiles(data, []string{"p99"}) },
		},
		{
			AutomationTool:   "virtbench vm-ops drain-nodes",
			ProvidesTR:       "TR-VIRT-008",
			ScaleParam:       "num_vms",
			VMRange:          drainVMRange,
			Template:         vmTemplateConfig{Embedded: drainVMTemplatePath},
			ResultFile:       DrainFileName,
			NSPrefix:         drainNSPrefix,
			BuildArgs:        drainArgs,
			Parse:            ParseDrain,
			Preflight:        drainPreflight,
			Provision:        drainProvision,
			Teardown:         drainTeardown,
			TolerateRunError: true, // drain-nodes exits 1 on timeout; grade the FAIL from the log
		},
		{
			AutomationTool: "virtbench fio",
			ProvidesTR:     "TR-STOR-002",
			ScaleParam:     "num_vms",
			VMRange:        fioVMRange,
			Template:       vmTemplateConfig{Param: "fio_vm_template", Embedded: fioVMTemplatePath},
			ResultFile:     FIOFileName,
			NSPrefix:       "fio-latency",
			BuildArgs:      fioArgs("fio-latency"),
			Run:            runFIO,
			Parse:          ParseFIO,
			Collect:        collectFIOResults,
			CommandCheck:   []string{fioCommand, "--help"},
			Validate:       fioValidate,
		},
		{
			AutomationTool: "virtbench datasource-clone --single-node",
			ProvidesTR:     "TR-VIRT-013",
			ScaleParam:     "attempt_vms",
			VMRange:        singleNodeVMRange,
			Template:       vmTemplateConfig{Embedded: singleNodeVMTemplatePath},
			ResultFile:     SummaryFileName,
			NSPrefix:       singleNodeNSPrefix,
			BuildArgs: func(rc *core.RunCtx, _ *core.Bag, tr core.TestRequirement, resultsRoot string) ([]string, error) {
				return singleNodeCeilingArgs(singleNodeNSPrefix)(rc, tr, resultsRoot)
			},
			Parse:            ParseSingleNodeCeiling,
			Preflight:        singleNodeCeilingPreflight,
			Validate:         singleNodeCeilingValidate,
			DeriveMetrics:    singleNodeLunMetric,
			TolerateRunError: true, // virtbench exits 1 whenever any VM failed — expected here (singlenode.go)
		},
		{
			// HA badge (TR-VIRT-007): create VMs on the target node with node affinity,
			// then monitor them recovering after a node failure.
			AutomationTool: "virtbench failure-recovery",
			ProvidesTR:     "TR-VIRT-007",
			ScaleParam:     "vm_count",
			VMRange:        recoveryVMRange,
			Template:       vmTemplateConfig{Embedded: failureRecoveryVMTemplatePath},
			ResultFile:     FailureRecoveryFileName,
			NSPrefix:       "failure-recovery",
			BuildArgs:      failureRecoveryArgs("failure-recovery"),
			Parse:          ParseFailureRecovery,
			Validate:       failureRecoveryValidate,
			ProvisionVMs:   provisionFailureRecoveryVMs,
		},
	}

}

// setupGroup is the shared-setup group key every virtbench scenario belongs to.
// Its provider (sshPodSetup, setup.go) creates and cleans up the shared helper;
// individual provisioners recheck it in case a previous scenario evicted it.
const setupGroup = "virtbench"

const vmPasswordParamName = "vm_password"

func init() {
	configureScenarios()
	registry.RegisterSetup(sharedSSHSetup)
	for _, sc := range scenarios {
		registry.Register(stages.ToolIntegration{
			Name:                sc.AutomationTool,
			Image:               "", // no upstream image; phase-1 local-exec (decisions/0007)
			Provides:            []string{sc.ProvidesTR},
			SensitiveParameters: []string{vmPasswordParamName},
			Preflight:           preflight{sc},
			Provisioner:         provisioner{sc},
			Runner:              runner{sc},
			LogCollector:        collector{sc},
			ResultParser:        parser{sc},
			Teardown:            teardown{sc},

			// virtbench drives a whole cluster's storage/virt stack at scale; never
			// overlap it with another job.
			ParallelSafe:      false,
			ExclusivityGroups: []string{"cluster"},

			// All virtbench scenarios share the SSH helper and its cleanup.
			SetupGroups: []string{setupGroup},

			Evaluators: map[string]stages.Evaluator{
				sc.ProvidesTR: scenarioEvaluator{sc},
			},
		})
	}
}

// scenarioEvaluator adds the one piece of virtbench-specific scoring the generic
// grader can't know: a run passes only if every VM succeeded, so a native failure
// fails the TR on its own line and skips SLA grading (an average over an
// incomplete run is meaningless). Measurability is data — the catalog's
// measured_by — so the generic grader
// (grader.GradeSLAs) handles skips and when-scoped bar selection (ADR-0013).
type scenarioEvaluator struct{ sc Scenario }

func (e scenarioEvaluator) Evaluate(_ context.Context, tr core.TestRequirement, res core.TestResult) ([]core.Verdict, error) {
	if e.sc.DeriveMetrics != nil {
		res.Metrics = append(slices.Clone(res.Metrics), e.sc.DeriveMetrics(tr, res)...)
	}
	if res.Native == core.OutcomeFail {
		return []core.Verdict{{
			TR:      tr.ID,
			Item:    "native:all_vms_succeeded",
			Outcome: core.OutcomeFail,
			Reason:  fmt.Sprintf("run incomplete: %d of %d VMs failed", vmCount(res, "vms_failed"), vmCount(res, "vms_total")),
		}}, nil
	}
	observed, err := scenarioEvidence(tr, res)
	if err != nil {
		return nil, err
	}
	res.ObservedParams = observed
	if tr.ID == "TR-VIRT-008" && res.Checks[checkAllEvacuated] == core.OutcomePass && vmCount(res, "vms_total") != drainCheckVMs {
		res.Checks = maps.Clone(res.Checks)
		res.Checks[checkAllEvacuated] = core.OutcomeSkip
	}
	graded := grader.GradeSLAs(tr, res)
	if e.sc.AutomationTool == "virtbench fio" && vmCount(res, "vms_total") > 1 {
		for i := range graded {
			if graded[i].Outcome == core.OutcomeError {
				continue
			}
			if graded[i].Item == "sla:read_latency@p99" || graded[i].Item == "sla:write_latency@p99" {
				graded[i].Reason = fmt.Sprintf("worst per-VM p99 across %d VMs", vmCount(res, "vms_total"))
			}
		}
	}
	var out []core.Verdict
	out = append(out, graded...)
	out = append(out, grader.GradeChecks(tr, res)...)
	return out, nil
}

// vmCount reads a run-level count the summary parser attaches (vms_failed /
// vms_total), returning 0 when absent.
func vmCount(res core.TestResult, name string) int {
	for _, m := range res.Metrics {
		if m.Name == name {
			return int(m.Value)
		}
	}
	return 0
}

func validateVMRange(tr core.TestRequirement, start, end int) (int, int, error) {
	if start < 1 || end < start {
		return 0, 0, fmt.Errorf("%s: invalid VM namespace range %d..%d", tr.ID, start, end)
	}
	return start, end, nil
}

// vmTemplateConfig describes the template owned by a workload and its custom override.
type vmTemplateConfig struct {
	Param    string
	Embedded string
	Upstream string
}

func scenarioFor(tr core.TestRequirement) (Scenario, bool) {
	for _, sc := range scenarios {
		if sc.ProvidesTR == tr.ID {
			return sc, true
		}
	}
	return Scenario{}, false
}

func cloneVMRange(tr core.TestRequirement) (int, int, error) {
	return countVMRange(tr, "num_vms", intParam(tr, "iteration_clones", 100))
}

func diskOpsVMRange(tr core.TestRequirement) (int, int, error) {
	return countVMRange(tr, "count", 100)
}

func cloneAtScaleRange(tr core.TestRequirement) (int, int, error) {
	return countVMRange(tr, "iteration_clones", 100)
}

func drainVMRange(tr core.TestRequirement) (int, int, error) {
	return countVMRange(tr, "num_vms", drainDefaultCount)
}

func recoveryVMRange(tr core.TestRequirement) (int, int, error) {
	return validateVMRange(tr, 1, intParam(tr, "vm_count", 3))
}

func singleNodeVMRange(tr core.TestRequirement) (int, int, error) {
	return countVMRange(tr, "attempt_vms", singleNodeDefaultCount)
}

// Count params describe a population, and legacy range aliases must agree.
func countVMRange(tr core.TestRequirement, key string, fallback int) (int, int, error) {
	start := intParam(tr, "start", 1)
	n := intParam(tr, key, fallback)
	_, hasPopulation := tr.Params[key]
	if end, present := tr.Params["end"]; present {
		v, ok := core.AsInt(end)
		if !ok || start < 1 || v < start || (hasPopulation && v-start+1 != n) {
			return 0, 0, fmt.Errorf("%s: end must agree with %s", tr.ID, key)
		}
		n = v - start + 1
		hasPopulation = true
	}
	if count, present := tr.Params["count"]; present {
		v, ok := core.AsInt(count)
		if !ok || (hasPopulation && v != n) {
			return 0, 0, fmt.Errorf("%s: count must agree with the configured VM range", tr.ID)
		}
		if !hasPopulation {
			n = v
		}
	}
	for _, key := range []string{key, "start", "end", "count"} {
		if value, present := tr.Params[key]; present {
			numeric, ok := core.AsInt(value)
			if !ok || fmt.Sprint(numeric) != fmt.Sprint(value) {
				return 0, 0, fmt.Errorf("%s: %s must be an integer", tr.ID, key)
			}
		}
	}
	if n <= 0 || start < 1 || n > int(^uint(0)>>1)-start+1 {
		return 0, 0, fmt.Errorf("%s: invalid %s population", tr.ID, key)
	}
	return validateVMRange(tr, start, start+n-1)
}

func scenarioEvidence(tr core.TestRequirement, res core.TestResult) (map[string]any, error) {
	observed := maps.Clone(res.ObservedParams)
	if observed == nil {
		observed = map[string]any{}
	}
	sc, ok := scenarioFor(tr)
	if !ok || sc.VMRange == nil || sc.ScaleParam == "" {
		return nil, fmt.Errorf("%s: missing workload population contract", tr.ID)
	}
	key := sc.ScaleParam
	start, end, err := sc.VMRange(tr)
	if err != nil {
		return nil, err
	}
	count := metricValue(res.Metrics, "vms_total")
	if count == 0 {
		if n, ok := core.AsInt(observed[key]); ok {
			count = float64(n)
		}
	}
	if count <= 0 || count != float64(int(count)) {
		return nil, fmt.Errorf("%s: missing or invalid observed VM population", tr.ID)
	}
	observed[key] = count
	expected := map[string]any{key: end - start + 1}
	if configured, present := tr.Params[key]; present {
		expected[key] = configured
	}
	if err := grader.VerifyParams(expected, observed); err != nil {
		return nil, fmt.Errorf("%s: workload population mismatch: %w", tr.ID, err)
	}
	if tr.AutomationTool == "virtbench fio" {
		// The operator declares the external load profile.
		profile, err := fioProfile(tr)
		if err != nil {
			return nil, err
		}
		observed["profile"] = profile
	}
	return observed, nil
}
