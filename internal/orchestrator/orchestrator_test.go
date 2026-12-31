package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/config"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/logging"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/registry"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/stages"
)

// --- fakes for the scoped-setup test -----------------------------------------

type recorder struct {
	mu     sync.Mutex
	events []string
}

func (r *recorder) add(e string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *recorder) index(substr string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, e := range r.events {
		if strings.Contains(e, substr) {
			return i
		}
	}
	return -1
}

func (r *recorder) count(substr string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, e := range r.events {
		if strings.Contains(e, substr) {
			n++
		}
	}
	return n
}

type recRunner struct {
	name string
	rec  *recorder
}

func (r recRunner) Run(_ context.Context, _ *core.RunCtx, _ *core.Bag, _ []core.TestRequirement) (stages.RunHandle, error) {
	r.rec.add("job:" + r.name)
	return stages.RunHandle{ID: r.name}, nil
}

type recSetup struct {
	scope stages.SetupScope
	key   string
	rec   *recorder
	fail  bool
}

func (s recSetup) SetupInfo() stages.SetupInfo { return stages.SetupInfo{Scope: s.scope, Key: s.key} }

func (s recSetup) Setup(_ context.Context, _ *core.RunCtx, trs []core.TestRequirement) error {
	var ids []string
	for _, tr := range trs {
		ids = append(ids, tr.ID)
	}
	slices.Sort(ids)
	s.rec.add(fmt.Sprintf("setup:%s/%s(%s)", s.scope, s.key, strings.Join(ids, ",")))
	if s.fail {
		return fmt.Errorf("boom")
	}
	return nil
}

func (s recSetup) Teardown(_ context.Context, _ *core.RunCtx, _ []core.TestRequirement) error {
	s.rec.add(fmt.Sprintf("teardown:%s/%s", s.scope, s.key))
	return nil
}

// TestScopedSetupOrderingAndFailure exercises run/group setup: each runs once,
// ordered run→group→jobs→group-teardown→run-teardown; a group whose setup fails
// errors its TRs and skips their jobs without tearing that group down.
func TestScopedSetupOrderingAndFailure(t *testing.T) {
	rec := &recorder{}
	// Two tools share group gA (setup succeeds); tool t3 is in group gB (fails).
	registry.Register(stages.ToolIntegration{Name: "t1", Provides: []string{"a"}, Runner: recRunner{"t1", rec}, SetupGroups: []string{"gA"}})
	registry.Register(stages.ToolIntegration{Name: "t2", Provides: []string{"b"}, Runner: recRunner{"t2", rec}, SetupGroups: []string{"gA"}})
	registry.Register(stages.ToolIntegration{Name: "t3", Provides: []string{"c"}, Runner: recRunner{"t3", rec}, SetupGroups: []string{"gB"}})
	registry.RegisterSetup(recSetup{scope: stages.ScopeRun, key: "r", rec: rec})
	registry.RegisterSetup(recSetup{scope: stages.ScopeGroup, key: "gA", rec: rec})
	registry.RegisterSetup(recSetup{scope: stages.ScopeGroup, key: "gB", rec: rec, fail: true})

	trs := []core.TestRequirement{
		{ID: "a", AutomationTool: "t1"},
		{ID: "b", AutomationTool: "t2"},
		{ID: "c", AutomationTool: "t3"},
	}
	rc := &core.RunCtx{}
	report, err := Run(context.Background(), config.Config{}, trs, core.Provenance{}, "2.0", rc)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Each setup/teardown fired exactly once (setup once per run, not per job).
	for _, want := range []string{"setup:run/r", "setup:group/gA", "setup:group/gB", "teardown:group/gA", "teardown:run/r"} {
		if n := rec.count(want); n != 1 {
			t.Errorf("%q fired %d times, want 1", want, n)
		}
	}
	// gB setup failed → its group must not be torn down and t3's job must not run.
	if rec.count("teardown:group/gB") != 0 {
		t.Error("failed group gB should not be torn down")
	}
	if rec.count("job:t3") != 0 {
		t.Error("t3 job must be skipped after its group setup failed")
	}
	// gA group setup saw both its tools' TRs.
	if rec.index("setup:group/gA(a,b)") < 0 {
		t.Errorf("gA setup should receive TRs a,b; events=%v", rec.events)
	}
	// Ordering: run setup first; group setup before both jobs; teardown after both
	// jobs; group teardown before run teardown.
	runSetup := rec.index("setup:run/r")
	gaSetup := rec.index("setup:group/gA")
	j1, j2 := rec.index("job:t1"), rec.index("job:t2")
	gaDown := rec.index("teardown:group/gA")
	runDown := rec.index("teardown:run/r")
	if runSetup >= gaSetup || gaSetup >= j1 || gaSetup >= j2 {
		t.Errorf("setup must precede jobs: run=%d gA=%d j1=%d j2=%d", runSetup, gaSetup, j1, j2)
	}
	if gaDown <= j1 || gaDown <= j2 || gaDown >= runDown {
		t.Errorf("teardown must follow jobs and reverse order: gAdown=%d j1=%d j2=%d runDown=%d", gaDown, j1, j2, runDown)
	}
	// t3 (group gB failed) is reported as error, not silently dropped.
	var cOutcome core.Outcome
	for _, v := range report.Verdicts {
		if v.TR == "c" {
			cOutcome = v.Outcome
		}
	}
	if cOutcome != core.OutcomeError {
		t.Errorf("TR c should be error after group setup failure, got %q", cOutcome)
	}
}

func TestSelectByPartnerLevel(t *testing.T) {
	all := []core.TestRequirement{
		{ID: "a", PartnerLevel: 3, AutomationTool: "fio"},
		{ID: "b", PartnerLevel: 2, AutomationTool: "fio"},
		{ID: "c", PartnerLevel: 3, AutomationTool: "vdbench"},
	}
	got := SelectTRs(all, config.Filter{PartnerLevels: []int{3}})
	if len(got) != 2 || got[0].ID != "a" || got[1].ID != "c" {
		t.Fatalf("partner-level filter = %+v, want [a c]", got)
	}
	got = SelectTRs(all, config.Filter{PartnerLevels: []int{3}, Tools: []string{"fio"}})
	if len(got) != 1 || got[0].ID != "a" {
		t.Fatalf("partner-level+tool filter = %+v, want [a]", got)
	}
	got = SelectTRs(all, config.Filter{IDs: []string{"b"}})
	if len(got) != 1 || got[0].ID != "b" {
		t.Fatalf("id filter = %+v, want [b]", got)
	}
}

func TestApplyOverridesDoesNotMutateCatalog(t *testing.T) {
	orig := map[string]any{"iodepth": 1, "runtime": 120}
	trs := []core.TestRequirement{{ID: "TR-1", Params: orig}}
	out := applyOverrides(trs, map[string]map[string]any{
		"TR-1": {"iodepth": 32, "runtime": 120},
	})
	if out[0].Params["iodepth"] != 32 || out[0].Params["runtime"] != 120 {
		t.Fatalf("override not applied: %+v", out[0].Params)
	}
	if out[0].UserParams["iodepth"] != 32 || out[0].UserParams["runtime"] != 120 {
		t.Fatalf("user-supplied values not retained: %+v", out[0].UserParams)
	}
	if orig["iodepth"] != 1 || orig["runtime"] != 120 || len(orig) != 2 {
		t.Fatalf("shared catalog params were mutated: %+v", orig)
	}
}

type storageFindingProbe struct{ level core.FindingLevel }

func (p storageFindingProbe) Check(context.Context, *core.RunCtx, *core.Bag, []core.TestRequirement) ([]core.Finding, error) {
	return []core.Finding{{Check: core.FindingCheckStorageClass, Level: p.level, Message: "source and target StorageClasses differ"}}, nil
}

type failedProvisioner struct{}

func (failedProvisioner) Provision(context.Context, *core.RunCtx, *core.Bag, []core.TestRequirement) error {
	return os.ErrPermission
}

func TestProvisioningFailureKeepsStageFieldsAtError(t *testing.T) {
	const tool = "log-provision-probe"
	registry.Register(stages.ToolIntegration{Name: tool, Provisioner: failedProvisioner{}})
	var output strings.Builder
	handler := slog.NewTextHandler(&output, &slog.HandlerOptions{Level: slog.LevelError})
	ctx := logging.NewContext(t.Context(), logging.New(slog.New(handler)))
	tr := core.TestRequirement{ID: "TR-PROVISION", AutomationTool: tool, Variant: "small"}
	rc := &core.RunCtx{RunID: "run-1", WorkDir: t.TempDir()}
	if _, err := RunResolved(ctx, config.Config{}, []core.TestRequirement{tr}, core.Provenance{}, "2.0", rc); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{
		`level=ERROR msg="provisioning failed"`, "logger=harness.run." + tool + ".provision",
		"run_id=run-1", "tr=TR-PROVISION", "variant=small", "stage=provision", `err="permission denied"`,
	} {
		if !strings.Contains(output.String(), field) {
			t.Errorf("log is missing %q: %s", field, output.String())
		}
	}
}

func TestRunResolvedScopesStageAndProgressLogs(t *testing.T) {
	const tool = "log-scope-probe"
	registry.Register(stages.ToolIntegration{Name: tool, Preflight: storageFindingProbe{level: core.FindingLevelError}})
	var output strings.Builder
	log := logging.New(slog.New(slog.NewTextHandler(&output, nil))).WithName("caller").WithValues("request", "probe")
	ctx := logging.NewContext(t.Context(), log)
	tr := core.TestRequirement{ID: "TR-LOG", AutomationTool: tool, Variant: "small"}
	rc := &core.RunCtx{RunID: "run-1", WorkDir: t.TempDir()}
	if _, err := RunResolved(ctx, config.Config{}, []core.TestRequirement{tr}, core.Provenance{}, "2.0", rc); err != nil {
		t.Fatal(err)
	}

	stage, progress := false, false
	for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
		if !strings.Contains(line, " logger=harness.run") || !strings.Contains(line, " request=probe") ||
			strings.Count(line, " logger=") != 1 || strings.Count(line, " run_id=run-1") != 1 {
			t.Fatalf("invalid run scope in %s", line)
		}
		if !strings.Contains(line, " tr=TR-LOG") {
			continue
		}
		if !strings.Contains(line, " variant=small") || !strings.Contains(line, " tool="+tool) {
			t.Fatalf("execution fields missing from %s", line)
		}
		stage = stage || strings.Contains(line, "logger=harness.run."+tool+".preflight")
		progress = progress || (strings.Contains(line, `msg="test progress"`) && strings.Contains(line, "status=completed"))
	}
	if !stage || !progress {
		t.Fatalf("missing stage or progress logs: %s", output.String())
	}
}

func TestPreflightStorageFindingsAreLogged(t *testing.T) {
	for _, level := range []core.FindingLevel{core.FindingLevelWarn, core.FindingLevelError} {
		t.Run(string(level), func(t *testing.T) {
			name := "storage-finding-" + string(level)
			rec := &recorder{}
			registry.Register(stages.ToolIntegration{Name: name, Preflight: storageFindingProbe{level: level}, Runner: recRunner{name: name, rec: rec}})
			var output strings.Builder
			ctx := logging.NewContext(t.Context(), logging.New(slog.New(slog.NewTextHandler(&output, nil))))
			rc := &core.RunCtx{SetStage: func(string, []core.TestRequirement) {}}
			tr := core.TestRequirement{ID: "storage-test", AutomationTool: name}
			runJob(ctx, job{tool: name, trs: []core.TestRequirement{tr}}, rc, nil)
			if !strings.Contains(output.String(), "level="+strings.ToUpper(string(level))) ||
				!strings.Contains(output.String(), "source and target StorageClasses differ") ||
				!strings.Contains(output.String(), "check=storage_class") {
				t.Fatalf("missing finding: %s", output.String())
			}
			wantRuns := 1
			if level == core.FindingLevelError {
				wantRuns = 0
			}
			if rec.count("job:"+name) != wantRuns {
				t.Fatalf("runner count=%d; want %d", rec.count("job:"+name), wantRuns)
			}
		})
	}
}

type timeoutProbe struct {
	cleaned int
	runs    []string
}

func (p *timeoutProbe) Run(ctx context.Context, _ *core.RunCtx, _ *core.Bag, trs []core.TestRequirement) (stages.RunHandle, error) {
	p.runs = append(p.runs, trs[0].ID)
	if trs[0].ID == "b" {
		return stages.RunHandle{}, fmt.Errorf("second test ran")
	}
	<-ctx.Done()
	return stages.RunHandle{}, fmt.Errorf("workload interrupted while draining node: %w", ctx.Err())
}

func (p *timeoutProbe) Teardown(ctx context.Context, _ *core.RunCtx, _ *core.Bag) error {
	if ctx.Err() == nil {
		p.cleaned++
	}
	return nil
}

func TestTimeoutFailsTestAndAllowsNextJob(t *testing.T) {
	const name = "test-timeout-per-tr"
	probe := &timeoutProbe{}
	registry.Register(stages.ToolIntegration{Name: name, Runner: probe, Teardown: probe})
	trs := []core.TestRequirement{{ID: "a", AutomationTool: name}, {ID: "b", AutomationTool: name}}
	jobs := groupByTool(trs, nil)
	if len(jobs) != 1 || len(jobs[0].trs) != 2 {
		t.Fatalf("expected tests to share a scheduling lock, got %+v", jobs)
	}
	rc := &core.RunCtx{SetStage: func(string, []core.TestRequirement) {}}
	var output strings.Builder
	log := logging.New(slog.New(slog.NewTextHandler(&output, nil)))
	ctx := logging.NewContext(t.Context(), log)
	verdicts, _ := runToolExecutionsWithTimeout(ctx, jobs[0], rc, nil, nil, 20*time.Millisecond)
	if len(verdicts) != 2 || verdicts[0].Outcome != core.OutcomeError || !strings.Contains(verdicts[0].Reason, "limit") || !strings.Contains(verdicts[1].Reason, "second test ran") {
		t.Fatalf("got verdicts %+v", verdicts)
	}
	if len(probe.runs) != 2 || probe.runs[1] != "b" || probe.cleaned != 2 {
		t.Fatalf("runs=%v cleanups=%d", probe.runs, probe.cleaned)
	}
	if strings.Count(output.String(), `msg="test timed out"`) != 1 || !strings.Contains(output.String(), "stage=run timeout=20ms") {
		t.Fatalf("expected one scoped timeout: %s", output.String())
	}
	if !strings.Contains(output.String(), "workload interrupted while draining node") {
		t.Fatalf("missing underlying stage failure: %s", output.String())
	}
	if strings.Count(output.String(), `msg="test workload failed to execute"`) != 2 {
		t.Fatalf("expected both workload failures: %s", output.String())
	}
}

type cancelingRunner struct{ cancel context.CancelFunc }

func (r cancelingRunner) Run(ctx context.Context, _ *core.RunCtx, _ *core.Bag, _ []core.TestRequirement) (stages.RunHandle, error) {
	r.cancel()
	return stages.RunHandle{}, ctx.Err()
}

func TestInterruptedRunLogsAbortedProgress(t *testing.T) {
	const tool = "log-cancel-probe"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	registry.Register(stages.ToolIntegration{Name: tool, Runner: cancelingRunner{cancel: cancel}})
	var output strings.Builder
	ctx = logging.NewContext(ctx, logging.New(slog.New(slog.NewTextHandler(&output, nil))))
	rc := &core.RunCtx{RunID: "interrupted", WorkDir: t.TempDir()}
	trs := []core.TestRequirement{{ID: "a", AutomationTool: tool}, {ID: "b", AutomationTool: tool}}
	rep, err := RunResolved(ctx, config.Config{}, trs, core.Provenance{}, "2.0", rc)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Status != core.RunStatusPartial || len(rep.Executions) != 2 ||
		rep.Executions[0].State != core.ExecutionAborted || rep.Executions[1].State != core.ExecutionQueued {
		t.Fatalf("unexpected interrupted run state: %s, %+v", rep.Status, rep.Executions)
	}
	if !strings.Contains(output.String(), `msg="test progress"`) || !strings.Contains(output.String(), "status=aborted") || !strings.Contains(output.String(), "remaining=2") {
		t.Fatalf("missing aborted progress: %s", output.String())
	}
}
