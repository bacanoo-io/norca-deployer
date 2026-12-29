// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// closeLimit is how long the close of a limited connection may take.
const closeLimit = 5 * time.Second

// removalGrace is how long the close waits for the calls of CleanupNode that still run.
const removalGrace = 3 * time.Second

// Limit wraps a connection whose node may stop to answer. An operation ends when
// ctx is done and after d, and does not wait for the node then. After an
// operation that had no answer in time, all others fail at once.
//
// What was left behind ends with Close, at the latest. So this is for a run that
// only reads: nobody knows how far a write came.
//
// CleanupNode and Close run beside an operation that was left behind, so conn must
// allow that. An SSHConnector does: each command has a session of its own. CleanupNode does not
// hold up the caller then: it runs on beside the others, and Close gives it some seconds more.
// After a copy that was left behind it runs once more, as a copy puts its file in place at its end.
func Limit(ctx context.Context, conn Connector, d time.Duration) Connector {
	return &limitedConn{conn: conn, ctx: ctx, limit: d, state: &limitState{}}
}

// AsOne is conn for one call that needs several operations: together they have the limit that
// each of them has over conn, counted from now. When it is over, no other one starts, as after an
// operation that had no answer. A connection that is none of Limit is returned as it is.
func AsOne(conn Connector) Connector {
	switch c := conn.(type) {
	case *PreviewConn:
		return Preview(AsOne(c.conn))
	case *limitedConn:
		one := *c
		one.end = time.Now().Add(c.limit)
		return &one
	}
	return conn
}

// Limited runs open, which makes a connection, as Limit does its operations. limit starts now,
// and open can let it stand still (SSHOptions.Outer). A connection that comes too late is closed.
func Limited(ctx context.Context, limit *Countdown, open func() (Connector, error)) (Connector, error) {
	over := make(chan struct{})
	limit.start(func() { close(over) })
	defer limit.stop()
	return awaitOver(ctx, over, limit.total, open, func(late <-chan outcome[Connector]) {
		go func() {
			if res := <-late; res.err == nil && res.value != nil {
				_ = res.value.Close()
			}
		}()
	})
}

type limitedConn struct {
	conn  Connector
	ctx   context.Context
	limit time.Duration
	// end is when the limit of all operations together is over, zero when each has its own.
	end   time.Time
	state *limitState
}

// limitState is what the views of one connection share.
type limitState struct {
	mu   sync.Mutex
	gone error // the operation that had no answer
	// copies are those that were left behind. Each channel is closed when its copy ended, and that
	// is after the close at the latest.
	copies []<-chan struct{}
	// removals are the calls of CleanupNode.
	removals sync.WaitGroup
}

// lost is the operation that had no answer, nil without one.
func (s *limitState) lost() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gone
}

// leaveCopy notes a copy that nobody waits for any more.
func (s *limitState) leaveCopy(late <-chan outcome[struct{}]) {
	ended := make(chan struct{})
	go func() {
		<-late
		close(ended)
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.copies = append(s.copies, ended)
}

func (s *limitState) leftCopies() []<-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.copies)
}

var (
	_ Connector    = (*limitedConn)(nil)
	_ StdoutRunner = (*limitedConn)(nil)
	_ Chmoder      = (*limitedConn)(nil)
	_ Escalator    = (*limitedConn)(nil)
	_ Cleaner      = (*limitedConn)(nil)
)

// errNoAnswer says that a node did not answer in time.
var errNoAnswer = errors.New("the node gave no answer")

// errPanic says that the operation of a node panicked.
var errPanic = errors.New("a fault of norca-deployer")

// OfReading says that err comes from a run that only reads, and not from the node: the
// node did not answer in time or too much, the run ended, a panic, or a command that a
// preview cannot judge. So it says nothing about the node.
func OfReading(err error) bool {
	for _, own := range []error{errNoAnswer, errPanic, ErrTooLarge, ErrNotCompared, context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, own) {
			return true
		}
	}
	return false
}

// Silent says that err is that of a node which does not answer: nothing takes the connection, or it
// broke, or an answer did not come in time. An answer that is a fault is none, such as a host key
// that changed or a login that was refused, and so is the end of the run. A fault of the SSH agent
// of this machine, or its silence, says nothing about the node.
func Silent(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if _, ok := errors.AsType[*agentFault](err); ok {
		return false
	}
	// The bastion answered. It says that it cannot reach the node, or that it does not try.
	if open, ok := errors.AsType[*ssh.OpenChannelError](err); ok {
		return open.Reason == ssh.ConnectionFailed
	}
	// Not each net.Error: a file of this machine that is missing is one too (syscall.Errno).
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*ssh.ExitMissingError](err); ok {
		return true
	}
	faults := []error{errNoAnswer, errNodeGone, context.DeadlineExceeded}
	if !errors.Is(err, errNoSFTP) { // a node without the SFTP server ends its session, and answers
		faults = append(faults, io.EOF, io.ErrUnexpectedEOF, net.ErrClosed)
	}
	return slices.ContainsFunc(faults, func(fault error) bool { return errors.Is(err, fault) })
}

// outcome is what an operation gave.
type outcome[T any] struct {
	value T
	err   error
}

// await runs f until ctx is done or d is over. leave gets the channel of an outcome that comes
// after that; nil when nobody needs it.
func await[T any](ctx context.Context, d time.Duration, f func() (T, error), leave func(<-chan outcome[T])) (T, error) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	return awaitOver(ctx, timer.C, d, f, leave)
}

// awaitOver is await with a limit d that is over when over says so.
func awaitOver[T, E any](ctx context.Context, over <-chan E, d time.Duration, f func() (T, error), leave func(<-chan outcome[T])) (T, error) {
	var none T
	if err := ctx.Err(); err != nil {
		return none, err
	}
	done := make(chan outcome[T], 1)
	go func() {
		res := outcome[T]{err: errPanic}
		// Nobody else can stop a panic of this goroutine, and it would end the
		// program for one node.
		defer func() {
			if p := recover(); p != nil {
				res = outcome[T]{err: fmt.Errorf("%w: %v", errPanic, p)}
			}
			done <- res
		}()
		v, err := f()
		res = outcome[T]{v, err}
	}()
	var err error
	select {
	case res := <-done:
		return res.value, res.err
	case <-ctx.Done():
		err = ctx.Err()
	case <-over:
		err = fmt.Errorf("%w within %s", errNoAnswer, d)
	}
	if leave != nil {
		leave(done)
	}
	return none, err
}

// over says why no operation starts any more: an earlier one had no answer, or ctx
// is done.
func (c *limitedConn) over() error {
	if err := c.state.lost(); err != nil {
		return err
	}
	return c.ctx.Err()
}

// left is how long an operation may take from now on.
func (c *limitedConn) left() time.Duration {
	if c.end.IsZero() {
		return c.limit
	}
	return time.Until(c.end)
}

// limited runs an operation of c.
func limited[T any](c *limitedConn, f func() (T, error)) (T, error) { return limitedOr(c, f, nil) }

// limitedOr is limited with a leave as await has it.
func limitedOr[T any](c *limitedConn, f func() (T, error), leave func(<-chan outcome[T])) (T, error) {
	var res T
	if err := c.over(); err != nil {
		return res, err
	}
	err := errNoAnswer
	if left := c.left(); left > 0 {
		res, err = await(c.ctx, left, f, leave)
	}
	if errors.Is(err, errNoAnswer) {
		err = fmt.Errorf("%w within %s", errNoAnswer, c.limit) // of all operations together
		c.state.mu.Lock()
		c.state.gone = err
		c.state.mu.Unlock()
	}
	return res, err
}

func (c *limitedConn) do(f func() error) error {
	_, err := limited(c, func() (struct{}, error) { return struct{}{}, f() })
	return err
}

func (c *limitedConn) ExecuteCommand(cmd string) (string, error) {
	return limited(c, func() (string, error) { return c.conn.ExecuteCommand(cmd) })
}

func (c *limitedConn) ExecuteStdout(cmd string) (string, error) {
	return limited(c, func() (string, error) { return ExecuteStdout(c.conn, cmd) })
}

func (c *limitedConn) ExecuteAsUser(cmd string) (string, error) {
	return limited(c, func() (string, error) { return ExecuteAsUser(c.conn, cmd) })
}

// SetEscalation asks no node, so it runs here and is never left behind. It changes
// the connection without a lock, and so not beside an operation that was.
func (c *limitedConn) SetEscalation(esc Escalation) error {
	if err := c.over(); err != nil {
		return err
	}
	return SetEscalation(c.conn, esc)
}

func (c *limitedConn) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	_, err := limitedOr(c, func() (struct{}, error) { return struct{}{}, c.conn.CopyFile(src, dest, mode) }, c.state.leaveCopy)
	return err
}

func (c *limitedConn) ReadFile(path string) ([]byte, error) {
	return limited(c, func() ([]byte, error) { return c.conn.ReadFile(path) })
}

func (c *limitedConn) FileExists(path string) (bool, error) {
	return limited(c, func() (bool, error) { return c.conn.FileExists(path) })
}

func (c *limitedConn) MkdirAll(dir string, mode os.FileMode) error {
	return c.do(func() error { return c.conn.MkdirAll(dir, mode) })
}

// FileMode is errors.ErrUnsupported for a connection that is no Chmoder, as for a
// node without POSIX modes.
func (c *limitedConn) FileMode(path string) (os.FileMode, error) {
	return limited(c, func() (os.FileMode, error) {
		if m, ok := c.conn.(Chmoder); ok {
			return m.FileMode(path)
		}
		return 0, errors.ErrUnsupported
	})
}

func (c *limitedConn) Chmod(path string, mode os.FileMode) error {
	return c.do(func() error {
		if m, ok := c.conn.(Chmoder); ok {
			return m.Chmod(path, mode)
		}
		return errors.ErrUnsupported
	})
}

// CleanupNode goes on after ctx is done, for as long as the connection gives it. See Limit for
// one after an operation that was left behind.
func (c *limitedConn) CleanupNode(cmd string) error {
	remove := func() error {
		_, err := await(context.WithoutCancel(c.ctx), c.limit, func() (struct{}, error) { return struct{}{}, CleanupNode(c.conn, cmd) }, nil)
		return err
	}
	removed := make(chan error, 1)
	c.state.removals.Go(func() { removed <- remove() })
	// That one does not wait for a copy, as another private file may be there already. So it may
	// come too early for the file of the copy.
	if copies := c.state.leftCopies(); len(copies) > 0 {
		c.state.removals.Go(func() {
			for _, ended := range copies {
				<-ended
			}
			_ = remove()
		})
	}
	if err := c.over(); err != nil {
		return err
	}
	_, err := await(c.ctx, c.left(), func() (struct{}, error) { return struct{}{}, <-removed }, nil)
	return err
}

// Close closes the connection, and does not wait longer than closeLimit for it. Before that the
// removals that still run, or wait for a copy, have removalGrace.
func (c *limitedConn) Close() error {
	_, _ = await(context.WithoutCancel(c.ctx), removalGrace, func() (struct{}, error) { c.state.removals.Wait(); return struct{}{}, nil }, nil)
	_, err := await(context.WithoutCancel(c.ctx), closeLimit, func() (struct{}, error) { return struct{}{}, c.conn.Close() }, nil)
	return err
}
