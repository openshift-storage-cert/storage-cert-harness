// Package logging carries named loggers through context.
package logging

import (
	"bytes"
	"context"
	"log/slog"
)

const (
	HarnessName = "harness"

	FieldLogger           = "logger"
	FieldRunID            = "run_id"
	FieldStage            = "stage"
	FieldTool             = "tool"
	FieldIntegration      = "integration"
	FieldTR               = "tr"
	FieldVariant          = "variant"
	FieldTestRequirements = "test_requirements"
	FieldSetup            = "setup"
)

type Logger struct {
	*slog.Logger
	base *slog.Logger
	name string
}

func New(base *slog.Logger) Logger {
	return Logger{Logger: base, base: base}
}

func (l Logger) WithName(name string) Logger {
	if l.name != "" {
		name = l.name + "." + name
	}
	return l.WithRootName(name)
}

// WithRootName replaces the logger name while preserving its fields and output.
func (l Logger) WithRootName(name string) Logger {
	l.name = name
	l.Logger = l.base.With(FieldLogger, name)
	return l
}

func (l Logger) WithValues(values ...any) Logger {
	l.base = l.base.With(values...)
	l.Logger = l.With(values...)
	return l
}

type contextKey struct{}

func NewContext(ctx context.Context, logger Logger) context.Context {
	return context.WithValue(ctx, contextKey{}, logger)
}

func FromContext(ctx context.Context) Logger {
	if logger, ok := ctx.Value(contextKey{}).(Logger); ok {
		return logger
	}
	return New(slog.Default())
}

// Stream logs subprocess lines and requires a final Flush after the process exits.
func (l Logger) Stream(stream string) *streamWriter {
	return &streamWriter{logger: l.WithValues("stream", stream)}
}

// Twice the longest native tool line observed in the live smoke logs.
const maxToolOutputLineBytes = 1014

type streamWriter struct {
	logger  Logger
	pending [maxToolOutputLineBytes]byte
	size    int
	omitted int64
	lastCR  bool
}

func (w *streamWriter) Write(p []byte) (int, error) {
	written := len(p)
	for {
		line, rest, terminated := bytes.Cut(p, []byte{'\n'})
		if len(line) > 0 {
			n := copy(w.pending[w.size:], line)
			w.size += n
			w.omitted += int64(len(line) - n)
			w.lastCR = line[len(line)-1] == '\r'
		}
		if !terminated {
			return written, nil
		}
		if w.lastCR {
			if w.omitted > 0 {
				w.omitted--
			} else {
				w.size--
			}
		}
		w.logLine()
		p = rest
	}
}

// Flush logs any final text after the subprocess exits.
func (w *streamWriter) Flush() {
	if w.size > 0 {
		w.logLine()
	}
}

func (w *streamWriter) logLine() {
	fields := []any{"tool_output", string(w.pending[:w.size])}
	if w.omitted > 0 {
		fields = append(fields, "tool_output_omitted_bytes", w.omitted)
	}
	w.logger.Info("", fields...)
	w.size = 0
	w.omitted = 0
	w.lastCR = false
}
