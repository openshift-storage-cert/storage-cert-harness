package core

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"
)

func TestToolOutputInheritsExecutionFields(t *testing.T) {
	var log bytes.Buffer
	rc := &RunCtx{Logger: slog.New(slog.NewJSONHandler(&log, nil)).With("run_id", "run-1")}
	stage := rc.WithToolLog("example", []TestRequirement{{ID: "EX-001", Variant: "small"}}).
		WithLogAttrs("stage", "run")
	if stage.CheckResults() != rc.CheckResults() {
		t.Fatal("child scope has its own preflight cache")
	}
	output := []byte("first line\nsecond line\n")
	if n, err := stage.ToolOutput("stderr").Write(output); n != len(output) || err != nil {
		t.Fatalf("Write returned %d, %v", n, err)
	}
	var fields map[string]string
	if err := json.Unmarshal(log.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"run_id": "run-1", "tool": "example", "tr": "EX-001", "variant": "small",
		"stage": "run", "stream": "stderr", "output": string(output),
	} {
		if fields[key] != want {
			t.Errorf("%s = %q, want %q", key, fields[key], want)
		}
	}
}

// Each execution needs a results directory no other execution can reach: two
// TRs in one run, two variants of one TR, and a --retry-failed attempt and the
// attempt it replaces must all land somewhere different. The retry case is why
// the run id is in the path — a resumed run reuses --workdir, so without it the
// retry would share a directory with the failed attempt it is meant to supersede.
func TestExecutionDirSeparatesEveryExecution(t *testing.T) {
	first := &RunCtx{WorkDir: "/w", RunID: "20261018-060401"}
	retry := &RunCtx{WorkDir: "/w", RunID: "20261018-143000"}

	seen := map[string]string{}
	for _, tc := range []struct{ what, got string }{
		{"TR-VIRT-013", first.ExecutionDir("virtbench", "TR-VIRT-013", "")},
		{"TR-VIRT-018", first.ExecutionDir("virtbench", "TR-VIRT-018", "")},
		{"TR-VIRT-018 variant small", first.ExecutionDir("virtbench", "TR-VIRT-018", "small")},
		{"TR-VIRT-018 variant large", first.ExecutionDir("virtbench", "TR-VIRT-018", "large")},
		{"TR-VIRT-018 retried", retry.ExecutionDir("virtbench", "TR-VIRT-018", "")},
	} {
		if prev, dup := seen[tc.got]; dup {
			t.Errorf("%s and %s share a results dir %s", prev, tc.what, tc.got)
		}
		seen[tc.got] = tc.what
	}

	if got, want := first.ExecutionDir("virtbench", "TR-VIRT-018", ""), "/w/virtbench/TR-VIRT-018/20261018-060401"; got != want {
		t.Errorf("ExecutionDir = %q, want %q", got, want)
	}
	if got, want := first.ExecutionDir("virtbench", "TR-VIRT-018", "small"), "/w/virtbench/TR-VIRT-018.small/20261018-060401"; got != want {
		t.Errorf("variant ExecutionDir = %q, want %q", got, want)
	}
}
