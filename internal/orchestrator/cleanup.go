package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/config"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/grader"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
)

const preTeardownConfirmationTimeout = 30 * time.Minute

type planCleanup struct {
	policy          config.Cleanup
	clusters        map[string]*k8s.Cluster
	recordResources func(core.CleanupResources)
	stopMu          sync.Mutex
	stopped         string
}

func (p *planCleanup) stopReason() string {
	if p == nil {
		return ""
	}
	p.stopMu.Lock()
	defer p.stopMu.Unlock()
	return p.stopped
}

func liveCluster(tr core.TestRequirement) (string, bool) {
	tool, ok := resolveTool(tr)
	if !ok || tool.LiveCluster == nil {
		return "", false
	}
	return tool.LiveCluster(tr)
}

type attemptInventory interface {
	Refresh(context.Context) error
	WaitClean(context.Context) (inventory.CleanupResult, error)
	Close()
}

type emptyInventory struct{}

func (emptyInventory) Refresh(context.Context) error { return nil }
func (emptyInventory) WaitClean(context.Context) (inventory.CleanupResult, error) {
	return inventory.CleanupResult{}, nil
}
func (emptyInventory) Close() {}

type cleanupAttempt struct {
	rc        *core.RunCtx
	tr        core.TestRequirement
	execution attemptInventory
	timeout   time.Duration
	live      bool
}

func (j job) runAttempt(ctx context.Context, rc *core.RunCtx, g *grader.Grader, progress *progressTracker, limit time.Duration) ([]core.Verdict, []core.Measurement) {
	attempt, err := j.prepareAttempt(ctx, rc)
	if err != nil {
		return errTR(j.trs[0], err.Error()), nil
	}
	defer attempt.execution.Close()
	j.beforeTeardown = func() {
		refresh, cancel := context.WithTimeout(ctx, preTeardownConfirmationTimeout)
		defer cancel()
		if err := attempt.execution.Refresh(refresh); err != nil && attempt.rc.Logger != nil {
			attempt.rc.Logger.Warn("pre-teardown inventory confirmation incomplete", "test", attempt.tr.ID, "execution_id", attempt.rc.ExecutionID, "err", err)
		}
	}
	vs, ms := runJobWithTimeout(ctx, j, attempt.rc, g, progress, limit)
	result := attempt.finish(ctx)
	if attempt.live {
		j.cleanup.handleResult(attempt, result)
	}
	return vs, ms
}

func (j job) prepareAttempt(ctx context.Context, rc *core.RunCtx) (*cleanupAttempt, error) {
	tr := j.trs[0]
	attempt := &cleanupAttempt{rc: rc, tr: tr, execution: emptyInventory{}}
	if j.cleanup == nil {
		return attempt, nil
	}
	kubeconfig, live := liveCluster(tr)
	if !live {
		return attempt, nil
	}
	rc.SetStage("inventory", j.trs)
	tool, _ := resolveTool(tr)
	if tool.WorkloadNamespaces == nil {
		return nil, errors.New("missing inventory namespace resolver")
	}
	run := *rc
	run.ExecutionID = uuid.NewString()
	names, err := tool.WorkloadNamespaces(tr, run.ExecutionID)
	if err != nil {
		return nil, err
	}
	label := ""
	if tool.ExecutionLabel != nil {
		label = tool.ExecutionLabel(tr)
	}
	attempt.rc = &run
	attempt.timeout = j.cleanup.policy.WaitTimeout()
	attempt.live = true
	cluster := j.cleanup.clusters[kubeconfig]
	if cluster == nil {
		message := j.cleanup.recordIncident(attempt, "unavailable", true, "discovery was not provisioned for this cluster")
		return nil, errors.New(message)
	}
	execution, err := cluster.BeginExecution(ctx, run.ExecutionID, names, label)
	if err != nil {
		message := j.cleanup.recordIncident(attempt, "unavailable", true, err.Error())
		return nil, errors.New(message)
	}
	attempt.execution = execution
	run.Resources = execution
	return attempt, nil
}

func (a *cleanupAttempt) finish(ctx context.Context) core.CleanupResources {
	wait := ctx
	if a.timeout > 0 {
		var cancel context.CancelFunc
		wait, cancel = context.WithTimeout(ctx, a.timeout)
		defer cancel()
	}
	if a.live {
		a.rc.SetStage("cleanup", []core.TestRequirement{a.tr})
	}
	outcome, err := a.execution.WaitClean(wait)
	result := core.CleanupResources{
		TR: a.tr.ID, Variant: a.tr.Variant, ExecutionID: a.rc.ExecutionID,
		Unknown:          outcome.Gaps,
		NotDeleted:       outcome.NotDeleted,
		ExcludedFromWait: outcome.ExcludedFromWait,
	}
	switch {
	case ctx.Err() != nil:
		result.Status = core.CleanupStatusCancelled
		result.Unknown = append(result.Unknown, "Cleanup observation stopped: "+ctx.Err().Error())
	case err != nil:
		result.Status = core.CleanupStatusTimeout
	case len(outcome.Gaps) > 0:
		result.Status = core.CleanupStatusUnverified
	default:
		result.Status = core.CleanupStatusDeleted
	}
	return result
}

func (p *planCleanup) handleResult(a *cleanupAttempt, result core.CleanupResources) {
	status := string(result.Status)
	switch result.Status {
	case core.CleanupStatusTimeout:
		stop := p.policy.OnTimeout == config.CleanupStop
		detail := fmt.Sprintf("%d surviving objects after %s", len(result.NotDeleted), a.timeout)
		p.recordIncident(a, status, stop, detail)
	case core.CleanupStatusUnverified:
		p.recordIncident(a, status, false, fmt.Sprint(result.Unknown))
	}
	if p.recordResources != nil {
		p.recordResources(result)
	}
}

func (p *planCleanup) recordIncident(a *cleanupAttempt, status string, stop bool, detail string) string {
	rc, tr := a.rc, a.tr
	message := fmt.Sprintf("cleanup %s for %s (%s): %s", status, tr.ID, rc.ExecutionID, detail)
	if stop {
		p.stopMu.Lock()
		if p.stopped == "" {
			p.stopped = message
		}
		p.stopMu.Unlock()
	}
	rc.RecordIncident(core.Incident{
		Type: "cleanup", Stage: "cleanup", TR: tr.ID, Variant: tr.Variant, Tool: tr.AutomationTool,
		Message: message, Severity: "warning", BlocksCertification: stop,
	})
	if rc.Logger != nil {
		rc.Logger.Warn(message)
	}
	return message
}
