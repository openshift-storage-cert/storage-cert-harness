// Package kube provides shared Kubernetes helpers.
package kube

import (
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// ExecutionLabel identifies Kubernetes objects created for a harness execution.
const ExecutionLabel = "storage-cert.openshift.io/execution-id"

// Config uses the same kubeconfig resolution for workload creation and observation.
func Config(path string) (*rest.Config, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = path
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
}

// Client is a placeholder for the shared cluster client. Provisioners and
// Runners will accept this (via core.RunCtx) once implemented.
type Client struct {
	// TODO: wrap client-go (kubernetes.Interface, dynamic client, rest.Config).
}
