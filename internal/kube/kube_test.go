package kube

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestPreserveKubeconfigAcrossWorkingDirectories(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	if err := os.WriteFile("config", []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	t.Setenv("KUBECONFIG", "config")
	cmd := exec.Command("/bin/sh", "-c", `test -f "$KUBECONFIG" && test "$OTHER" = preserved`)
	cmd.Dir = workDir
	cmd.Env = append(os.Environ(), "OTHER=preserved")
	if err := PreserveKubeconfig(cmd); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Run(); err != nil {
		t.Fatalf("child could not use the original kubeconfig: %v", err)
	}
}

func TestPreserveKubeconfigPathList(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	abs := filepath.Join(root, "absolute")
	t.Setenv("KUBECONFIG", "relative"+string(os.PathListSeparator)+abs)
	cmd := exec.Command("/bin/sh", "-c", `printf %s "$KUBECONFIG"`)
	if err := PreserveKubeconfig(cmd); err != nil {
		t.Fatal(err)
	}
	got, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "relative") + string(os.PathListSeparator) + abs
	if string(got) != want {
		t.Fatalf("KUBECONFIG = %q, want %q", got, want)
	}
}
