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

// Limit wraps a connection whose node may stop to answer. An operation ends when
// ctx is done and after d, and does not wait for the node then. After an
// operation that had no answer in time, all others fail at once.
//
// What was left behind ends with Close, at the latest. So this is for a run that
// only reads: nobody knows how far a write came.
func Limit(ctx context.Context, conn Connector, d time.Duration) Connector {
	return &limitedConn{conn: conn, ctx: ctx, limit: d}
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

	mu   sync.Mutex
	gone error // the operation that had no answer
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
		v, err := f()
		done <- result{v, err}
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

// limited runs an operation of c.
func limited[T any](c *limitedConn, f func() (T, error)) (T, error) {
	c.mu.Lock()
	gone := c.gone
	c.mu.Unlock()
	if gone != nil {
		var none T
		return none, gone
	}
	res, err := await(c.ctx, c.limit, f, nil)
	if errors.Is(err, errNoAnswer) {
		c.mu.Lock()
		c.gone = err
		c.mu.Unlock()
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

func (c *limitedConn) SetEscalation(esc Escalation) error {
	return c.do(func() error { return SetEscalation(c.conn, esc) })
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
	_, err := await(context.WithoutCancel(c.ctx), c.limit, func() (struct{}, error) { return struct{}{}, CleanupNode(c.conn, cmd) }, nil)
	return err
}

// Close closes the connection, and does not wait longer than closeLimit for it.
func (c *limitedConn) Close() error {
	_, err := await(context.WithoutCancel(c.ctx), closeLimit, func() (struct{}, error) { return struct{}{}, c.conn.Close() }, nil)
	return err
}
