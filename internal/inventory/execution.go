package inventory

import (
	"context"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

// Execution is one attempt's live inventory session: the resource registrar
// tools extend tracking with, plus the cleanup wait and teardown.
type Execution interface {
	core.ResourceRegistrar
	// WaitClean blocks until cleanup settles or the context ends.
	WaitClean(context.Context) (CleanupResult, error)
	Close()
}

// Cluster owns the plan run’s watches and opens per-attempt inventory sessions.
type Cluster interface {
	BeginExecution(ctx context.Context, id string, names []string, executionLabel string) (Execution, error)
	Close()
}
