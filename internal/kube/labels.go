package kube

// SkipCleanupWaitLabel marks a resource that may remain after an execution.
const SkipCleanupWaitLabel = "storage-cert.openshift.io/skip-cleanup-wait" // #nosec G101 -- Kubernetes label key, not a credential.

// CleanupWaitReasonAnnotation describes why the resource is exempt from waiting.
const CleanupWaitReasonAnnotation = "storage-cert.openshift.io/cleanup-wait-reason" // #nosec G101 -- Kubernetes annotation key, not a credential.
