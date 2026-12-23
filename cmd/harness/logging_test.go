package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewLoggerToMirrorsHarnessMessages(t *testing.T) {
	var terminal, runLog bytes.Buffer
	output := &runLogWriter{file: logBuffer{&runLog}, terminal: &terminal}
	logger := newLoggerTo(false, output, "run")
	logger.Info("message", "component", "test")

	if !bytes.Equal(terminal.Bytes(), runLog.Bytes()) {
		t.Fatalf("terminal and run.log differ: terminal=%q run.log=%q", terminal.String(), runLog.String())
	}
	for _, field := range []string{"level=INFO", "source=logging_test.go:", "logger=harness.run", "msg=message", "component=test"} {
		if !strings.Contains(runLog.String(), field) {
			t.Errorf("log line missing %q: %s", field, runLog.String())
		}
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

func TestRunLogReportsFileErrorAndStillWritesToTerminal(t *testing.T) {
	var terminal bytes.Buffer
	writeErr := errors.New("log file write failed")
	output := &runLogWriter{file: failedLogWriter{writeErr}, terminal: &terminal}
	newLoggerTo(false, output, "run").Error("catalog missing")
	if !strings.Contains(terminal.String(), "catalog missing") {
		t.Fatalf("terminal did not receive the record: %s", terminal.String())
	}
	if err := output.Close(); !errors.Is(err, writeErr) {
		t.Fatalf("Close returned %v, want %v", err, writeErr)
	}
}

type logBuffer struct{ *bytes.Buffer }

func (logBuffer) Close() error { return nil }

type failedLogWriter struct{ err error }

func (w failedLogWriter) Write([]byte) (int, error) { return 0, w.err }
func (failedLogWriter) Close() error                { return nil }
