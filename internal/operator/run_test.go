// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

// Settings that can't work are refused before anything starts.
func TestRun_RefusesSettings(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "no workers", args: []string{"-workers", "0"}, want: "-workers"},
		{name: "no resync", args: []string{"-resync", "0s"}, want: "-resync"},
		{name: "empty namespace", args: []string{"-namespace", ""}, want: "-namespace"},
		{name: "empty workbook namespace", args: []string{"-workbook-namespace", ""}, want: "-workbook-namespace"},
		{name: "log level", args: []string{"-log-level", "loud"}, want: "log level"},
		{name: "argument", args: []string{"extra"}, want: "no arguments"},
		// The region is the local agent's: no flag points the operator at
		// another one (design 6b, point 4). -workers 0 keeps a Run that
		// took the flag from starting.
		{name: "region", args: []string{"-region", "eu-1", "-workers", "0"}, want: "-region"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := Run(t.Context(), tc.args, "test")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Run(%q) = %v, want an error naming %s", tc.args, err, tc.want)
			}
		})
	}
}

// syncBuffer is a buffer the log handler and the test share.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// The entries of the runs go to the log of the program, each once, the
// failures as warnings.
func TestForwardLog(t *testing.T) {
	t.Parallel()

	ring := gitops.NewRingLogger(10)
	out := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(out, nil))

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)
		forwardLog(ctx, ring, logger, 5*time.Millisecond)
	}()

	ring.Log(gitops.LogEntry{BindingName: "team-a.web", Trigger: "poll", Phase: "SUCCESS", Details: "applied", CommitSHA: "c1"})
	waitFor(t, "the first entry", func() bool { return strings.Contains(out.String(), "applied") })

	ring.Log(gitops.LogEntry{BindingName: "team-a.web", Trigger: "manual", Phase: "FAILED", Details: "The run failed", Error: "the plan failed"})
	waitFor(t, "the second entry", func() bool { return strings.Contains(out.String(), "the plan failed") })

	cancel()
	<-done

	text := out.String()
	if strings.Count(text, "applied") != 1 || !strings.Contains(text, "binding=team-a.web") || !strings.Contains(text, "commit=c1") {
		t.Errorf("log:\n%s", text)
	}

	if !strings.Contains(text, "level=WARN") || !strings.Contains(text, `error="the plan failed"`) {
		t.Errorf("the failure is no warning:\n%s", text)
	}
}
