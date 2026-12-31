package main

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewLoggerToMirrorsHarnessMessages(t *testing.T) {
	var terminal, runLog bytes.Buffer
	logger := newLoggerTo(slog.LevelDebug, "run", &runLog, &terminal)
	logger.Info("message", "component", "test")
	if _, err := logger.Stream("stdout").Write([]byte("level=info msg=\"job started\"\n")); err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(terminal.Bytes(), runLog.Bytes()) {
		t.Fatalf("terminal and run.log differ: terminal=%q run.log=%q", terminal.String(), runLog.String())
	}
	for _, field := range []string{"level=INFO", "source=logging_test.go:", "logger=harness.run", "msg=message", "component=test"} {
		if !strings.Contains(runLog.String(), field) {
			t.Errorf("log line missing %q: %s", field, runLog.String())
		}
	}
	_, toolRecord, _ := strings.Cut(runLog.String(), "\n")
	if strings.Contains(toolRecord, ` msg=""`) || !strings.Contains(toolRecord, "level=INFO ") || !strings.Contains(toolRecord, `tool_output="level=info msg=\"job started\""`) {
		t.Fatalf("unexpected tool record: %s", toolRecord)
	}
}

func TestRunLogSavesErrorWhenTerminalWriteFails(t *testing.T) {
	cmd := newRootCmd()
	dir := t.TempDir()
	cmd.SetErr(failedLogWriter{errors.New("terminal write failed")})
	cmd.SetArgs([]string{"run", "--output", dir, "--catalog", filepath.Join(dir, "missing.json")})
	if err := cmd.Execute(); err == nil {
		t.Fatal("run succeeded with a missing catalog")
	}
	data, err := os.ReadFile(filepath.Join(dir, "run.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("level=ERROR")) || !bytes.Contains(data, []byte("missing.json")) {
		t.Fatalf("run.log did not save the run error: %s", data)
	}
}

func TestLoggerWritesToTerminalWhenFileWriteFails(t *testing.T) {
	var terminal bytes.Buffer
	writeErr := errors.New("log file write failed")
	newLoggerTo(slog.LevelInfo, "run", failedLogWriter{writeErr}, &terminal).Error("catalog missing")
	if !strings.Contains(terminal.String(), "catalog missing") {
		t.Fatalf("terminal did not receive the record: %s", terminal.String())
	}
}

type failedLogWriter struct{ err error }

func (w failedLogWriter) Write([]byte) (int, error) { return 0, w.err }

func TestRunLogLevels(t *testing.T) {
	fixture := filepath.Join("..", "..", "examples", "checkup-smoke")
	const fakeCredential = "synthetic-log-test-value"
	const backendConfig = `schema_version: "1"
backends:
  - name: example
    storage_class: example
    secrets:
      password:
        inline: ` + fakeCredential + "\n"
	backends := filepath.Join(t.TempDir(), "backends.yaml")
	if err := os.WriteFile(backends, []byte(backendConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		flags []string
		info  bool
		debug bool
		warn  bool
	}{
		{name: "default", info: true, warn: true},
		{name: "debug", flags: []string{"--log-level", "debug"}, info: true, debug: true, warn: true},
		{name: "verbose", flags: []string{"-v"}, info: true, debug: true, warn: true},
		{name: "explicit info", flags: []string{"--log-level", "info", "-v"}, info: true, warn: true},
		{name: "warn", flags: []string{"--log-level", "warn"}, warn: true},
		{name: "error", flags: []string{"--log-level", "error"}},
		{name: "invalid falls back to info", flags: []string{"--log-level", "trace", "-v"}, info: true, warn: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cmd := newRootCmd()
			var stderr bytes.Buffer
			cmd.SetErr(&stderr)
			args := []string{
				"run", "--catalog", filepath.Join(fixture, "catalog.json"),
				"--thresholds", filepath.Join(fixture, "thresholds.json"),
				"--plan", filepath.Join(fixture, "checkup-csi-smoke.yaml"),
				"--backend", "example", "--backends", backends,
				"--workdir", filepath.Join(dir, "work"),
				"--skip-env", "--no-attestations", "--output", dir,
			}
			cmd.SetArgs(append(args, tc.flags...))
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			saved, err := os.ReadFile(filepath.Join(dir, runLogName))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(saved, stderr.Bytes()) {
				t.Fatal("saved log differs from stderr")
			}
			if bytes.Contains(saved, []byte(fakeCredential)) {
				t.Fatal("resolved credential was logged")
			}
			if bytes.Contains(saved, []byte(`level=INFO`)) != tc.info ||
				bytes.Contains(saved, []byte(`level=DEBUG`)) != tc.debug ||
				bytes.Contains(saved, []byte(`level=WARN`)) != tc.warn {
				t.Fatalf("unexpected levels in output:\n%s", saved)
			}
		})
	}
}

func TestInvalidLogLevelWarning(t *testing.T) {
	for _, name := range []string{"run", "preflight"} {
		t.Run(name, func(t *testing.T) {
			cmd := newRootCmd()
			var stderr bytes.Buffer
			cmd.SetErr(&stderr)
			cmd.SetArgs([]string{name, "--catalog", "unused.json", "--log-level", "trace", "-v"})
			if err := cmd.Execute(); err == nil || strings.Contains(err.Error(), "log-level") {
				t.Fatalf("expected catalog error after falling back, got %v", err)
			}
			if !strings.Contains(stderr.String(), `msg="invalid log level; using info"`) || !strings.Contains(stderr.String(), "log_level=trace") {
				t.Fatalf("missing fallback warning: %s", stderr.String())
			}
		})
	}
}
