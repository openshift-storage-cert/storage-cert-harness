package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/config"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/grader"
	inventory "github.com/openshift-storage-cert/storage-cert-harness/internal/inventory"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/safefs"
)

type cleanupCluster struct {
	tracker   inventory.KubernetesSessionFactory
	discovery inventory.DiscoveryService
}

type planCleanup struct {
	policy          config.Cleanup
	clusters        map[string]*cleanupCluster
	executions      map[string]*inventory.ExecutionInventory
	lateReports     []func()
	recordResources func(core.CleanupResources)
	stopped         string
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
	if _, exists := p.executions[id]; exists {
		return nil, fmt.Errorf("execution ID %q already registered", id)
	}
	cluster, ok := p.clusters[kubeconfig]
	if !ok || cluster.discovery == nil {
		return nil, fmt.Errorf("discovery was not provisioned for this cluster")
	}
	execution, err := inventory.BeginExecution(ctx, cluster.tracker, id, names, cluster.discovery, executionLabel)
	if err != nil {
		return nil, err
	}
	if p.executions == nil {
		p.executions = make(map[string]*inventory.ExecutionInventory)
	}
	p.executions[id] = execution
	return execution, nil
}

type cleanupAttempt struct {
	rc        *core.RunCtx
	tr        core.TestRequirement
	execution *inventory.ExecutionInventory
	timeout   time.Duration
}

func (j job) runAttempt(ctx context.Context, rc *core.RunCtx, g *grader.Grader, progress *progressTracker, limit time.Duration) ([]core.Verdict, []core.Measurement) {
	attempt, err := j.prepareAttempt(ctx, rc)
	if err != nil {
		return errTR(j.trs[0], err.Error()), nil
	}
	if attempt == nil {
		return runJobWithTimeout(ctx, j, rc, g, progress, limit)
	}

	plan := j.cleanup
	j.beforeTeardown = func() {
		plan.saveInventory(attempt, "before-teardown", "tracking", attempt.execution.Inventory())
	}
	vs, ms := runJobWithTimeout(ctx, j, attempt.rc, g, progress, limit)
	inv, result := attempt.finish(ctx)
	plan.handleResult(attempt, inv, result)
	return vs, ms
}

// Offline jobs run with the original context and no cleanup attempt.
func (j job) prepareAttempt(ctx context.Context, rc *core.RunCtx) (*cleanupAttempt, error) {
	if j.cleanup == nil {
		return nil, nil
	}
	tr := j.trs[0]
	kubeconfig, live := liveCluster(tr)
	if !live {
		return nil, nil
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
	a := &cleanupAttempt{rc: &run, tr: tr, timeout: j.cleanup.policy.WaitTimeout()}
	a.execution, err = j.cleanup.begin(ctx, kubeconfig, run.ExecutionID, names, label)
	if err != nil {
		j.cleanup.recordIncident(a, "unavailable", true, err.Error())
		return nil, errors.New(j.cleanup.stopped)
	}
	run.Resources = a.execution
	return a, nil
}

// The finish artifact and the report describe the same point in time.
func (a *cleanupAttempt) finish(ctx context.Context) (inventory.Inventory, core.CleanupResources) {
	wait := ctx
	if a.timeout > 0 {
		var cancel context.CancelFunc
		wait, cancel = context.WithTimeout(ctx, a.timeout)
		defer cancel()
	}
	a.rc.SetStage("cleanup", []core.TestRequirement{a.tr})
	inv, err := a.execution.WaitForDeletion(wait)
	result := core.CleanupResources{
		TR: a.tr.ID, Variant: a.tr.Variant, ExecutionID: a.rc.ExecutionID,
		Unknown: append([]string(nil), inv.Gaps...),
	}
	switch {
	case ctx.Err() != nil:
		result.Status = core.CleanupStatusCancelled
		result.Unknown = append(result.Unknown, "Cleanup observation stopped: "+ctx.Err().Error())
	case err != nil:
		result.Status = core.CleanupStatusTimeout
	case len(inv.Gaps) > 0:
		result.Status = core.CleanupStatusUnverified
	default:
		result.Status = core.CleanupStatusDeleted
	}
	for _, r := range inv.PendingDeletion() {
		result.NotDeleted = append(result.NotDeleted, r.Resource())
	}
	for _, r := range inv.Survivors {
		if r.SkipCleanupWait {
			reason := r.CleanupWaitReason
			if reason == "" {
				reason = "Marked to skip cleanup wait"
			}
			result.ExcludedFromWait = append(result.ExcludedFromWait, core.CleanupExclusion{
				Resource: r.Resource(), Reason: reason,
			})
		}
	}
	return inv, result
}

func (p *planCleanup) handleResult(a *cleanupAttempt, inv inventory.Inventory, result core.CleanupResources) {
	status := string(result.Status)
	switch result.Status {
	case core.CleanupStatusTimeout:
		stop := p.policy.OnTimeout == config.CleanupStop
		detail := fmt.Sprintf("%d surviving objects after %s; inventory/%s-finish.txt", len(result.NotDeleted), a.timeout, result.ExecutionID)
		p.recordIncident(a, status, stop, detail)
		if !stop {
			p.lateReports = append(p.lateReports, func() {
				p.saveInventory(a, "plan-end", "tracking", a.execution.Inventory())
			})
		}
	case core.CleanupStatusUnverified:
		p.recordIncident(a, status, false, fmt.Sprint(result.Unknown))
	}
	p.saveInventory(a, "finish", status, inv)
	if p.recordResources != nil {
		p.recordResources(result)
	}
}

func (p *planCleanup) saveInventory(a *cleanupAttempt, phase, status string, inv inventory.Inventory) {
	rc, tr := a.rc, a.tr
	path := filepath.Join(rc.WorkDir, "inventory", rc.ExecutionID+"-"+phase+".txt")
	err := safefs.WriteWriterAtomic(path, 0600, func(w io.Writer) error {
		if _, err := fmt.Fprintf(w, "tr=%s variant=%s execution=%s phase=%s cleanup=%s\n", tr.ID, tr.Variant, rc.ExecutionID, phase, status); err != nil {
			return err
		}
		return inv.WriteReport(w)
	})
	if err != nil {
		p.recordIncident(a, "report-error", true, err.Error())
		return
	}
	rc.RecordArtifacts([]core.TestRequirement{tr}, []string{path})
	if rc.Logger != nil {
		rc.Logger.Info("execution inventory", "tr", tr.ID, "execution", rc.ExecutionID, "phase", phase, "cleanup", status, "created", len(inv.History), "present", len(inv.Survivors), "gaps", inv.Gaps, "artifact", path)
	}
}

func (p *planCleanup) recordIncident(a *cleanupAttempt, status string, stop bool, detail string) {
	rc, tr := a.rc, a.tr
	message := fmt.Sprintf("cleanup %s for %s (%s): %s", status, tr.ID, rc.ExecutionID, detail)
	if stop {
		p.stopped = message
	}
	rc.RecordIncident(core.Incident{
		Type: "cleanup", Stage: "cleanup", TR: tr.ID, Variant: tr.Variant, Tool: tr.AutomationTool,
		Message: message, Severity: "warning", BlocksCertification: stop,
	})
	if rc.Logger != nil {
		rc.Logger.Warn(message)
	}
}
