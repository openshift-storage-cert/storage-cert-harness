package main

import (
	"errors"
	"io"
)

type runLogWriter struct {
	file     io.WriteCloser
	terminal io.Writer
	fileErr  error
}

func (w *runLogWriter) Write(p []byte) (int, error) {
	n, err := w.file.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	// slog does not return handler write errors to the caller.
	if err != nil && w.fileErr == nil {
		w.fileErr = err
	}
	_, _ = w.terminal.Write(p)
	return n, err
}

func (w *runLogWriter) Close() error {
	return errors.Join(w.fileErr, w.file.Close())
}
