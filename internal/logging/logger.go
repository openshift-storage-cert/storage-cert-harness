// Package logging carries named loggers through context.
package logging

import (
	"context"
	"io"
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

func (l Logger) Stream(stream string) io.Writer {
	return streamWriter{logger: l.WithValues("stream", stream)}
}

type streamWriter struct {
	logger Logger
}

func (w streamWriter) Write(p []byte) (int, error) {
	w.logger.Info("tool output", "output", string(p))
	return len(p), nil
}
