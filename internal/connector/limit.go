// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// closeLimit is how long the close of a limited connection may take.
const closeLimit = 5 * time.Second

// removalGrace is how long the close waits for a CleanupNode that runs beside the rest.
const removalGrace = 3 * time.Second

// Limit wraps a connection whose node may stop to answer. An operation ends when
// ctx is done and after d, and does not wait for the node then. After an
// operation that had no answer in time, all others fail at once.
//
// What was left behind ends with Close, at the latest. So this is for a run that
// only reads: nobody knows how far a write came.
//
// CleanupNode and Close run beside an operation that was left behind, so conn must
// allow that. An SSHConnector does: each command has a session of its own.
func Limit(ctx context.Context, conn Connector, d time.Duration) Connector {
	return &limitedConn{conn: conn, ctx: ctx, limit: d, state: &limitState{}}
}

// AsOne is conn for one call that needs several operations: together they have the limit that
// each of them has over conn, counted from now. When it is over, CleanupNode does not hold up
// the caller: it runs on beside the others, and Close gives it some seconds more. A connection that is
// none of Limit is returned as it is.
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

// Limited runs open, which makes a connection, as Limit does its operations. A
// connection that comes too late is closed.
func Limited(ctx context.Context, d time.Duration, open func() (Connector, error)) (Connector, error) {
	return await(ctx, d, open, func(c Connector) {
		if c != nil {
			_ = c.Close()
		}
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
	// removals are the calls of CleanupNode that nobody waits for.
	removals sync.WaitGroup
}

// lost is the operation that had no answer, nil without one.
func (s *limitState) lost() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gone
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
// node did not answer in time, the run ended, a panic, or a command that a preview cannot
// judge. So it says nothing about the node.
func OfReading(err error) bool {
	for _, own := range []error{errNoAnswer, errPanic, ErrNotCompared, context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, own) {
			return true
		}
	}
	return false
}

// await runs f until ctx is done or d is over. late gets a result that comes
// after that; nil when nobody needs it.
func await[T any](ctx context.Context, d time.Duration, f func() (T, error), late func(T)) (T, error) {
	var none T
	if err := ctx.Err(); err != nil {
		return none, err
	}
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		res := result{err: errPanic}
		// Nobody else can stop a panic of this goroutine, and it would end the
		// program for one node.
		defer func() {
			if p := recover(); p != nil {
				res = result{err: fmt.Errorf("%w: %v", errPanic, p)}
			}
			done <- res
		}()
		v, err := f()
		res = result{v, err}
	}()
	timer := time.NewTimer(d)
	defer timer.Stop()
	var err error
	select {
	case res := <-done:
		return res.value, res.err
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		err = fmt.Errorf("%w within %s", errNoAnswer, d)
	}
	if late != nil {
		go func() {
			if res := <-done; res.err == nil {
				late(res.value)
			}
		}()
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
func limited[T any](c *limitedConn, f func() (T, error)) (T, error) {
	if err := c.over(); err != nil {
		var none T
		return none, err
	}
	res, err := await(c.ctx, c.left(), f, nil)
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
	return c.do(func() error { return c.conn.CopyFile(src, dest, mode) })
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

// CleanupNode goes on after ctx is done, for as long as the connection gives it.
func (c *limitedConn) CleanupNode(cmd string) error {
	run := func(d time.Duration) error {
		_, err := await(context.WithoutCancel(c.ctx), d, func() (struct{}, error) { return struct{}{}, CleanupNode(c.conn, cmd) }, nil)
		return err
	}
	if c.end.IsZero() {
		return run(c.limit)
	}
	if err := c.state.lost(); err != nil {
		c.state.removals.Go(func() { _ = run(c.limit) })
		return err
	}
	return run(c.left())
}

// Close closes the connection, and does not wait longer than closeLimit for it. Before that a
// removal that still runs has removalGrace.
func (c *limitedConn) Close() error {
	_, _ = await(context.WithoutCancel(c.ctx), removalGrace, func() (struct{}, error) { c.state.removals.Wait(); return struct{}{}, nil }, nil)
	_, err := await(context.WithoutCancel(c.ctx), closeLimit, func() (struct{}, error) { return struct{}{}, c.conn.Close() }, nil)
	return err
}
