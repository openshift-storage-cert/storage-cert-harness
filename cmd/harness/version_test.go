package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

func TestCollectToolVersionsSkipsUnregisteredExecutables(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "invoked")
	executable := filepath.Join(dir, "unregistered-tool")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\nprintf ran > \"$MARKER\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("MARKER", marker)

	versions := collectToolVersions(context.Background(), []core.TestRequirement{{AutomationTool: "unregistered-tool run"}})
	if len(versions) != 0 {
		t.Fatalf("expected no versions for unregistered tool, got %#v", versions)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("unregistered executable was invoked: stat error %v", err)
	}
}
