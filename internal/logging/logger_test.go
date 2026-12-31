package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
)

func TestFromContextFallsBackToDefault(t *testing.T) {
	if got := FromContext(t.Context()).Logger; got != slog.Default() {
		t.Fatal("logger does not use the process default")
	}
}

func TestLevelName(t *testing.T) {
	for _, tc := range []struct {
		level slog.Level
		want  string
	}{{slog.LevelDebug, "debug"}, {slog.LevelInfo, "info"}, {slog.LevelWarn, "warn"}, {slog.LevelError, "error"}} {
		logger := New(slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: tc.level})))
		if got := logger.LevelName(); got != tc.want {
			t.Errorf("level %v: got %q, want %q", tc.level, got, tc.want)
		}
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

func TestStreamCapsLongLinesAndCountsOmittedBytes(t *testing.T) {
	var output bytes.Buffer
	stream := New(slog.New(slog.NewJSONHandler(&output, nil))).Stream("stdout")
	prefix := strings.Repeat("x", maxToolOutputLineBytes)
	for _, chunk := range []string{prefix[:100], prefix[100:] + "overflow", "\r", "\nshort\n" + prefix + "tail"} {
		if n, err := io.WriteString(stream, chunk); n != len(chunk) || err != nil {
			t.Fatalf("Write returned %d, %v for %d bytes", n, err, len(chunk))
		}
	}
	stream.Flush()

	type record struct {
		Output  string `json:"tool_output"`
		Omitted int    `json:"tool_output_omitted_bytes"`
	}
	decoder := json.NewDecoder(&output)
	for _, want := range []record{
		{Output: prefix, Omitted: len("overflow")},
		{Output: "short"},
		{Output: prefix, Omitted: len("tail")},
	} {
		var got record
		if err := decoder.Decode(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("got %d output bytes and %d omitted, want %d and %d", len(got.Output), got.Omitted, len(want.Output), want.Omitted)
		}
	}
	var extra record
	if err := decoder.Decode(&extra); err != io.EOF {
		t.Fatalf("expected end of log, got %v", err)
	}
}

func TestStreamLogsToolOutputAtInfo(t *testing.T) {
	for _, tc := range []struct {
		level slog.Level
		want  bool
	}{
		{slog.LevelDebug, true}, {slog.LevelInfo, true},
		{slog.LevelWarn, false}, {slog.LevelError, false},
	} {
		t.Run(tc.level.String(), func(t *testing.T) {
			var out bytes.Buffer
			stream := New(slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: tc.level}))).Stream("stderr")
			_, _ = io.WriteString(stream, "level=error msg=problem\n")
			stream.Flush()
			if got := strings.Contains(out.String(), "level=INFO"); got != tc.want {
				t.Fatalf("tool record present = %v, want %v: %s", got, tc.want, out.String())
			}
		})
	}
}
