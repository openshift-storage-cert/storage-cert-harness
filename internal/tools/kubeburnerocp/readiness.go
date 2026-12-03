package kubeburnerocp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/google/uuid"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/safefs"
)

const (
	readinessFile      = "migration-readiness.json"
	maxDiagnosticBytes = 256 << 10
)

type blocker struct {
	objectRef
	Reason     string    `json:"reason"`
	ObservedAt time.Time `json:"observed_at"`
	SourceTime string    `json:"source_time,omitempty"`
	Terms      []string  `json:"message_terms,omitempty"`
}

// Keep the first blocking observation per kind (and the first Warning), the
// latest fully read snapshot, and the last partial/identity failure separately.
type readinessDiagnostic struct {
	TR            string             `json:"tr"`
	Variant       string             `json:"variant,omitempty"`
	Scenario      string             `json:"scenario,omitempty"`
	Part          string             `json:"part"`
	UUID          string             `json:"uuid"`
	Namespace     string             `json:"namespace"`
	Child         childProgress      `json:"child"`
	First         map[string]blocker `json:"first_observed,omitempty"`
	Latest        *readinessSample   `json:"latest_complete,omitempty"`
	Partial       *readinessSample   `json:"latest_partial,omitempty"`
	IdentityError *identityError     `json:"last_identity_error,omitempty"`
}

func (d *readinessDiagnostic) retain(sample *readinessSample, identityErr *identityError) {
	if identityErr != nil {
		d.IdentityError = identityErr
		return
	}
	for _, r := range sample.Objects {
		if r.BlockReason == "" {
			continue
		}
		key := r.Kind
		ref := r.objectRef
		if r.Regarding != nil {
			key = r.Phase
			ref = *r.Regarding
		}
		if _, ok := d.First[key]; !ok {
			d.First[key] = blocker{ref, r.BlockReason, sample.ObservedAt, r.SourceTime, r.Terms}
		}
	}
	if len(sample.Errors) == 0 {
		d.Latest = sample
	} else {
		d.Partial = sample
	}
}

func (d *readinessDiagnostic) save(path string) error {
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if len(data)+1 > maxDiagnosticBytes {
		return errors.New("migration readiness diagnostic exceeded output limit")
	}
	return safefs.WriteFileAtomic(path, append(data, '\n'), 0o600)
}

func runMigration(ctx context.Context, rc *core.RunCtx, tr core.TestRequirement, cmd *exec.Cmd) error {
	benchmarkID := uuid.NewString()
	cmd.Args = append(cmd.Args, "--uuid", benchmarkID)
	p := &progressObserver{wake: make(chan struct{}, 1), state: childProgress{Subphase: "unknown", Markers: map[string]time.Time{}}}
	p.iterations, _ = asInt(tr.Params["iterations"])
	p.perIteration, _ = asInt(tr.Params["iteration_vms"])
	stdout, stderr := &markerStream{progress: p}, &markerStream{progress: p}
	cmd.Stdout = io.MultiWriter(stdout, cmd.Stdout)
	cmd.Stderr = io.MultiWriter(stderr, cmd.Stderr)

	budget := 4 * time.Hour // kube-burner-ocp --timeout default, measured from launch
	if raw, ok := asString(tr.Params["timeout"]); ok {
		if timeout, err := time.ParseDuration(raw); err == nil {
			budget = timeout
		}
	}
	sampleCtx, cancel := context.WithTimeout(ctx, budget)
	d := readinessDiagnostic{TR: tr.ID, Variant: tr.Variant, Scenario: rc.Scenario, Part: rc.RunID, UUID: benchmarkID,
		Namespace: WorkloadVirtMigration, First: map[string]blocker{}}
	path := filepath.Join(cmd.Dir, readinessFile)
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	saved := false
	save := func() {
		d.Child = p.snapshot()
		if err := d.save(path); err != nil {
			rc.Logger.Warn("could not save migration readiness diagnostic", "err", err)
		} else {
			saved = true
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		monitorReadiness(sampleCtx, p, &d, kubeReadPage, save)
	}()
	err := cmd.Run()
	cancel()
	<-done // No diagnostic API reads after returning from Run, including on success.
	stdout.flush()
	stderr.flush()
	if err == nil && ctx.Err() == nil {
		return nil
	}
	if d.Latest == nil && d.Partial == nil && d.IdentityError == nil {
		reason := "child exited before namespace could be verified"
		if p.snapshot().RunID == "" {
			reason = "watcher runid unavailable"
		}
		d.IdentityError = &identityError{ObservedAt: time.Now().UTC(), ExpectedRunID: p.snapshot().RunID, Reason: reason}
	}
	save() // Include final child markers. The cluster may already have been cleaned.
	if saved {
		if rc.RecordArtifacts != nil {
			rc.RecordArtifacts([]core.TestRequirement{tr}, []string{path})
		}
		var details []any
		s := d.Latest
		if d.Partial != nil && (s == nil || d.Partial.ObservedAt.After(s.ObservedAt)) {
			s = d.Partial
		}
		if s != nil {
			details = append(details, "observed_vms", s.VMs, "unready_vms", s.VMs-s.ReadyVMs)
		}
		for _, kind := range []string{"Warning", podKind, pvcKind, dvKind, vmiKind, vmKind} {
			if b, ok := d.First[kind]; ok {
				details = append(details, "uid", b.UID, "reason", b.Reason)
				break
			}
		}
		if d.IdentityError != nil {
			details = append(details, "identity_error", d.IdentityError.Reason)
		}
		rc.Logger.Warn("migration readiness diagnostic", append([]any{"path", path, "uuid", benchmarkID}, details...)...)
	}
	return err
}

// Sample on the create trigger, periodically, and once with a full sample
// budget left before the earlier deadline. Short test/child budgets scale all
// three intervals. Reserve a final slice of time to publish and join.
func monitorReadiness(ctx context.Context, p *progressObserver, d *readinessDiagnostic, get readPage, save func()) {
	deadline, _ := ctx.Deadline()
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return
	}
	cutoff := deadline.Add(-min(time.Second, remaining/10))
	sampleBudget := min(30*time.Second, remaining/3)
	finalStart := cutoff.Add(-sampleBudget)
	delay := min(10*time.Second, remaining/8)
	cadence := min(time.Minute, remaining/4)
	retryDelay := min(3*time.Second, cadence)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	var pinnedUID string
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.wake:
			retryDelay = min(3*time.Second, cadence)
		case <-timer.C:
		}
		now := time.Now()
		if ctx.Err() != nil || !now.Before(cutoff) {
			return
		}
		child := p.snapshot()
		// A later job can modify/delete the very objects that explained create.
		if child.pastCreate() {
			return
		}
		limit := now.Add(sampleBudget)
		if cutoff.Before(limit) {
			limit = cutoff
		}
		sampleCtx, cancel := context.WithDeadline(ctx, limit)
		sample, identityErr := captureReadiness(sampleCtx, get, d.UUID, pinnedUID, child)
		cancel()
		if p.snapshot().pastCreate() {
			return // The reads overlapped another job or its cleanup.
		}
		if sample != nil {
			pinnedUID = sample.NamespaceUID
		}
		d.retain(sample, identityErr)
		save()
		if !now.Before(finalStart) {
			return
		}
		delay = cadence
		if pinnedUID == "" || (sample != nil && sample.VMs == 0) {
			delay = retryDelay
			retryDelay = min(cadence, 2*retryDelay)
		}
		timer.Reset(min(delay, max(0, time.Until(finalStart))))
	}
}
