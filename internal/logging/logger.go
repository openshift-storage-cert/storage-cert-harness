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

var discard = New(slog.New(slog.DiscardHandler))

func NewContext(ctx context.Context, logger Logger) context.Context {
	return context.WithValue(ctx, contextKey{}, logger)
}

func FromContext(ctx context.Context, fallback *slog.Logger) Logger {
	if logger, ok := ctx.Value(contextKey{}).(Logger); ok {
		return logger
	}
	if fallback != nil {
		return New(fallback)
	}
	return discard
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
