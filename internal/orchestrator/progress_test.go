package orchestrator

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

func TestProgressKeepsCollidingLabelsSeparate(t *testing.T) {
	trs := []core.TestRequirement{{ID: "TR-A [small]"}, {ID: "TR-A", Variant: "small"}}
	p := newProgressTracker(nil, trs, progressLogFields(trs))
	p.complete(trs[0], core.OutcomePass)
	p.complete(trs[1], core.OutcomeFail)
	completed, total := p.counts()
	if completed != 2 || total != 2 || len(p.outcomes) != 2 {
		t.Fatalf("executions collided: completed=%d total=%d outcomes=%v", completed, total, p.outcomes)
	}
}

func TestProgressLogsQueuedAndFinalLists(t *testing.T) {
	var log bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	trs := []core.TestRequirement{
		{ID: "TR-1"},
		{ID: "TR-2", Variant: "small"},
		{ID: "TR-3"},
	}
	p := newProgressTracker(logger, trs, progressLogFields(trs))
	p.start(trs[0])
	p.complete(trs[0], core.OutcomePass)
	p.complete(trs[1], core.OutcomeFail)
	p.complete(trs[2], core.OutcomeError)

	out := log.String()
	for _, want := range []string{
		`status=started completed=0 total=3 remaining=3 queued="[TR-1 TR-2 [small] TR-3]"`,
		`status=completed test=TR-1 outcome=pass completed=1 total=3 remaining=2`,
		`status=complete completed=3 total=3 remaining=0`,
		`passed=[TR-1]`,
		`failed="[TR-2 [small]]"`,
		`errors=[TR-3]`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q:\n%s", want, out)
		}
	}
}

func TestProgressSummaryOutcome(t *testing.T) {
	tr := core.TestRequirement{ID: "TR-1", Variant: "v1"}
	verdicts := []core.Verdict{
		{TR: "TR-1", Variant: "v1", Outcome: core.OutcomePass},
		{TR: "TR-1", Variant: "v1", Outcome: core.OutcomeSkip},
	}
	if got := summarizeTR(verdicts, tr); got != core.OutcomePass {
		t.Fatalf("summarizeTR = %q, want pass", got)
	}
	verdicts[0].Outcome = core.OutcomeFail
	if got := summarizeTR(verdicts, tr); got != core.OutcomeFail {
		t.Fatalf("summarizeTR = %q, want fail", got)
	}
	verdicts[0].Outcome = core.OutcomeError
	if got := summarizeTR(verdicts, tr); got != core.OutcomeError {
		t.Fatalf("summarizeTR = %q, want error", got)
	}
	if got := summarizeTR(nil, tr); got != core.OutcomeError {
		t.Fatalf("summarizeTR with no verdicts = %q, want error", got)
	}
}

func TestProgressConcurrentExecutions(t *testing.T) {
	const n = 64
	trs := make([]core.TestRequirement, n)
	for i := range trs {
		trs[i].ID = fmt.Sprintf("TR-%d", i)
	}
	p := newProgressTracker(nil, trs, progressLogFields(trs))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, tr := range trs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			p.start(tr)
			p.complete(tr, core.OutcomePass)
		}()
	}
	close(start)
	wg.Wait()
	if completed, total := p.counts(); completed != n || total != n {
		t.Fatalf("completed=%d total=%d, want %d", completed, total, n)
	}
}
