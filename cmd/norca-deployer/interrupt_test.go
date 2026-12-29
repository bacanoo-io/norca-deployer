// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func waitDone(t *testing.T, ctx context.Context, what string) {
	t.Helper()
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("%s was not cancelled", what)
	}
}

func stillRunning(t *testing.T, ctx context.Context, what string) {
	t.Helper()
	select {
	case <-ctx.Done():
		t.Fatalf("%s was cancelled too early", what)
	case <-time.After(50 * time.Millisecond):
	}
}

// The first interrupt ends the gentle context only; the second ends the abort
// context too.
func TestInterruptContexts(t *testing.T) {
	sig := make(chan os.Signal, 2)
	var stderr bytes.Buffer
	gentle, abort, stop := interruptContexts(t.Context(), sig, &stderr)
	defer stop()

	stillRunning(t, gentle, "gentle")
	sig <- os.Interrupt
	waitDone(t, gentle, "gentle")
	stillRunning(t, abort, "abort")

	sig <- os.Interrupt
	waitDone(t, abort, "abort")

	out := stderr.String()
	if !strings.Contains(out, "finishing the step in progress") || !strings.Contains(out, "Aborting.") {
		t.Fatalf("stderr = %q", out)
	}
}

// stop releases the goroutine and the contexts when the command is done
// without an interrupt.
func TestInterruptContextsStop(t *testing.T) {
	var stderr bytes.Buffer
	gentle, abort, stop := interruptContexts(t.Context(), make(chan os.Signal), &stderr)
	stop()
	waitDone(t, gentle, "gentle")
	waitDone(t, abort, "abort")
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want nothing without an interrupt", stderr.String())
	}
}

func TestExitCodeOfAnInterruptedCommand(t *testing.T) {
	interrupted := fmt.Errorf("deployment failed: %w", fmt.Errorf("interrupted before the restart: %w", context.Canceled))
	for name, tt := range map[string]struct {
		err  error
		want int
	}{
		"interrupted": {interrupted, exitInterrupted},
		"usage":       {usageError{errors.New("bad flag")}, exitUsage},
		"failure":     {errors.New("boom"), exitError},
	} {
		if got := exitCode(tt.err); got != tt.want {
			t.Errorf("%s: exit code = %d, want %d", name, got, tt.want)
		}
	}
}

// The first interrupt of a command that reads ends its context, and gives the signals back
// to the process before that, so that the second one ends the process.
func TestInterruptReading(t *testing.T) {
	released := 0
	sig := fakeInterrupts(t, func(...os.Signal) {}, func() { released++ })

	var stderr bytes.Buffer
	ctx, stop := interruptReading(t.Context(), &stderr)
	stillRunning(t, ctx, "the reading")
	sig <- os.Interrupt
	waitDone(t, ctx, "the reading")
	if released != 1 {
		t.Errorf("the signals were given back %d times", released)
	}
	// The end of a session of systemd sends SIGHUP directly after SIGTERM.
	if !signal.Ignored(syscall.SIGHUP) {
		t.Error("the end of the terminal ends the process before its cleanup")
	}
	stop()
	// Not more than what is true: a node that was not done has no result.
	if stderr.String() != "Interrupted: the command ends, and prints what was done until now. Press Ctrl-C again to end at once.\n" {
		t.Errorf("stderr = %q", stderr.String())
	}

	stderr.Reset()
	ctx, stop = interruptReading(t.Context(), &stderr)
	stop()
	waitDone(t, ctx, "the reading that is done")
	if released != 3 || stderr.Len() > 0 {
		t.Errorf("given back %d times, stderr = %q", released, stderr.String())
	}
}

// The end of the terminal ends a command that reads too. It says nothing then, as nobody
// reads it, and a write to a closed pipe ends the process before it has cleaned up. The
// shell and the kernel can both send the signal, so a second one is ignored.
func TestInterruptReading_Hangup(t *testing.T) {
	var asked []os.Signal
	sig := fakeInterrupts(t, func(more ...os.Signal) { asked = more }, func() {
		if !signal.Ignored(syscall.SIGHUP) {
			t.Error("a second signal ends the process")
		}
	})
	var stderr bytes.Buffer
	ctx, stop := interruptReading(t.Context(), &stderr)
	defer stop()
	if !slices.Equal(asked, []os.Signal{syscall.SIGHUP}) {
		t.Errorf("asked for %v", asked)
	}
	sig <- syscall.SIGHUP
	waitDone(t, ctx, "the reading")
	if stderr.Len() > 0 {
		t.Errorf("stderr = %q", stderr.String())
	}
}

// fakeInterrupts replaces the signals of the process by the returned channel until the end
// of the test. The command calls asked with the signals that it wants more, and released
// when it gives them back. An interrupt makes the process ignore SIGHUP, which the next
// test must not find.
func fakeInterrupts(t *testing.T, asked func(more ...os.Signal), released func()) chan os.Signal {
	t.Helper()
	sig := make(chan os.Signal, 2)
	old := notifyInterrupts
	t.Cleanup(func() { notifyInterrupts = old; takeHangup() })
	notifyInterrupts = func(more ...os.Signal) (<-chan os.Signal, func()) {
		asked(more...)
		return sig, released
	}
	return sig
}

// takeHangup makes the process take SIGHUP again after signal.Ignore. signal.Reset is not
// enough: signal.Ignored says true after it, until somebody asks for the signal.
func takeHangup() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	signal.Stop(ch)
}
