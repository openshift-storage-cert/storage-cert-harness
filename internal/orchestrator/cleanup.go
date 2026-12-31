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
)

type planCleanup struct {
	policy          config.Cleanup
	clusters        map[string]inventory.Cluster
	recordResources func(core.CleanupResources)
	stopMu          sync.Mutex
	reserved        map[string]map[string]bool
	released        chan struct{}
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

var errCleanupStopped = errors.New("plan stopped by cleanup policy")

func (p *planCleanup) reserve(ctx context.Context, cluster string, names []string) (func(), error) {
	for {
		p.stopMu.Lock()
		if p.stopped != "" {
			p.stopMu.Unlock()
			return nil, errCleanupStopped
		}
		if err := ctx.Err(); err != nil {
			p.stopMu.Unlock()
			return nil, err
		}
		active := p.reserved[cluster]
		overlap := false
		for _, name := range names {
			overlap = overlap || active[name]
		}
		if !overlap {
			if p.reserved == nil {
				p.reserved = make(map[string]map[string]bool)
			}
			if active == nil {
				active = make(map[string]bool)
				p.reserved[cluster] = active
			}
			for _, name := range names {
				active[name] = true
			}
			p.stopMu.Unlock()
			return func() {
				p.stopMu.Lock()
				defer p.stopMu.Unlock()
				for _, name := range names {
					delete(active, name)
				}
				if p.released != nil {
					close(p.released)
					p.released = nil
				}
			}, nil
		}
		if p.released == nil {
			p.released = make(chan struct{})
		}
		released := p.released
		p.stopMu.Unlock()
		select {
		case <-released:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func liveCluster(tr core.TestRequirement) (string, bool) {
	tool, ok := resolveTool(tr)
	if !ok || tool.LiveCluster == nil {
		return "", false
	}
	return tool.LiveCluster(tr)
}

type attemptInventory = inventory.Execution

type emptyInventory struct{}

func (emptyInventory) TrackNamed(core.Resource) error      { return nil }
func (emptyInventory) WatchCollection(core.Resource) error { return nil }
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
	release   func()
}

func (j job) runAttempt(ctx context.Context, rc *core.RunCtx, g *grader.Grader, progress *progressTracker, limit time.Duration) ([]core.Verdict, []core.Measurement) {
	attempt, err := j.prepareAttempt(ctx, rc)
	if errors.Is(err, errCleanupStopped) {
		return nil, nil
	}
	if err != nil {
		progress.start(j.trs[0])
		return errTR(j.trs[0], err.Error()), nil
	}
	if attempt.release != nil {
		defer attempt.release()
	}
	defer attempt.execution.Close()
	if j.cleanup.stopReason() != "" {
		return nil, nil
	}
	progress.start(j.trs[0])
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
		message := j.cleanup.recordIncident(attempt, "unavailable", true, "inventory was not initialized for this cluster")
		return nil, errors.New(message)
	}
	release, err := j.cleanup.reserve(ctx, kubeconfig, names)
	if err != nil {
		return nil, err
	}
	execution, err := cluster.BeginExecution(ctx, run.ExecutionID, names, label)
	if err != nil {
		message := j.cleanup.recordIncident(attempt, "unavailable", true, err.Error())
		release()
		return nil, errors.New(message)
	}
	attempt.release = release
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
