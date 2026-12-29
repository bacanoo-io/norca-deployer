// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"io"
	"os"
	"sync"
)

// out is where the runner and the parts of a node that it runs say what they
// do: Runner.Out, or the standard output. A run that only reads keeps the
// warnings and drops the rest (reading.Write). The standard output is looked up for
// each line, and the nodes, which run in parallel, share one lock for a writer
// that the caller gave.
func (r *Runner) out() io.Writer {
	if r.reading != nil {
		return r.reading
	}
	if r.Out == nil {
		return os.Stdout
	}
	return &lockedWriter{mu: &r.outMu, w: r.Out}
}

// printf writes to out. A write is a whole line or more.
func (r *Runner) printf(format string, args ...any) {
	fmt.Fprintf(r.out(), format, args...)
}

// lockedWriter is a writer for several goroutines.
type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
