package kubeburnerocp

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/logging"
)

func TestBuildRunCmdPropagatesLogLevel(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "kube-burner-ocp"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	for _, tc := range []struct {
		level slog.Level
		want  string
	}{
		{slog.LevelDebug, "debug"}, {slog.LevelInfo, "info"}, {slog.LevelWarn, "warn"}, {slog.LevelError, "error"},
	} {
		log := logging.New(slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: tc.level})))
		ctx := logging.NewContext(t.Context(), log)
		cmd, err := buildRunCmd(ctx, []string{"virt-parallel"}, dir, "test")
		if err != nil {
			t.Fatal(err)
		}
		idx := slices.Index(cmd.Args, "--log-level")
		if idx < 0 || idx+1 >= len(cmd.Args) || cmd.Args[idx+1] != tc.want {
			t.Errorf("level %v: got args %v, want %s", tc.level, cmd.Args, tc.want)
		}
	}
}
