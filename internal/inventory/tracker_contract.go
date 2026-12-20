package k8s

import (
	"context"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
)

// KubernetesSessionFactory creates independent tracking sessions for sequential attempts.
type KubernetesSessionFactory interface {
	NewSession(context.Context, KubernetesEventSink, ...string) (KubernetesSession, error)
}

// KubernetesSession runs workload watches and named lookups for one attempt.
type KubernetesSession interface {
	Start([]string, []TrackedLookup) error
	ResolveKind(core.Resource) (schema.GroupVersionKind, error)
	Watch(string, schema.GroupVersionKind, string) error
	FollowObject(TrackedLookup)
	GetObject(context.Context, K8sKey) (Object, bool, error)
	// Request registers a target without waiting for a lookup or calling the sink.
	Request(TrackedLookup)
	Close()
}

// TrackedLookup identifies a named Kubernetes object and its lookup request.
type TrackedLookup struct {
	Kind        schema.GroupVersionKind
	Namespace   string
	Name        string
	Token       uint64
	ExpectedUID types.UID
	discovered  bool
}

// KubernetesEventSink receives native tracker callbacks before translation.
type KubernetesEventSink interface {
	Observe(watch.EventType, Object, bool, time.Time) error
	MarkGap(schema.GroupVersionKind, string)
	Missing(corev1.ObjectReference, time.Time) error
	AcceptLookup(TrackedLookup, Object, bool, types.UID) (Object, bool, error)
	WatchStatus(string, error)
	LookupStatus(TrackedLookup, error)
}
