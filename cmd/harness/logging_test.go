package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"
)

func TestNewLoggerToMirrorsHarnessMessages(t *testing.T) {
	var terminal, runLog bytes.Buffer
	logger := newLoggerTo(false, &terminal, &runLog)
	logger.Info("message", "component", "test")

	if !bytes.Equal(terminal.Bytes(), runLog.Bytes()) {
		t.Fatalf("terminal and run.log differ: terminal=%q run.log=%q", terminal.String(), runLog.String())
	}
	var record struct {
		Message   string       `json:"msg"`
		Component string       `json:"component"`
		Source    *slog.Source `json:"source"`
	}
	if err := json.Unmarshal(runLog.Bytes(), &record); err != nil {
		t.Fatal(err)
	}
	if record.Message != "message" || record.Component != "test" || record.Source == nil || record.Source.Line == 0 {
		t.Fatalf("unexpected log record: %+v", record)
	}
}
