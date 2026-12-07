package orchestrator

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/config"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/grader"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/safefs"
)

type planCleanup struct {
	policy      config.Cleanup
	trackers    map[string]*inventory.Tracker
	executions  []*inventory.ExecutionInventory
	lateReports []func()
	stopped     string
}

func (p *planCleanup) close() {
	for _, execution := range p.executions {
		execution.Close()
	}
}

func liveCluster(tr core.TestRequirement) (string, bool) {
	tool, ok := resolveTool(tr)
	if !ok || tool.LiveCluster == nil {
		return "", false
	}
	return tool.LiveCluster(tr)
}

func (p *planCleanup) begin(ctx context.Context, kubeconfig, id string, names []string, executionLabel string) (*inventory.ExecutionInventory, error) {
	t := p.trackers[kubeconfig]
	if t == nil {
		var err error
		t, err = inventory.NewTracker(kubeconfig)
		if err != nil {
			return nil, err
		}
		p.trackers[kubeconfig] = t
	}
	execution, err := t.Begin(ctx, id, names, executionLabel)
	if err != nil {
		return nil, err
	}
	p.executions = append(p.executions, execution)
	return execution, nil
}

func (j job) runAttempt(ctx context.Context, rc *core.RunCtx, g *grader.Grader, limit time.Duration) ([]core.Verdict, []core.Measurement) {
	if j.cleanup == nil {
		return runJobWithTimeout(ctx, j, rc, g, limit)
	}
	tr := j.trs[0]
	kubeconfig, live := liveCluster(tr)
	if !live {
		return runJobWithTimeout(ctx, j, rc, g, limit)
	}
	attempt := *rc
	attempt.ExecutionID = uuid.NewString()
	p := j.cleanup
	record := func(status string, stop bool, detail string) {
		message := fmt.Sprintf("cleanup %s for %s (%s): %s", status, tr.ID, attempt.ExecutionID, detail)
		if stop {
			p.stopped = message
		}
		rc.RecordIncident(core.Incident{Type: "cleanup", Stage: "cleanup", TR: tr.ID, Variant: tr.Variant, Tool: j.tool, Message: message, Severity: "warning", BlocksCertification: stop})
		if rc.Logger != nil {
			rc.Logger.Warn(message)
		}
	}
	rc.SetStage("inventory", j.trs)
	tool, _ := resolveTool(tr)
	if tool.WorkloadNamespaces == nil {
		return errTR(tr, "missing inventory namespace resolver"), nil
	}
	names, err := tool.WorkloadNamespaces(tr, attempt.ExecutionID)
	if err != nil {
		return errTR(tr, err.Error()), nil
	}
	executionLabel := ""
	if tool.ExecutionLabel != nil {
		executionLabel = tool.ExecutionLabel(tr)
	}
	execution, err := p.begin(ctx, kubeconfig, attempt.ExecutionID, names, executionLabel)
	if err != nil {
		record("unavailable", true, err.Error())
		return errTR(tr, p.stopped), nil
	}
	attempt.TrackSnapshotNamespace = execution.TrackSnapshotNamespace
	attempt.TrackStorageClass = execution.TrackStorageClass
	save := func(phase, status string, s inventory.Inventory) {
		path := filepath.Join(attempt.WorkDir, "inventory", attempt.ExecutionID+"-"+phase+".txt")
		err := safefs.WriteWriterAtomic(path, 0600, func(w io.Writer) error {
			if _, err := fmt.Fprintf(w, "tr=%s variant=%s execution=%s phase=%s cleanup=%s\n", tr.ID, tr.Variant, attempt.ExecutionID, phase, status); err != nil {
				return err
			}
			return s.WriteReport(w)
		})
		if err != nil {
			record("report-error", true, err.Error())
			return
		}
		rc.RecordArtifacts(j.trs, []string{path})
		if rc.Logger != nil {
			rc.Logger.Info("execution inventory", "tr", tr.ID, "execution", attempt.ExecutionID, "phase", phase, "cleanup", status, "created", len(s.History), "present", len(s.Survivors), "gaps", s.Gaps, "artifact", path)
		}
	}
	attempt.SetStage = func(stage string, trs []core.TestRequirement) {
		if stage == "teardown" {
			save("before-teardown", "tracking", execution.Inventory())
		}
		rc.SetStage(stage, trs)
	}
	vs, ms := runJobWithTimeout(ctx, j, &attempt, g, limit)
	wait := ctx
	timeout := p.policy.WaitTimeout()
	if timeout > 0 {
		var cancel context.CancelFunc
		wait, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	rc.SetStage("cleanup", j.trs)
	s, err := execution.WaitForDeletion(wait)
	status := "deleted"
	switch {
	case ctx.Err() != nil:
		status = "cancelled"
	case err != nil:
		status = "timeout"
		record(status, p.policy.OnTimeout == config.CleanupStop, fmt.Sprintf("%d surviving objects after %s; inventory/%s-finish.txt", len(s.Survivors), timeout, attempt.ExecutionID))
	case len(s.Gaps) > 0:
		status = "unverified"
		record(status, false, fmt.Sprintf("%v", s.Gaps))
	}
	save("finish", status, s)
	if status == "timeout" && p.policy.OnTimeout != config.CleanupStop {
		p.lateReports = append(p.lateReports, func() {
			save("plan-end", "tracking", execution.Inventory())
		})
	}
	return vs, ms
}
