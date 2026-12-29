// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

// interruptContexts turns the interrupts of a long command into two contexts:
//
//   - the first interrupt (Ctrl-C, SIGTERM) ends gentle: the command finishes
//     the step in progress, a node being restarted, and does not start the
//     next one;
//   - the second ends abort: what is in progress is cut at once, the
//     connections are closed.
//
// stop releases the signal handling and must be called when the command is
// done. sig delivers the signals (signal.Notify in production, a channel in
// the tests).
func interruptContexts(parent context.Context, sig <-chan os.Signal, stderr io.Writer) (gentle, abort context.Context, stop func()) {
	gentle, endGentle := context.WithCancel(parent)
	abort, endAbort := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		select {
		case <-sig:
		case <-done:
			return
		}
		fmt.Fprintln(stderr, "Interrupted: finishing the step in progress, then stopping. Press Ctrl-C again to abort at once.")
		endGentle()
		select {
		case <-sig:
			fmt.Fprintln(stderr, "Aborting.")
			endAbort()
		case <-done:
		}
	}()
	return gentle, abort, func() {
		close(done)
		endGentle()
		endAbort()
	}
}

// interruptReading gives a command that only reads the context that the first interrupt
// ends: no step is worth finishing. The second interrupt ends the process, as if nobody
// handled it. When stop returns, nothing is written to stderr anymore.
//
// The end of the terminal (SIGHUP) is an interrupt too, but not under nohup. Nobody reads
// a message then, and a write to a closed pipe would end the process before its cleanup.
// The shell and the kernel can both send this signal, and the end of a session of systemd
// sends it after SIGTERM, so it is ignored after the first interrupt.
func interruptReading(parent context.Context, stderr io.Writer) (ctx context.Context, stop func()) {
	var hangup []os.Signal
	if !signal.Ignored(syscall.SIGHUP) {
		hangup = append(hangup, syscall.SIGHUP)
	}
	sig, release := notifyInterrupts(hangup...)
	ctx, cancel := context.WithCancel(parent)
	done, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		select {
		case s := <-sig:
			signal.Ignore(syscall.SIGHUP)
			release()
			if s != syscall.SIGHUP {
				fmt.Fprintln(stderr, "Interrupted: the command ends, and prints what was done until now. Press Ctrl-C again to end at once.")
			}
			cancel()
		case <-done:
		}
	}()
	return ctx, func() {
		close(done)
		<-ended
		release()
		cancel()
	}
}

// notifyInterrupts returns a channel of the interrupts of the process, and of more
// signals, and the function that stops the delivery. It is a variable for the tests.
var notifyInterrupts = func(more ...os.Signal) (<-chan os.Signal, func()) {
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, append([]os.Signal{os.Interrupt, syscall.SIGTERM}, more...)...)
	return ch, func() { signal.Stop(ch) }
}
