package orchestrator

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	inventory "github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/registry"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/stages"
)

type attemptFactory struct {
	sessions []*attemptSession
}

func (f *attemptFactory) NewSession(_ context.Context, sink inventory.KubernetesEventSink, _ ...string) (inventory.KubernetesSession, error) {
	session := &attemptSession{sink: sink}
	f.sessions = append(f.sessions, session)
	return session, nil
}

type attemptSession struct {
	inventory.KubernetesSession
	sink   inventory.KubernetesEventSink
	closed bool
}

func (s *attemptSession) Start(_ []string, initial []inventory.TrackedLookup) error {
	for _, lookup := range initial {
		s.sink.LookupStatus(lookup, nil)
	}
	return nil
}

func (s *attemptSession) Close() { s.closed = true }

type emptyDiscovery struct{}

func (emptyDiscovery) Supports(core.Resource) bool { return true }

func (emptyDiscovery) FindRelated(context.Context, core.Resource, inventory.ResourceReader) (inventory.DiscoveryResult, error) {
	return inventory.DiscoveryResult{}, nil
}
func (emptyDiscovery) Close(context.Context) error { return nil }

type failingAttempt struct {
	events []string
}

func (f *failingAttempt) Run(_ context.Context, rc *core.RunCtx, _ *core.Bag, trs []core.TestRequirement) (stages.RunHandle, error) {
	// A stage notification alone must never trigger inventory capture.
	rc.SetStage("teardown", trs)
	f.events = append(f.events, "run failed")
	return stages.RunHandle{}, errors.New("tool failed")
}

func (f *failingAttempt) Teardown(context.Context, *core.RunCtx, *core.Bag) error {
	f.events = append(f.events, "tool teardown")
	return nil
}

func TestAttemptCapturesInventoryAtActualTeardownAfterFailure(t *testing.T) {
	probe := &failingAttempt{}
	name := "cleanup-attempt-" + uuid.NewString()
	registry.Register(stages.ToolIntegration{
		Name: name, Runner: probe, Teardown: probe,
		LiveCluster:        func(core.TestRequirement) (string, bool) { return "cluster", true },
		WorkloadNamespaces: func(core.TestRequirement, string) ([]string, error) { return []string{"work"}, nil },
	})
	plan := planCleanup{clusters: map[string]*cleanupCluster{"cluster": {tracker: &attemptFactory{}, discovery: emptyDiscovery{}}}}
	defer plan.close()
	var result core.CleanupResources
	plan.recordResources = func(r core.CleanupResources) { result = r }
	rc := &core.RunCtx{
		WorkDir:        t.TempDir(),
		SetStage:       func(string, []core.TestRequirement) {},
		RecordIncident: func(i core.Incident) { t.Errorf("unexpected incident: %v", i) },
		RecordArtifacts: func(_ []core.TestRequirement, paths []string) {
			probe.events = append(probe.events, paths...)
		},
	}
	tr := core.TestRequirement{ID: "test", Variant: "first", AutomationTool: name}
	j := job{tool: name, trs: []core.TestRequirement{tr}, cleanup: &plan}
	verdicts, _ := j.runAttempt(t.Context(), rc, nil, nil, time.Minute)
	if len(verdicts) != 1 || verdicts[0].Outcome != core.OutcomeError || !strings.Contains(verdicts[0].Reason, "tool failed") {
		t.Fatalf("lost tool error: %+v", verdicts)
	}
	if result.Status != core.CleanupStatusDeleted || result.ExecutionID == "" || result.Variant != tr.Variant {
		t.Fatalf("unexpected cleanup result: %+v", result)
	}
	if rc.ExecutionID != "" || rc.Resources != nil {
		t.Fatal("attempt state leaked into the plan context")
	}
	prefix := filepath.Join(rc.WorkDir, "inventory", result.ExecutionID)
	want := []string{"run failed", prefix + "-before-teardown.txt", "tool teardown", prefix + "-finish.txt"}
	if !slices.Equal(probe.events, want) {
		t.Fatalf("got events %v, want %v", probe.events, want)
	}
}

func TestLiveSetupRequiresDiscoveryProvider(t *testing.T) {
	setup := discoverySetup{cluster: &cleanupCluster{}}
	err := setup.Setup(t.Context(), nil, nil)
	if err == nil || err.Error() != "live runs require a discovery provider" {
		t.Fatalf("missing discovery provider: got %v", err)
	}
	if setup.cluster.tracker != nil || setup.cluster.discovery != nil {
		t.Fatal("started live tracking without a provider")
	}
}

func TestPlanIndexesIndependentAttemptsByExecutionID(t *testing.T) {
	tracker := &attemptFactory{}
	plan := planCleanup{clusters: map[string]*cleanupCluster{"cluster": {tracker: tracker, discovery: emptyDiscovery{}}}}
	t.Cleanup(func() {
		plan.close()
		for _, s := range tracker.sessions {
			if !s.closed {
				t.Error("plan left an execution session open")
			}
		}
	})
	begin := func(id string) (*inventory.ExecutionInventory, error) {
		return plan.begin(t.Context(), "cluster", id, []string{"work"}, "")
	}
	for _, id := range []string{"attempt-1", "attempt-2"} {
		execution, err := begin(id)
		if err != nil {
			t.Fatal(err)
		}
		if plan.executions[id] != execution {
			t.Fatalf("missing execution %s", id)
		}
	}
	if _, err := begin("attempt-1"); err == nil {
		t.Fatal("duplicate execution ID was accepted")
	}
	if len(tracker.sessions) != 2 || plan.executions["missing"] != nil {
		t.Fatal("expected exactly two sessions")
	}
	tracker.sessions[0].sink.LookupStatus(inventory.TrackedLookup{Name: "work"}, errors.New("lookup failed after second attempt began"))
	if got := plan.executions["attempt-1"].Inventory(); len(got.Gaps) != 1 {
		t.Fatalf("first attempt lost its gap: %+v", got)
	}
	if got := plan.executions["attempt-2"].Inventory(); len(got.Gaps) != 0 {
		t.Fatalf("second attempt inherited a gap: %+v", got)
	}
}
