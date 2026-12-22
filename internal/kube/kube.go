// Package kube will hold the shared Kubernetes client helpers (client-go) used
// by image-based Runners and Provisioners. It is a stub today — the harness
// skeleton runs the example tool with no live cluster. See decisions/0003.
package kube

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Client is a placeholder for the shared cluster client. Provisioners and
// Runners will accept this (via core.RunCtx) once implemented.
type Client struct {
	// TODO: wrap client-go (kubernetes.Interface, dynamic client, rest.Config).
}

// PreserveKubeconfig resolves relative KUBECONFIG entries before a command changes directory.
func PreserveKubeconfig(cmd *exec.Cmd) error {
	paths := filepath.SplitList(os.Getenv("KUBECONFIG"))
	changed := false
	for i, path := range paths {
		if path == "" || filepath.IsAbs(path) {
			continue
		}
		absolute, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		paths[i] = absolute
		changed = true
	}
	if changed {
		cmd.Env = append(cmd.Environ(), "KUBECONFIG="+strings.Join(paths, string(os.PathListSeparator)))
	}
	return nil
}
