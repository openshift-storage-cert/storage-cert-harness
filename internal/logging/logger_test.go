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
	stream := FromContext(run).Stream("stderr")
	for _, chunk := range []string{"first line\r\nlevel=warn msg=\"sec", "ond line\"\nfinal line"} {
		if n, err := stream.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatalf("Write returned %d, %v", n, err)
		}
	}
	if got := strings.Count(output.String(), "\n"); got != 2 {
		t.Fatalf("expected two records before Flush, got %d: %s", got, output.String())
	}
	stream.Flush()
	stream.Flush()
	FromContext(context.WithoutCancel(NewContext(ctx, tool.WithName("teardown")))).Info("cleaning up")
	FromContext(ctx).Info("run finished")

	lines := strings.Split(strings.TrimSuffix(output.String(), "\n"), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected one record per event: %s", output.String())
	}
	for i, message := range []string{`tool_output="first line"`, `tool_output="level=warn msg=\"second line\""`, `tool_output="final line"`} {
		for _, field := range []string{message, "logger=harness.run.example.run ", "run_id=run-1 ", "tr=EX-001 ", "variant=small ", "stream=stderr "} {
			if !strings.Contains(lines[i]+" ", field) {
				t.Errorf("stream record missing %q: %s", field, lines[i])
			}
		}
		if strings.Count(lines[i], " logger=") != 1 {
			t.Errorf("stream record has more than one logger name: %s", lines[i])
		}
	}
	if !strings.Contains(lines[3], " logger=harness.run.example.teardown") || !strings.HasSuffix(lines[4], " run_id=run-1") || !strings.Contains(lines[4], " logger=harness.run ") {
		t.Fatalf("logger scopes crossed: %s", output.String())
	}
}
