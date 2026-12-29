// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package main

import (
	"bytes"
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"
)

// With real signals: the first SIGHUP ends the reading and the second one does nothing.
// Under nohup, which ignores the signal, the command goes on.
func TestInterruptReading_RealHangup(t *testing.T) {
	t.Cleanup(func() { signal.Reset(syscall.SIGHUP) })
	hangUp := func() {
		t.Helper()
		if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
	}
	var stderr bytes.Buffer
	signal.Ignore(syscall.SIGHUP)
	ctx, stop := interruptReading(t.Context(), &stderr)
	hangUp()
	select {
	case <-ctx.Done():
		t.Error("the reading ended under nohup")
	case <-time.After(200 * time.Millisecond):
	}
	stop()

	signal.Reset(syscall.SIGHUP)
	ctx, stop = interruptReading(t.Context(), &stderr)
	defer stop()
	hangUp()
	waitDone(t, ctx, "the reading")
	hangUp()
	time.Sleep(100 * time.Millisecond)
	if stderr.Len() > 0 {
		t.Errorf("stderr = %q", stderr.String())
	}
}
