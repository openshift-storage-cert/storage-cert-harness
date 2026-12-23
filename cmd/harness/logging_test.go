package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestNewLoggerToMirrorsHarnessMessages(t *testing.T) {
	var terminal, runLog bytes.Buffer
	logger := newLoggerTo(false, &terminal, &runLog, "run")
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
