package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/config"
	"github.com/spf13/cobra"
)

func TestUnknownCleanupSettingWarnsAndUsesDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.yaml")
	plan := "schema_version: '1'\nname: example\nselect:\n  all: true\ncleanup:\n  on_timout: stop\n"
	if err := os.WriteFile(path, []byte(plan), 0600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	var cfg config.Config
	var backend string
	if _, err := configureExecution(&cobra.Command{}, &cfg, path, "", &backend, false, logger); err != nil {
		t.Fatal(err)
	}
	if cfg.Cleanup.OnTimeout != "" || cfg.Cleanup.WaitTimeout() != 30*time.Minute {
		t.Fatalf("unexpected cleanup policy: %+v", cfg.Cleanup)
	}
	if !strings.Contains(logs.String(), "unknown cleanup setting ignored") || !strings.Contains(logs.String(), "on_timout") {
		t.Fatalf("missing warning: %s", logs.String())
	}
}
