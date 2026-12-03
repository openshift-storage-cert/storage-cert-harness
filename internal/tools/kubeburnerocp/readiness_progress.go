package kubeburnerocp

import (
	"bytes"
	"maps"
	"regexp"
	"strings"
	"sync"
	"time"
)

// A marker is stamped when this launch emits it. Keep one timestamp per known
// marker even when the child logs the same LIST failure every second.
type childProgress struct {
	RunID    string               `json:"runid,omitempty"`
	Job      string               `json:"last_triggered_job,omitempty"`
	Subphase string               `json:"subphase"`
	Markers  map[string]time.Time `json:"markers,omitempty"`
	Waits    int                  `json:"create_waits_entered"`
	DueVMs   *int                 `json:"due_vms"`
	APIError string               `json:"api_error,omitempty"`
}

// These jobs follow create-migrating-vms, even when its own trigger line was
// missed. Once observed, the boundary holds across later stdout/stderr writes.
func (s childProgress) pastCreate() bool {
	return !s.Markers["create-load-vms"].IsZero() || !s.Markers["remove-affinity-rule"].IsZero() || !s.Markers["migrate-vms"].IsZero()
}

type progressObserver struct {
	mu                       sync.Mutex
	state                    childProgress
	iterations, perIteration int
	wake                     chan struct{}
}

func (p *progressObserver) snapshot() childProgress {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.state
	s.Markers = maps.Clone(s.Markers)
	return s
}

var watcherID = regexp.MustCompile(`latency watcher for (?:start-fresh|create-migrating-vms) using selector \[kube-burner\.io/runid=([[:xdigit:]]{8}(?:-[[:xdigit:]]{4}){3}-[[:xdigit:]]{12})(?:\]| )`)

func (p *progressObserver) observe(line string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := &p.state
	now := time.Now().UTC()
	if s.RunID == "" && strings.Contains(line, "latency watcher") {
		if match := watcherID.FindStringSubmatch(line); match != nil {
			s.RunID = match[1]
			if s.Job == createJob {
				p.signal()
			}
		}
	}
	if _, tail, ok := strings.Cut(line, "Triggering job: "); ok {
		job, _, _ := strings.Cut(tail, `"`)
		switch strings.TrimSpace(job) {
		case "start-fresh", createJob, "create-load-vms", "migrate-vms", "remove-affinity-rule":
			s.Job = strings.TrimSpace(job)
			s.Markers[s.Job] = now
			s.Subphase = "unknown"
			if s.Job != "start-fresh" {
				p.signal()
			}
		}
		return
	}
	if s.Job != createJob {
		return
	}
	var marker string
	switch {
	case strings.Contains(line, "Waiting up to ") && strings.Contains(line, "for actions to be completed in namespace virt-migration"):
		marker = "wait_entry"
		s.Subphase = "unknown" // The child still has to join its create workers before polling.
		s.Waits++
		if s.Waits <= p.iterations && p.perIteration > 0 && s.Waits <= int(^uint(0)>>1)/p.perIteration {
			due := s.Waits * p.perIteration
			s.DueVMs = &due
		} else {
			s.DueVMs = nil
		}
	case strings.Contains(line, "Actions in namespace virt-migration completed"):
		marker, s.Subphase = "wait_completion", "unknown"
	case strings.Contains(line, "Error listing VirtualMachine") && strings.Contains(line, "virt-migration"):
		marker, s.APIError = "vm_list_error", apiErrorReason(line)
	case strings.Contains(line, "Error creating ") || strings.Contains(line, "error creating "):
		marker, s.APIError = "create_api_error", apiErrorReason(line)
	case strings.Contains(line, "Verifying created objects") || strings.Contains(line, "object verification failed"):
		marker, s.Subphase = "object_verification", "object_verification"
	case strings.Contains(line, "Executing foreground hook:") && strings.Contains(line, "check_vm_running"):
		marker, s.Subphase = "guest_ssh_hook", "guest_ssh_hook"
	case strings.Contains(line, "Hook completed at") || strings.Contains(line, "Pausing for ") || strings.Contains(line, "Job "+createJob+" took "):
		marker, s.Subphase = "create_finishing", "unknown"
	default:
		return
	}
	s.Markers[marker] = now
}

func (p *progressObserver) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// stdout and stderr each have their own writer. Assemble complete lines across
// arbitrary writes without buffering a large child payload or mixing streams.
type markerStream struct {
	progress *progressObserver
	line     []byte
	overlong bool
}

func (w *markerStream) Write(data []byte) (int, error) {
	length := len(data)
	for len(data) > 0 {
		line, rest, ended := bytes.Cut(data, []byte{'\n'})
		if len(w.line)+len(line) > 8192 {
			w.overlong = true
		}
		if !w.overlong {
			w.line = append(w.line, line...)
		}
		if ended {
			w.flush()
		}
		data = rest
	}
	return length, nil
}

func (w *markerStream) flush() {
	if len(w.line) > 0 && !w.overlong {
		w.progress.observe(string(w.line))
	}
	w.line, w.overlong = w.line[:0], false
}
