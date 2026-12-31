package kubeburnerocp

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/logging"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/stages"
)

// kboRun records one workload execution (one TR) so Collect/Parse can handle a
// job that bundles several kube-burner TRs.
type kboRun struct {
	Iterations int // resolved plan count, checked against the PVC-density job summary
	TRID       string
	Variant    string
	Workload   string
	Subdir     string
	RunErr     string
	Skipped    string
}

func (r kboRun) logger(log logging.Logger, includeExecution bool) logging.Logger {
	log = log.WithValues("workload", r.Workload)
	if includeExecution {
		log = log.WithValues("tr", r.TRID)
		if r.Variant != "" {
			log = log.WithValues("variant", r.Variant)
		}
	}
	return log
}

type runner struct{}

func (runner) Run(ctx context.Context, rc *core.RunCtx, bag *core.Bag, trs []core.TestRequirement) (stages.RunHandle, error) {
	if len(trs) == 0 {
		return stages.RunHandle{}, fmt.Errorf("kube-burner-ocp: no TRs to run")
	}

	resultsDir, _ := core.GetAs[string](bag, "results_dir")
	if resultsDir == "" {
		return stages.RunHandle{}, fmt.Errorf("kube-burner-ocp: results_dir missing (provision first)")
	}
	sc := ""
	if rc.Backend != nil {
		sc = rc.Backend.StorageClass
	}

	// Per-TR errors are isolated (recorded, not fatal); a repeated workload is skipped (shared namespace).
	runs := make([]kboRun, len(trs))
	commands := make([]struct {
		cmd *exec.Cmd
		log logging.Logger
	}, len(trs))
	log := logging.FromContext(ctx)
	seen := map[string]bool{}
	for i, tr := range trs {
		p := resolveParams([]core.TestRequirement{tr})
		runs[i] = kboRun{TRID: tr.ID, Variant: tr.Variant, Workload: p.Workload}
		runLog := runs[i].logger(log, len(trs) > 1).WithValues("operation", "run")
		if err := p.validate(); err != nil {
			runs[i].RunErr = err.Error()
			runLog.Error("invalid workload parameters", "err", err)
			continue
		}
		runs[i].Iterations, _ = asInt(p.Raw["iterations"])
		if seen[p.Workload] {
			runs[i].Skipped = "duplicate workload in job; only the first runs (shared namespace)"
			continue
		}
		seen[p.Workload] = true

		// Keep previous invocations for diagnostics, but never collect their
		// evidence for a retry, even if the new process writes no files.
		subdir, err := os.MkdirTemp(resultsDir, tr.ID+"-")
		if err != nil {
			runs[i].RunErr = err.Error()
			runLog.Error("could not create workload results directory", "err", err)
			continue
		}
		args, err := buildCLIArgs(p, sc)
		if err != nil {
			runs[i].RunErr = err.Error()
			runLog.Error("could not build workload arguments", "err", err)
			continue
		}
		runCtx := logging.NewContext(ctx, runLog)
		cmd, err := buildRunCmd(runCtx, args, resultsDir, filepath.Base(subdir))
		if err != nil {
			runs[i].RunErr = err.Error()
			runLog.Error("could not build tool command", "err", err)
			continue
		}
		commands[i].cmd = cmd
		commands[i].log = runLog
		runs[i].Subdir = subdir
	}

	var wg sync.WaitGroup
	for i, command := range commands {
		if command.cmd == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			stdout := command.log.Stream("stdout")
			stderr := command.log.Stream("stderr")
			command.cmd.Stdout, command.cmd.Stderr = stdout, stderr
			command.log.Debug("running tool command", "binary", command.cmd.Path, "dir", command.cmd.Dir)
			err := command.cmd.Run()
			stdout.Flush()
			stderr.Flush()
			if err != nil {
				runs[i].RunErr = err.Error()
				command.log.Warn("tool exited unsuccessfully", "action", "check available results", "err", err)
			}
		}()
	}
	wg.Wait()

	bag.Set("kbo_runs", runs)
	return stages.RunHandle{ID: "kube-burner-ocp"}, nil
}

// buildRunCmd runs kube-burner-ocp from the host PATH, writing into resultsDir/<subdir>.
func buildRunCmd(ctx context.Context, args []string, resultsDir, subdir string) (*exec.Cmd, error) {
	path, err := exec.LookPath("kube-burner-ocp")
	if err != nil {
		return nil, fmt.Errorf("kube-burner-ocp: kube-burner-ocp not on PATH: %w", err)
	}
	args = append(append([]string(nil), args...), "--log-level", logging.FromContext(ctx).LevelName())
	cmd := exec.CommandContext(ctx, path, args...) // #nosec G204 -- path comes from LookPath and args are harness-generated.
	cmd.WaitDelay = 5 * time.Second
	cmd.Dir = filepath.Join(resultsDir, subdir)
	return cmd, nil
}

type collector struct{}

func (collector) Collect(ctx context.Context, _ *core.RunCtx, bag *core.Bag, _ stages.RunHandle) (core.LogBundle, error) {
	log := logging.FromContext(ctx)
	runs, _ := core.GetAs[[]kboRun](bag, "kbo_runs")

	data := map[string][]byte{}
	var refs []string
	// This collector's job spans every kube-burner-ocp TR in the plan, so the
	// references have to stay attributed per TR.
	refsByTR := map[string][]string{}
	for _, r := range runs {
		if r.Skipped != "" {
			continue
		}
		runLog := r.logger(log, len(runs) > 1)
		if r.Subdir == "" && r.RunErr != "" {
			continue
		}
		m, files, err := findCollectedMetrics(r.Subdir)
		if err != nil {
			runLog.Error("result collection failed", "dir", r.Subdir, "err", err)
			continue // Parse emits a fail verdict for this TR
		}
		if !hasJobSummary(m) {
			runLog.Error("result summary missing", "dir", r.Subdir, "file", "jobSummary.json")
		} else {
			runLog.Debug("results collected", "files", len(files), "paths", files)
		}
		refs = append(refs, files...)
		refsByTR[r.TRID] = append(refsByTR[r.TRID], files...)
		for name, content := range m {
			data[r.TRID+"/"+name] = content
		}
	}
	return core.LogBundle{Refs: refs, RefsByTR: refsByTR, Data: data}, nil
}

// findCollectedMetrics returns the metric files under root keyed by relative path,
// alongside the path of each one read, so a report can cite the files a verdict
// came from rather than the directory that held them.
func findCollectedMetrics(root string) (map[string][]byte, []string, error) {
	data := make(map[string][]byte)
	var paths []string
	rootFS, err := os.OpenRoot(root)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rootFS.Close() }()
	err = fs.WalkDir(rootFS.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		name := entry.Name()
		if name == "jobSummary.json" || strings.Contains(name, "Quantiles") ||
			strings.HasPrefix(name, "vmiLatencyMeasurement-") || strings.HasPrefix(name, "vmimLatencyMeasurement-") {
			content, err := rootFS.ReadFile(path)
			if err != nil {
				return err
			}
			data[filepath.ToSlash(path)] = content
			paths = append(paths, filepath.Join(root, path))
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	if len(data) == 0 {
		return nil, nil, fmt.Errorf("kube-burner-ocp: no collected-metrics under %s", root)
	}
	sort.Strings(paths)
	return data, paths, nil
}

type parser struct{}

func (parser) Parse(_ context.Context, _ *core.RunCtx, bag *core.Bag, logs core.LogBundle) ([]core.TestResult, error) {
	runs, _ := core.GetAs[[]kboRun](bag, "kbo_runs")
	var out []core.TestResult
	for _, r := range runs {
		if r.Skipped != "" {
			raw, _ := json.Marshal(map[string]string{"skipped": r.Skipped})
			out = append(out, core.TestResult{TRID: r.TRID, Native: core.OutcomeSkip, Raw: raw})
			continue
		}
		sub := map[string][]byte{}
		prefix := r.TRID + "/"
		for k, v := range logs.Data {
			if strings.HasPrefix(k, prefix) {
				sub[strings.TrimPrefix(k, prefix)] = v
			}
		}

		if !hasJobSummary(sub) {
			reason := "kube-burner produced no jobSummary"
			if r.RunErr != "" {
				reason = r.RunErr
			}
			raw, _ := json.Marshal(map[string]string{"error": reason})
			out = append(out, core.TestResult{TRID: r.TRID, Native: core.OutcomeFail, Raw: raw})
			continue
		}

		res, err := ParseResults(r.Workload, r.TRID, sub)
		if err != nil {
			return nil, err
		}
		if r.Workload == WorkloadPVCDensity {
			matched := false
			for _, m := range res.Metrics {
				if m.Name == "pvc_requested_count" && r.Iterations > 0 && m.Value == float64(r.Iterations) {
					matched = true
				}
			}
			if !matched {
				res.Checks[pvcBoundCheck] = core.OutcomeError
				res.Native = core.OutcomeError
			}
		}
		if r.RunErr != "" {
			res.Native = core.OutcomeFail
			res.Checks["jobs_passed"] = core.OutcomeFail
			if r.Workload == WorkloadVirtParallel {
				res.Checks[virtParallelCheck] = core.OutcomeFail
				var raw map[string]json.RawMessage
				if json.Unmarshal(res.Raw, &raw) == nil {
					var ev virtParallelEvidence
					if json.Unmarshal(raw["lifecycle"], &ev) == nil {
						ev.Outcome = core.OutcomeFail
						ev.Reason = "kube-burner execution failed: " + r.RunErr
						raw["lifecycle"], _ = json.Marshal(ev)
						res.Raw, _ = json.Marshal(raw)
					}
				}
			}
		}
		out = append(out, res)
	}
	return out, nil
}

type teardown struct{}

// Teardown relies on each workload's native gc/cleanup.
func (teardown) Teardown(ctx context.Context, _ *core.RunCtx, _ *core.Bag) error {
	logging.FromContext(ctx).Debug("cleanup delegated to tool")
	return nil
}

func hasJobSummary(data map[string][]byte) bool {
	for name := range data {
		if filepath.Base(name) == "jobSummary.json" {
			return true
		}
	}
	return false
}
