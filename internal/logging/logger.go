// Package logging carries named loggers through context.
package logging

import (
	"bytes"
	"context"
	"log/slog"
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
	l.Logger = l.base.With("logger", name)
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

type streamWriter struct {
	logger  Logger
	pending []byte
}

func (w *streamWriter) Write(p []byte) (int, error) {
	written := len(p)
	for {
		end := bytes.IndexByte(p, '\n')
		if end < 0 {
			w.pending = append(w.pending, p...)
			return written, nil
		}
		w.pending = append(w.pending, p[:end]...)
		w.logger.Info("", "tool_output", string(bytes.TrimSuffix(w.pending, []byte{'\r'})))
		w.pending = w.pending[:0]
		p = p[end+1:]
	}
}

// Flush logs any final text after the subprocess exits.
func (w *streamWriter) Flush() {
	if len(w.pending) > 0 {
		w.logger.Info("", "tool_output", string(w.pending))
		w.pending = w.pending[:0]
	}
}
