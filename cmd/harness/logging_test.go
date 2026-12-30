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
	logger := newLoggerTo(false, "run", &runLog, &terminal)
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
	if strings.Contains(toolRecord, ` msg=""`) || !strings.Contains(toolRecord, `tool_output="level=info msg=\"job started\""`) {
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
	newLoggerTo(false, "run", failedLogWriter{writeErr}, &terminal).Error("catalog missing")
	if !strings.Contains(terminal.String(), "catalog missing") {
		t.Fatalf("terminal did not receive the record: %s", terminal.String())
	}
}

type failedLogWriter struct{ err error }

func (w failedLogWriter) Write([]byte) (int, error) { return 0, w.err }
