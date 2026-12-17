package inventory

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

type discoveryWorker struct {
	discovery Discovery
	reader    ResourceReader
	recorder  DiscoveryRecorder
	tracker   ResourceTracker

	mu            sync.Mutex
	pending       map[resourceID]core.Resource
	seen          map[resourceID]string
	failed        map[resourceID]discoveryFailure
	reconcile     func(history, changed []Record) []DiscoveryRequest
	active        bool
	retryInterval time.Duration
	wake          chan struct{}
	notify        func()
}

type discoveryFailure struct {
	resource core.Resource
	reason   string
}

func (w *discoveryWorker) enqueue(request DiscoveryRequest) {
	resource := request.Resource
	id := resourceID{resource.Source, resource.UID}
	w.mu.Lock()
	if version, ok := w.seen[id]; ok && !request.Revisit && version == request.Version {
		w.mu.Unlock()
		return
	}
	w.seen[id] = request.Version
	w.pending[id] = resource
	w.mu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *discoveryWorker) run(ctx context.Context) {
	interval := w.retryInterval
	if interval <= 0 {
		interval = 10 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
		case <-ticker.C:
			w.mu.Lock()
			for id, failure := range w.failed {
				if _, exists := w.pending[id]; !exists {
					w.pending[id] = failure.resource
				}
			}
			w.mu.Unlock()
		}
		for ctx.Err() == nil {
			w.mu.Lock()
			var resource core.Resource
			for id, candidate := range w.pending {
				resource = candidate
				delete(w.pending, id)
				break
			}
			if resource.UID != "" {
				w.active = true
			}
			w.mu.Unlock()
			if resource.UID == "" {
				break
			}
			w.finish(resource, w.discover(ctx, resource))
		}
	}
}

func (w *discoveryWorker) discover(ctx context.Context, resource core.Resource) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err = w.discoverOnce(attemptCtx, resource)
		cancel()
		if err == nil || ctx.Err() != nil {
			break
		}
		if attempt < 2 {
			timer := time.NewTimer(time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
		}
	}
	return err
}

// Track verified results even when another discovery branch failed.
func (w *discoveryWorker) discoverOnce(ctx context.Context, resource core.Resource) error {
	result, discoveryErr := w.discovery.FindRelated(ctx, resource, w.reader)
	if len(result.Resources)+len(result.Relationships)+len(result.Followups) == 0 {
		return discoveryErr
	}
	accepted, err := w.recorder.RecordDiscovery(ctx, result)
	discoveryErr = errors.Join(discoveryErr, err)
	for _, related := range accepted {
		discoveryErr = errors.Join(discoveryErr, w.tracker.Track(ctx, related))
	}
	return discoveryErr
}

func (w *discoveryWorker) finish(resource core.Resource, err error) {
	id := resourceID{resource.Source, resource.UID}
	w.mu.Lock()
	w.active = false
	if err != nil {
		if w.failed == nil {
			w.failed = make(map[resourceID]discoveryFailure)
		}
		reason := fmt.Sprintf("discovery %s %s %s/%s (%s): %v", resource.Source, resource.Kind, resource.Namespace, resource.Name, resource.UID, err)
		w.failed[id] = discoveryFailure{resource: resource, reason: reason}
	} else {
		delete(w.failed, id)
	}
	w.mu.Unlock()
	if w.notify != nil {
		w.notify()
	}
}

func (w *discoveryWorker) status() (bool, []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var gaps []string
	for _, failure := range w.failed {
		gaps = append(gaps, failure.reason)
	}
	return w.active || len(w.pending) > 0, gaps
}
