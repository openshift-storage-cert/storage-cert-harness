package k8s

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	reconcileInterval     = 10 * time.Second
	discoveryFailureLimit = 5
)

type jobKind string

const (
	jobDiscover  jobKind = "unresolved discovery"
	jobLifecycle jobKind = "unresolved lifecycle"
	jobNamed     jobKind = "unresolved named read"
	jobCatchup   jobKind = "unresolved scope catch-up"
	jobRecovery  jobKind = "unresolved scope recovery"
	jobCoverage  jobKind = "unresolved cleanup snapshot"
)

type jobKey struct {
	kind jobKind
	key  K8sKey
}

type inventoryJob struct {
	jobKey
	pass     uint64
	revision uint64
	version  string
	deleted  bool
	scopes   []K8sKey
}

type jobFailure struct {
	message string
	count   int
}

type jobResult struct {
	job                inventoryJob
	sourceRelationship *unstructured.Unstructured
	targets            []observation
	snapshot           scopeSnapshot
	err                error
}

func (e *ExecutionInventory) workDiscovery(brain BrainFactory) {
	var pass DiscoveryPass
	var generation uint64
	for {
		select {
		case <-e.ctx.Done():
			return
		case job := <-e.discoveryJobs:
			if pass == nil || job.pass != generation {
				pass = brain.Pass()
				generation = job.pass
			}
			result := e.discoverJob(job, pass)
			if !e.submit(e.ctx, func(l *executionLoop) { l.apply(result) }) {
				return
			}
		}
	}
}

func (e *ExecutionInventory) workReads(jobs <-chan inventoryJob, read func(inventoryJob) jobResult) {
	for {
		select {
		case <-e.ctx.Done():
			return
		case job := <-jobs:
			result := read(job)
			if !e.submit(e.ctx, func(l *executionLoop) { l.apply(result) }) {
				return
			}
		}
	}
}

func (e *ExecutionInventory) readJob(job inventoryJob) jobResult {
	item, found, err := e.tracker.getObservation(e.ctx, job.key.nameKey())
	result := jobResult{job: job, err: err}
	if found {
		result.targets = []observation{item}
	} else if err == nil && job.kind == jobNamed {
		result.err = fmt.Errorf("registered name was absent")
	}
	return result
}

func (e *ExecutionInventory) discoverJob(job inventoryJob, pass DiscoveryPass) jobResult {
	ctx, cancel := context.WithTimeout(e.ctx, 30*time.Second)
	defer cancel()
	discovered, err := pass.Related(ctx, job.key)
	result := jobResult{job: job, err: err}
	if source := discovered.Source; source != nil && source.observed != nil && source.observed.item.Key == job.key {
		result.sourceRelationship = source.observed.evidence.Relationship
	}
	for _, target := range discovered.Targets {
		if target.observed != nil {
			result.targets = append(result.targets, *target.observed)
		}
	}
	return result
}

func (e *ExecutionInventory) snapshotJob(job inventoryJob) jobResult {
	snapshot, err := e.tracker.streams[job.key.GVK].snapshot(e.ctx, job.scopes)
	return jobResult{job: job, snapshot: snapshot, err: err}
}

func (l *executionLoop) enqueue(key jobKey) {
	if l.outstanding[key] {
		return
	}
	l.outstanding[key] = true
	switch key.kind {
	case jobLifecycle, jobNamed:
		l.lifecycleQueue = append(l.lifecycleQueue, key)
	case jobCatchup, jobRecovery, jobCoverage:
		l.snapshotQueue = append(l.snapshotQueue, key)
	case jobDiscover:
		l.discoveryQueue = append(l.discoveryQueue, key)
	}
}

func (l *executionLoop) run(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	progress := time.NewTicker(50 * time.Millisecond)
	defer progress.Stop()
	for l.ctx.Err() == nil {
		l.takeLosses()
		if l.reconcileDue && len(l.passPending) == 0 {
			l.reconcile()
		}
		var sendDiscovery chan inventoryJob
		var nextDiscovery inventoryJob
		if len(l.discoveryQueue) != 0 {
			nextDiscovery = l.nextJob(l.discoveryQueue[0])
			sendDiscovery = l.discoveryJobs
		}
		var sendLifecycle chan inventoryJob
		var nextLifecycle inventoryJob
		if len(l.lifecycleQueue) != 0 {
			nextLifecycle = l.nextJob(l.lifecycleQueue[0])
			sendLifecycle = l.lifecycleJobs
		}
		var sendSnapshot chan inventoryJob
		var nextSnapshot inventoryJob
		if len(l.snapshotQueue) != 0 {
			nextSnapshot = l.nextJob(l.snapshotQueue[0])
			sendSnapshot = l.snapshotJobs
		}
		select {
		case <-l.ctx.Done():
			return
		case message := <-l.inbox:
			message(l)
		case event := <-l.relatedEvents:
			l.observeRelated(event)
		case sendDiscovery <- nextDiscovery:
			l.discoveryQueue[0] = jobKey{}
			l.discoveryQueue = l.discoveryQueue[1:]
		case sendSnapshot <- nextSnapshot:
			l.snapshotQueue[0] = jobKey{}
			l.snapshotQueue = l.snapshotQueue[1:]
			if nextSnapshot.kind == jobRecovery {
				for _, scope := range nextSnapshot.scopes {
					delete(l.recovery, scope)
				}
			}
		case sendLifecycle <- nextLifecycle:
			l.lifecycleQueue[0] = jobKey{}
			l.lifecycleQueue = l.lifecycleQueue[1:]
		case <-ticker.C:
			l.reconcileDue = true
			l.retryReads()
			l.expireRelated(time.Now())
			// Alive owned records without watch coverage are polled every tick, during the run too.
			l.recheckLifecycles()
			if l.cleaning {
				l.logGateStatus()
			}
		case <-progress.C:
			l.checkFences()
		}
	}
}

func (l *executionLoop) nextJob(key jobKey) inventoryJob {
	record := l.ledger.resources[key.key]
	job := inventoryJob{
		jobKey: key, pass: l.pass, revision: record.revision,
		version: record.resourceVersion, deleted: record.item.State == core.StateDeleted,
	}
	switch key.kind {
	case jobCatchup:
		job.scopes = []K8sKey{key.key}
	case jobRecovery, jobCoverage:
		scopes := l.scopes
		if key.kind == jobRecovery {
			scopes = l.recovery
		}
		for scope := range scopes {
			if scope.GVK == key.key.GVK {
				job.scopes = append(job.scopes, scope)
			}
		}
	}
	return job
}

func (l *executionLoop) reconcile() {
	l.reconcileDue = false
	l.pass++
	clear(l.passPending)
	for _, record := range l.ledger.resources {
		if !record.owned {
			continue
		}
		// A stamped record already resolved its relationships at this exact content;
		// during cleanup that re-scan cannot add targets but keeps the queue never-idle.
		if l.cleaning && record.discovered.matches(record) {
			continue
		}
		l.scheduleDiscovery(record)
	}
	for key := range l.outstanding {
		if key.kind == jobDiscover {
			l.passPending[key] = true
		}
	}
}

func (l *executionLoop) retryReads() {
	for key := range l.failures {
		if key.kind == jobCatchup || key.kind == jobNamed || key.kind == jobRecovery || key.kind == jobCoverage {
			l.enqueue(key)
		}
	}
}

func (l *executionLoop) recheckLifecycles() {
	for _, record := range l.ledger.resources {
		if record.owned {
			l.scheduleLifecycle(record)
		}
	}
}

func (l *executionLoop) startCleanup() {
	if l.cleaning {
		return
	}
	l.cleaning = true
	l.logger.Debug("cleanup gate opened", "attempt", l.id, "ledger", len(l.ledger.resources), "scopes", len(l.scopes))
	l.recheckLifecycles()
	pending := l.snapshotQueue
	l.snapshotQueue = nil
	for scope := range l.scopes {
		l.enqueue(jobKey{kind: jobCoverage, key: K8sKey{GVK: scope.GVK}})
	}
	l.snapshotQueue = append(l.snapshotQueue, pending...)
	l.retryReads()
	l.reconcile()
}

// jobFingerprint captures the record state a discovery job was dispatched against.
func jobFingerprint(job inventoryJob) discoveryStamp {
	stamp := discoveryStamp{revision: job.revision, deleted: job.deleted}
	if job.key.GVK.Kind == "Pod" {
		stamp.version = job.version
	}
	return stamp
}

// markDiscovered stamps a record whose discovery pass matched its current content.
func (l *executionLoop) markDiscovered(job inventoryJob) {
	record := l.ledger.resources[job.key]
	if fingerprintOf(record) != jobFingerprint(job) {
		return
	}
	record.discovered = jobFingerprint(job)
	l.ledger.put(record)
}

func (l *executionLoop) apply(result jobResult) {
	job := result.job
	delete(l.outstanding, job.jobKey)
	if job.kind == jobDiscover && job.pass == l.pass {
		delete(l.passPending, job.jobKey)
	}
	record := l.ledger.resources[job.key]
	switch job.kind {
	case jobDiscover:
		revision := record.revision
		if result.sourceRelationship != nil && record.owned && record.evidence.Relationship == nil {
			record.evidence.Relationship = result.sourceRelationship
			record.revision++
			l.ledger.put(record)
		}
		jobState := jobFingerprint(job)
		if jobState.revision != revision {
			l.scheduleDiscovery(record)
			return
		}
		for _, target := range result.targets {
			current, known := l.ledger.resources[target.item.Key]
			if !known || !current.owned || olderVersion(current.resourceVersion, target.resourceVersion) {
				l.observe(target, true)
			}
		}
		if job.pass != l.pass || fingerprintOf(record) != jobState {
			l.scheduleDiscovery(record)
		}
		if result.err == nil {
			l.markDiscovered(job)
		}
	case jobLifecycle:
		if record.item.State == core.StateDeleted || job.version != record.resourceVersion {
			delete(l.failures, job.jobKey)
			return
		}
		if result.err == nil && (len(result.targets) == 0 || result.targets[0].item.Key != job.key) {
			gone := record.observation
			gone.item.State = core.StateDeleted
			l.observe(gone, false)
			if len(result.targets) != 0 {
				l.reconcileDue = true
			}
		}
		for _, target := range result.targets {
			l.observe(target, false)
		}
	case jobNamed:
		for _, target := range result.targets {
			l.observe(target, false)
		}
	case jobCatchup, jobRecovery, jobCoverage:
		if result.err == nil {
			if job.kind == jobCoverage {
				// Leave absence reconciliation to the fence so delayed source updates can enter the ledger.
				for _, item := range result.snapshot.items {
					l.observe(item, false)
				}
				l.fences[job.key.GVK] = result.snapshot
			} else {
				l.applySnapshot(result.snapshot)
			}
		} else if job.kind == jobRecovery {
			for _, scope := range job.scopes {
				l.recovery[scope] = true
			}
		}
		if job.kind == jobRecovery && result.err == nil {
			for scope := range l.recovery {
				if scope.GVK == job.key.GVK {
					l.enqueue(job.jobKey)
					break
				}
			}
		}
	}
	if result.err == nil {
		delete(l.failures, job.jobKey)
	} else {
		failure := l.failures[job.jobKey]
		failure.count++
		failure.message = result.err.Error()
		l.failures[job.jobKey] = failure
	}
}

// confirmedAbsence returns the ledger keys a scope snapshot proves deleted.
func (l *executionLoop) confirmedAbsence(snapshot scopeSnapshot) map[K8sKey]bool {
	present := make(map[K8sKey]bool, len(snapshot.items))
	for _, item := range snapshot.items {
		present[item.item.Key] = true
	}
	absent := make(map[K8sKey]bool)
	for _, scope := range snapshot.scopes {
		for _, key := range l.ledger.keys(scope) {
			if !present[key] && snapshotCanConfirmAbsence(l.ledger.resources[key], snapshot.version) {
				absent[key] = true
			}
		}
	}
	return absent
}

func (l *executionLoop) applySnapshot(snapshot scopeSnapshot) {
	for _, item := range snapshot.items {
		l.observe(item, false)
	}
	for key := range l.confirmedAbsence(snapshot) {
		record := l.ledger.resources[key]
		gone := record.observation
		gone.item.State = core.StateDeleted
		gone.resourceVersion = snapshot.version
		l.observe(gone, false)
	}
}

func snapshotCanConfirmAbsence(record resourceRecord, version string) bool {
	rv := record.resourceVersion
	return record.item.State != core.StateDeleted && (rv == version || olderVersion(rv, version))
}

// logGateStatus exposes the gate's queue state each tick so stalls are diagnosable from run logs.
func (l *executionLoop) logGateStatus() {
	outstanding := make(map[jobKind]int)
	for job := range l.outstanding {
		outstanding[job.kind]++
	}
	l.logger.Debug("cleanup gate status",
		"attempt", l.id, "pass", l.pass, "reconcile_due", l.reconcileDue,
		"ledger", len(l.ledger.resources), "outstanding", len(l.outstanding), "outstanding_kinds", outstanding,
		"pass_pending", len(l.passPending), "discovery_queue", len(l.discoveryQueue),
		"lifecycle_queue", len(l.lifecycleQueue), "snapshot_queue", len(l.snapshotQueue),
		"failures", len(l.failures), "covered", len(l.covered), "scopes", len(l.scopes))
}

func (l *executionLoop) checkFences() {
	for kind, snapshot := range l.fences {
		if !l.tracker.covered(kind, snapshot.version) {
			continue
		}
		// The fence command follows all inbox deliveries made before the cursor advanced.
		select {
		case l.inbox <- func(l *executionLoop) {
			l.applySnapshot(snapshot)
			for _, scope := range snapshot.scopes {
				l.covered[scope] = true
			}
			for scope := range l.scopes {
				if scope.GVK == kind && !l.covered[scope] {
					l.enqueue(jobKey{kind: jobCoverage, key: K8sKey{GVK: kind}})
					break
				}
			}
		}:
			delete(l.fences, kind)
		default:
		}
	}
}

func (l *executionLoop) coverageComplete() bool {
	for scope := range l.scopes {
		if !l.covered[scope] {
			return false
		}
	}
	return true
}

func (l *executionLoop) settled() bool {
	if !l.cleaning || len(l.outstanding) != 0 || !l.coverageComplete() {
		return false
	}
	for _, failure := range l.failures {
		if failure.count < discoveryFailureLimit {
			return false
		}
	}
	for _, record := range l.ledger.resources {
		if record.owned && record.item.State != core.StateDeleted && !strings.EqualFold(record.evidence.Labels[skipCleanupWaitLabel], "true") {
			return false
		}
	}
	return true
}

func hasRelationship(object *unstructured.Unstructured) bool {
	if object == nil {
		return false
	}
	switch object.GetKind() {
	case "PersistentVolumeClaim":
		name, _, _ := unstructured.NestedString(object.Object, "spec", "volumeName")
		return name != ""
	case "VolumeSnapshot":
		name, _, _ := unstructured.NestedString(object.Object, "status", "boundVolumeSnapshotContentName")
		return name != ""
	default:
		return true
	}
}
