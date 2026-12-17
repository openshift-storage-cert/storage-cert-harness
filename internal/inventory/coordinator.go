package inventory

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

// Coordinator serializes observations, discovery results and inventory queries.
type Coordinator struct {
	ctx     context.Context
	cancel  context.CancelFunc
	inbox   chan command
	stopped chan struct{}
	workers sync.WaitGroup
	session KubernetesSession
	state   executionState
}

type command struct {
	apply func(*executionState)
	done  chan struct{}
}

// Only the coordinator loop changes this state.
type executionState struct {
	resolver    resourceResolver
	discovery   *discoveryWorker
	dirty       map[resourceID]bool
	observed    map[resourceID]observedVersion
	changed     chan struct{}
	unavailable map[string]string
	pending     map[uint64]TrackedLookup
}

func newCoordinator(ctx context.Context, l *Ledger) *Coordinator {
	ctx, cancel := context.WithCancel(ctx)
	c := &Coordinator{
		ctx: ctx, cancel: cancel,
		inbox: make(chan command, 64), stopped: make(chan struct{}),
		state: executionState{
			resolver:    newResourceResolver(l),
			unavailable: make(map[string]string),
			pending:     make(map[uint64]TrackedLookup),
		},
	}
	go c.run()
	return c
}

func (c *Coordinator) run() {
	defer close(c.stopped)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for c.ctx.Err() == nil {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			c.state.reconcileDiscovery()
		case req := <-c.inbox:
			req.apply(&c.state)
			close(req.done)
		}
	}
}

// Acknowledgement lets callers reuse event payloads and preserves watch order.
func (c *Coordinator) call(fn func(*executionState)) bool {
	if c.ctx.Err() != nil {
		<-c.stopped
		return false
	}
	req := command{apply: fn, done: make(chan struct{})}
	select {
	case <-c.stopped:
		return false
	case c.inbox <- req:
	}
	select {
	case <-req.done:
		return true
	case <-c.stopped:
		select {
		case <-req.done:
			return true
		default:
			return false
		}
	}
}

func (c *Coordinator) read(fn func(*executionState)) {
	if !c.call(fn) {
		// The final state stays readable after cancellation.
		fn(&c.state)
	}
}

// Worker reads share the command loop with writes and never run network operations on it.
func (c *Coordinator) GetByID(source, uid string) (record Record, ok bool) {
	c.read(func(s *executionState) { record, ok = s.resolver.ledger.GetByID(source, uid) })
	return
}

func (c *Coordinator) FindByName(kind ResourceKind, namespace, name string) (records []Record) {
	c.read(func(s *executionState) { records = s.resolver.ledger.FindByName(kind, namespace, name) })
	return
}

func (c *Coordinator) Close() {
	c.cancel()
	<-c.stopped
	if c.session != nil {
		c.session.Close()
	}
	c.workers.Wait()
}

// Wake cleanup after the pending batch has been scheduled.
func (s *executionState) signal() {
	if s.changed != nil && len(s.dirty) == 0 {
		close(s.changed)
		s.changed = nil
	}
}

func (c *Coordinator) Observe(event ResourceEventType, item Observation, seed bool, at time.Time) (err error) {
	if !c.call(func(s *executionState) {
		err = s.resolver.observe(event, item, seed, at)
		if err == nil && !seed && s.discovery != nil {
			s.markChanged(resourceID{item.Source, item.UID}, observedVersion{item.ResourceVersion, event == ResourceDeleted})
		}
		s.signal()
	}) {
		return c.ctx.Err()
	}
	return err
}

func (c *Coordinator) Missing(ref core.Resource, at time.Time) (err error) {
	if !c.call(func(s *executionState) {
		err = s.resolver.missing(ref, at)
		if err == nil && s.discovery != nil {
			id := resourceID{ref.Source, ref.UID}
			if prev, ok := s.observed[id]; ok && !prev.deleted {
				s.markChanged(id, observedVersion{prev.version, true})
			}
		}
		s.signal()
	}) {
		return c.ctx.Err()
	}
	return err
}

func (c *Coordinator) acceptLookup(token uint64, item Observation, baseline bool, previous string) (obj Observation, accepted bool, err error) {
	if !c.call(func(s *executionState) {
		obj, accepted, err = s.resolver.acceptLookup(token, item, baseline, previous)
	}) {
		return Observation{}, false, c.ctx.Err()
	}
	return
}

func (c *Coordinator) MarkGap(kind ResourceKind, reason string) {
	c.call(func(s *executionState) {
		s.resolver.markGap(kind, reason)
		s.signal()
	})
}

func (c *Coordinator) WatchStatus(key string, err error) {
	c.call(func(s *executionState) {
		prev := s.unavailable[key]
		if err == nil {
			delete(s.unavailable, key)
		} else {
			s.unavailable[key] = err.Error()
		}
		if s.unavailable[key] != prev {
			s.signal()
		}
	})
}

func (s *executionState) register(request lookup) TrackedLookup {
	key, fresh := s.resolver.track(request)
	if fresh {
		s.pending[key.Token] = key
	}
	return key
}

func (c *Coordinator) LookupsChecked(tokens []uint64, gaps []string) {
	c.call(func(s *executionState) {
		before := len(s.pending)
		for _, token := range tokens {
			delete(s.pending, token)
		}
		slices.Sort(gaps)
		s.resolver.setLookupGaps(gaps)
		if before != len(s.pending) || len(gaps) > 0 {
			s.signal()
		}
	})
}

type observedVersion struct {
	version string
	deleted bool
}

// Repeated GETs with the same version do not trigger another pass.
func (s *executionState) markChanged(id resourceID, current observedVersion) {
	if prev, ok := s.observed[id]; ok && prev == current && (current.version != "" || current.deleted) {
		return
	}
	s.observed[id] = current
	s.dirty[id] = true
}

func (s *executionState) reconcileDiscovery() {
	if len(s.dirty) == 0 {
		return
	}
	history := s.resolver.history()
	changed := make([]Record, 0, len(s.dirty))
	for _, r := range history {
		if s.dirty[resourceID{r.Source, r.UID}] {
			changed = append(changed, r)
		}
	}
	for _, request := range s.discovery.reconcile(history, changed) {
		s.discovery.enqueue(request)
	}
	clear(s.dirty)
	s.signal()
}
