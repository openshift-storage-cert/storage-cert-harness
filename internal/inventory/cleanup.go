package inventory

import "github.com/openshift-storage-cert/storage-cert-harness/internal/core"

// CleanupResult describes the resources and observation gaps at the end of a cleanup wait.
type CleanupResult struct {
	NotDeleted       []core.Resource
	ExcludedFromWait []core.CleanupExclusion
	Gaps             []string
}
