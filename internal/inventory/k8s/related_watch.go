package k8s

import (
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const relatedEventLifetime = time.Minute

// ParentReference returns the ledger identity to check, or an empty key to ignore the event.
type ParentReference func(*unstructured.Unstructured) K8sKey

type relatedEvent struct {
	parent  K8sKey
	item    observation
	expires time.Time
}

func (l *executionLoop) resolveRelated(event relatedEvent) bool {
	known := false
	for _, key := range l.ledger.keys(event.parent.nameKey()) {
		if event.parent.UID != "" && key.UID != event.parent.UID {
			continue
		}
		if l.ledger.resources[key].owned {
			l.observe(event.item, true)
			return true
		}
		known = true
	}
	return known
}

func (l *executionLoop) observeRelated(event relatedEvent) {
	if l.resolveRelated(event) || !time.Now().Before(event.expires) {
		return
	}
	parent := event.parent.nameKey()
	waiting := l.pendingRelated[parent]
	key := event.item.item.Key
	if previous, exists := waiting[key]; exists {
		if !olderVersion(event.item.resourceVersion, previous.item.resourceVersion) {
			waiting[key] = event
		}
		return
	}
	if l.pendingRelatedCount >= eventBufferSize {
		return
	}
	if waiting == nil {
		waiting = make(map[K8sKey]relatedEvent)
		l.pendingRelated[parent] = waiting
	}
	waiting[key] = event
	l.pendingRelatedCount++
}

func (l *executionLoop) retryRelated(parent K8sKey) {
	parent = parent.nameKey()
	waiting := l.pendingRelated[parent]
	delete(l.pendingRelated, parent)
	l.pendingRelatedCount -= len(waiting)
	now := time.Now()
	for _, event := range waiting {
		if now.Before(event.expires) {
			l.observeRelated(event)
		}
	}
}

func (l *executionLoop) expireRelated(now time.Time) {
	for parent, waiting := range l.pendingRelated {
		for key, event := range waiting {
			if !now.Before(event.expires) {
				delete(waiting, key)
				l.pendingRelatedCount--
			}
		}
		if len(waiting) == 0 {
			delete(l.pendingRelated, parent)
		}
	}
}
