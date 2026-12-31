package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/config"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/registry"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/stages"
)

// fakeExecution stands in for inventory.Execution; block, when set, makes
// WaitClean stall until its context dies to simulate a long cleanup wait.
type fakeExecution struct {
	result inventory.CleanupResult
	err    error
	block  chan struct{}
}

func (f *fakeExecution) TrackNamed(core.Resource) error      { return nil }
func (f *fakeExecution) WatchCollection(core.Resource) error { return nil }
func (f *fakeExecution) WaitClean(ctx context.Context) (inventory.CleanupResult, error) {
	if f.block != nil {
		select {
		case <-ctx.Done():
			return f.result, ctx.Err()
		case <-f.block:
		}
	}
	return f.result, f.err
}
func (f *fakeExecution) Close() {}

type fakeCluster struct {
	execution inventory.Execution
	err       error
}

func (f fakeCluster) BeginExecution(context.Context, string, []string, string) (inventory.Execution, error) {
	return f.execution, f.err
}

func (fakeCluster) Close() {}

func runCtx(recorder func(core.Incident)) *core.RunCtx {
	return &core.RunCtx{
		RunID: "cleanup-plan-test", ExecutionID: "exec-1",
		SetStage:       func(string, []core.TestRequirement) {},
		RecordIncident: recorder,
	}
}

func TestCleanupFinishStatusPrecedence(t *testing.T) {
	tr := core.TestRequirement{ID: "EX-001", AutomationTool: "example"}
	cases := []struct {
		name   string
		result inventory.CleanupResult
		err    error
		cancel bool
		want   core.CleanupStatus
	}{
		{"clean", inventory.CleanupResult{}, nil, false, core.CleanupStatusDeleted},
		{"gaps mark unverified", inventory.CleanupResult{Gaps: []string{"gap"}}, nil, false, core.CleanupStatusUnverified},
		{"wait deadline marks timeout", inventory.CleanupResult{NotDeleted: []core.Resource{{UID: "u"}}}, context.DeadlineExceeded, false, core.CleanupStatusTimeout},
		{"outer cancellation wins over both", inventory.CleanupResult{Gaps: []string{"gap"}}, context.DeadlineExceeded, true, core.CleanupStatusCancelled},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			if test.cancel {
				cancel()
			} else {
				defer cancel()
			}
			attempt := &cleanupAttempt{
				rc: runCtx(nil), tr: tr,
				execution: &fakeExecution{result: test.result, err: test.err},
				timeout:   50 * time.Millisecond,
			}
			result := attempt.finish(ctx)
			if result.Status != test.want {
				t.Fatalf("status = %s, want %s", result.Status, test.want)
			}
			if test.cancel && !strings.Contains(strings.Join(result.Unknown, ";"), "Cleanup observation stopped") {
				t.Fatalf("cancelled result missing observation-stopped note: %+v", result.Unknown)
			}
		})
	}
}

func TestCleanupCancelledDuringWaitClean(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	execution := &fakeExecution{block: make(chan struct{})}
	attempt := &cleanupAttempt{rc: runCtx(nil), tr: core.TestRequirement{ID: "EX-001"}, execution: execution, timeout: time.Minute}
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	result := attempt.finish(ctx)
	if result.Status != core.CleanupStatusCancelled {
		t.Fatalf("status = %s, want cancelled", result.Status)
	}
	if !strings.Contains(strings.Join(result.Unknown, ";"), "Cleanup observation stopped") {
		t.Fatalf("missing observation-stopped note: %+v", result.Unknown)
	}
}

func TestCleanupHandleResultIncidents(t *testing.T) {
	tr := core.TestRequirement{ID: "EX-001", AutomationTool: "example"}
	newAttempt := func(recorder func(core.Incident)) *cleanupAttempt {
		return &cleanupAttempt{rc: runCtx(recorder), tr: tr, execution: &fakeExecution{}, timeout: time.Minute}
	}

	t.Run("timeout stops on policy", func(t *testing.T) {
		var incidents []core.Incident
		p := &planCleanup{policy: config.Cleanup{OnTimeout: config.CleanupStop}}
		p.handleResult(newAttempt(func(i core.Incident) { incidents = append(incidents, i) }),
			core.CleanupResources{Status: core.CleanupStatusTimeout, NotDeleted: []core.Resource{{UID: "u"}}})
		if len(incidents) != 1 || !incidents[0].BlocksCertification {
			t.Fatalf("expected one blocking incident: %+v", incidents)
		}
		if p.stopReason() == "" {
			t.Fatal("expected the plan to stop")
		}
	})

	t.Run("timeout continues on policy", func(t *testing.T) {
		var incidents []core.Incident
		p := &planCleanup{policy: config.Cleanup{OnTimeout: config.CleanupContinue}}
		p.handleResult(newAttempt(func(i core.Incident) { incidents = append(incidents, i) }),
			core.CleanupResources{Status: core.CleanupStatusTimeout})
		if len(incidents) != 1 || incidents[0].BlocksCertification {
			t.Fatalf("expected one non-blocking incident: %+v", incidents)
		}
		if p.stopReason() != "" {
			t.Fatal("expected no stop")
		}
	})

	t.Run("unverified records the gaps", func(t *testing.T) {
		var incidents []core.Incident
		p := &planCleanup{policy: config.Cleanup{OnTimeout: config.CleanupStop}}
		p.handleResult(newAttempt(func(i core.Incident) { incidents = append(incidents, i) }),
			core.CleanupResources{Status: core.CleanupStatusUnverified, Unknown: []string{"gap-a"}})
		if len(incidents) != 1 || !strings.Contains(incidents[0].Message, "gap-a") {
			t.Fatalf("expected the gap in the incident: %+v", incidents)
		}
		if p.stopReason() != "" {
			t.Fatal("unverified must not stop the plan")
		}
	})

	t.Run("deleted records nothing", func(t *testing.T) {
		var incidents []core.Incident
		p := &planCleanup{policy: config.Cleanup{OnTimeout: config.CleanupStop}}
		p.handleResult(newAttempt(func(i core.Incident) { incidents = append(incidents, i) }),
			core.CleanupResources{Status: core.CleanupStatusDeleted})
		if len(incidents) != 0 || p.stopReason() != "" {
			t.Fatalf("clean result must be silent: %+v, stopped=%q", incidents, p.stopReason())
		}
	})

	t.Run("first stop wins", func(t *testing.T) {
		var incidents []core.Incident
		p := &planCleanup{policy: config.Cleanup{OnTimeout: config.CleanupStop}}
		p.handleResult(newAttempt(func(i core.Incident) { incidents = append(incidents, i) }),
			core.CleanupResources{Status: core.CleanupStatusTimeout, TR: "EX-001", ExecutionID: "exec-1"})
		second := &cleanupAttempt{rc: runCtx(func(core.Incident) {}), tr: core.TestRequirement{ID: "EX-002"}, execution: &fakeExecution{}, timeout: time.Minute}
		p.handleResult(second, core.CleanupResources{Status: core.CleanupStatusTimeout, TR: "EX-002", ExecutionID: "exec-2"})
		if !strings.Contains(p.stopReason(), "EX-001") {
			t.Fatalf("first stop must win: %q", p.stopReason())
		}
	})
}

func TestPrepareAttemptIncidentPaths(t *testing.T) {
	const name = "cleanup-plan-fixture"
	registry.Register(stages.ToolIntegration{
		Name:               name,
		LiveCluster:        func(core.TestRequirement) (string, bool) { return "kubeconfig-a", true },
		WorkloadNamespaces: func(core.TestRequirement, string) ([]string, error) { return []string{"ns-a"}, nil },
	})
	registry.Register(stages.ToolIntegration{
		Name:        name + "-noresolver",
		LiveCluster: func(core.TestRequirement) (string, bool) { return "kubeconfig-a", true },
	})
	tr := core.TestRequirement{ID: "EX-009", AutomationTool: name}
	newCleanup := func(clusters map[string]inventory.Cluster, recorder func(core.Incident)) *planCleanup {
		return &planCleanup{policy: config.Cleanup{Timeout: time.Minute}, clusters: clusters}
	}

	t.Run("missing cluster records a blocking incident", func(t *testing.T) {
		var incidents []core.Incident
		rc := runCtx(func(i core.Incident) { incidents = append(incidents, i) })
		j := job{cleanup: newCleanup(map[string]inventory.Cluster{}, nil), trs: []core.TestRequirement{tr}}
		if _, err := j.prepareAttempt(t.Context(), rc); err == nil {
			t.Fatal("expected an error")
		} else if len(incidents) != 1 || !incidents[0].BlocksCertification {
			t.Fatalf("expected one blocking incident: %+v", incidents)
		}
	})

	t.Run("failing BeginExecution surfaces the error", func(t *testing.T) {
		var incidents []core.Incident
		rc := runCtx(func(i core.Incident) { incidents = append(incidents, i) })
		clusters := map[string]inventory.Cluster{"kubeconfig-a": fakeCluster{err: errors.New("boom")}}
		j := job{cleanup: newCleanup(clusters, nil), trs: []core.TestRequirement{tr}}
		if _, err := j.prepareAttempt(t.Context(), rc); err == nil || !strings.Contains(err.Error(), "boom") {
			t.Fatalf("expected the begin error to surface: %v", err)
		}
	})

	t.Run("success wires the registrar", func(t *testing.T) {
		execution := &fakeExecution{}
		clusters := map[string]inventory.Cluster{"kubeconfig-a": fakeCluster{execution: execution}}
		j := job{cleanup: newCleanup(clusters, nil), trs: []core.TestRequirement{tr}}
		attempt, err := j.prepareAttempt(t.Context(), runCtx(nil))
		if err != nil {
			t.Fatal(err)
		}
		defer attempt.release()
		defer attempt.execution.Close()
		if attempt.rc.Resources == nil {
			t.Fatal("expected the registrar wired into the run context")
		}
		if err := attempt.rc.Resources.TrackNamed(core.Resource{Source: "kubernetes", Name: "x"}); err != nil {
			t.Fatal(err)
		}
		if attempt.rc.ExecutionID == "" || attempt.rc.ExecutionID == "exec-1" {
			t.Fatalf("expected a fresh execution id, got %q", attempt.rc.ExecutionID)
		}
	})

	t.Run("missing namespace resolver fails", func(t *testing.T) {
		rc := runCtx(nil)
		j := job{cleanup: newCleanup(map[string]inventory.Cluster{"kubeconfig-a": fakeCluster{execution: &fakeExecution{}}}, nil),
			trs: []core.TestRequirement{{ID: "EX-010", AutomationTool: name + "-noresolver"}}}
		if _, err := j.prepareAttempt(t.Context(), rc); err == nil || !strings.Contains(err.Error(), "namespace resolver") {
			t.Fatalf("expected the resolver error: %v", err)
		}
	})
}

func TestNamespaceReservationWaitsForCleanupPolicy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	p := &planCleanup{policy: config.Cleanup{OnTimeout: config.CleanupStop}}
	first, err := p.reserve(ctx, "cluster", []string{"one", "two"})
	if err != nil {
		t.Fatal(err)
	}
	disjoint, err := p.reserve(ctx, "cluster", []string{"three"})
	if err != nil {
		t.Fatal("disjoint namespace blocked", err)
	}
	disjoint()
	other, err := p.reserve(ctx, "other-cluster", []string{"two"})
	if err != nil {
		t.Fatal("another cluster blocked", err)
	}
	other()

	finished := make(chan error, 1)
	go func() {
		release, err := p.reserve(ctx, "cluster", []string{"two", "three"})
		if release != nil {
			release()
		}
		finished <- err
	}()
	for {
		p.stopMu.Lock()
		waiting := p.released != nil
		p.stopMu.Unlock()
		if waiting {
			break
		}
		select {
		case err := <-finished:
			t.Fatalf("overlapping reservation returned before cleanup: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	third, err := p.reserve(ctx, "cluster", []string{"three"})
	if err != nil {
		t.Fatal("waiting attempt held a partial reservation", err)
	}
	third()
	p.handleResult(&cleanupAttempt{rc: runCtx(func(core.Incident) {}), tr: core.TestRequirement{ID: "EX-001"}},
		core.CleanupResources{Status: core.CleanupStatusTimeout})
	first()
	if err := <-finished; !errors.Is(err, errCleanupStopped) {
		t.Fatalf("waiting attempt missed stop policy: %v", err)
	}
}
