// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"time"
)

// Cleaner is a connector whose context ends its commands (an abort), and that
// can still run a short one that takes back what was begun.
type Cleaner interface {
	// CleanupNode runs cmd as ExecuteCommand does, but it goes on for
	// abortGrace after the context is done. It runs over a preview too, so its
	// name is one that a test can find (TestNoUnmarkedCommand).
	CleanupNode(cmd string) error
}

// CleanupNode runs a command that removes what must not stay on the node, such as
// a file with a secret, also after an abort. It holds up the end of the program
// for abortGrace at most. A connector that is no Cleaner runs it as any command.
func CleanupNode(conn Connector, cmd string) error {
	if c, ok := conn.(Cleaner); ok {
		return c.CleanupNode(cmd)
	}
	_, err := conn.ExecuteCommand(cmd)
	return err
}

var (
	_ Cleaner = (*SSHConnector)(nil)
	_ Cleaner = (*LocalConnector)(nil)
)

// CleanupNode implements Cleaner.
func (s *SSHConnector) CleanupNode(cmd string) error {
	return withGrace(s.ctx, func(ctx context.Context) error {
		_, _, err := s.execContext(ctx, cmd, s.become)
		return err
	})
}

// CleanupNode implements Cleaner.
func (l *LocalConnector) CleanupNode(cmd string) error {
	return withGrace(l.ctx, func(ctx context.Context) error {
		_, _, err := l.run(ctx, cmd)
		return err
	})
}

// withGrace runs a function with the graceContext of ctx and does not wait for
// it any longer than that: a node that is gone can hold up even the start of a
// session. What is left of it then ends with the connection.
func withGrace(ctx context.Context, run func(context.Context) error) error {
	own, cancel := graceContext(ctx, abortGrace)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- run(own) }()
	select {
	case err := <-done:
		return err
	case <-own.Done():
		return own.Err()
	}
}

// graceContext is a context that ends the grace after ctx is done, counted from
// now when it is done already.
func graceContext(ctx context.Context, grace time.Duration) (context.Context, context.CancelFunc) {
	own, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		select {
		case <-time.After(grace):
			cancel()
		case <-own.Done():
		}
	})
	return own, func() {
		stop()
		cancel()
	}
}
