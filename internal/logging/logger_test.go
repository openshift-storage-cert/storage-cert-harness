package logging

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

func TestFromContextFallsBackToDefault(t *testing.T) {
	if got := FromContext(t.Context()).Logger; got != slog.Default() {
		t.Fatal("logger does not use the process default")
	}
}

func TestContextLoggerInheritsNameAndFields(t *testing.T) {
	var output bytes.Buffer
	root := New(slog.New(slog.NewTextHandler(&output, nil))).WithName("harness").WithName("run").WithValues("run_id", "run-1")
	ctx := NewContext(t.Context(), root)

	tool := FromContext(ctx).WithName("example").WithValues("tr", "EX-001", "variant", "small")
	run := NewContext(ctx, tool.WithName("run"))
	payload := []byte("first line\nsecond line\n")
	if n, err := FromContext(run).Stream("stderr").Write(payload); n != len(payload) || err != nil {
		t.Fatalf("Write returned %d, %v", n, err)
	}
	FromContext(context.WithoutCancel(NewContext(ctx, tool.WithName("teardown")))).Info("cleaning up")
	FromContext(ctx).Info("run finished")

	lines := strings.Split(strings.TrimSuffix(output.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected one record per event: %s", output.String())
	}
	for _, field := range []string{"logger=harness.run.example.run ", "run_id=run-1 ", "tr=EX-001 ", "variant=small ", "stream=stderr ", `output="first line\nsecond line\n"`} {
		if !strings.Contains(lines[0]+" ", field) {
			t.Errorf("stream record missing %q: %s", field, lines[0])
		}
	}
	if strings.Count(lines[0], " logger=") != 1 || !strings.Contains(lines[1], " logger=harness.run.example.teardown") || !strings.HasSuffix(lines[2], " run_id=run-1") || !strings.Contains(lines[2], " logger=harness.run ") {
		t.Fatalf("logger scopes crossed: %s", output.String())
	}
}
