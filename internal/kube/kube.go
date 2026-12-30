// Package kube will hold the shared Kubernetes client helpers (client-go) for
// a possible future in-cluster execution mode (decisions/0024). It is a stub
// today — production integrations execute host binaries from PATH, so nothing
// in the core depends on it.
package kube

// Client is a placeholder for the shared cluster client. Provisioners and
// Runners will accept this (via core.RunCtx) once implemented.
type Client struct {
	// TODO: wrap client-go (kubernetes.Interface, dynamic client, rest.Config).
}
