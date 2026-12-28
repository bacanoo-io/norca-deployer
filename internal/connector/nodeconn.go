// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// nodeKeepaliveWait is how many intervals a node behind another machine may
// give no sign of life. It is one more than a tunnel gives its bastion
// (keepaliveWait): when the bastion is gone, the tunnel finds it first, and
// the errors do not blame the node.
const nodeKeepaliveWait = keepaliveWait + 1

// abortGrace is how long a connection may be silent after an abort. What the
// node still has to do then (the end of a file, the removal of a temporary
// one) goes on while it answers, but an abort does not wait for a machine
// that is gone.
const abortGrace = 5 * time.Second

// wayConn is a connection to a node through another machine. It differs from
// the one that the dial gave in two ways. Close ends a Read and a Write at
// once: in a tunnel they wait until the bastion has answered the close. And
// it knows when the node was last heard.
type wayConn struct {
	net.Conn // the near end of a pipe, which has deadlines too
	far      net.Conn
	closeFar sync.Once

	start time.Time
	heard atomic.Int64 // the time since start
}

// newWayConn takes over far. Its two goroutines end with Close, or when a
// bastion does not answer that, with the session of the bastion.
func newWayConn(far net.Conn) *wayConn {
	near, inner := net.Pipe()
	c := &wayConn{Conn: near, far: far, start: time.Now()}

	go func() {
		_, _ = io.Copy(inner, heardReader{c})
		_ = inner.Close()
	}()
	go func() {
		_, _ = io.Copy(far, inner)
		_ = inner.Close()
		c.endFar()
	}()

	return c
}

// heardReader reads from the far connection and notes the time.
type heardReader struct{ c *wayConn }

func (r heardReader) Read(b []byte) (int, error) {
	n, err := r.c.far.Read(b)
	if n > 0 {
		r.c.heard.Store(int64(time.Since(r.c.start)))
	}

	return n, err
}

// silence is how long nothing came from the node.
func (c *wayConn) silence() time.Duration {
	return time.Since(c.start) - time.Duration(c.heard.Load())
}

func (c *wayConn) endFar() { c.closeFar.Do(func() { _ = c.far.Close() }) }

// Close does not wait for the far connection: the message that closes it is
// not sent while the bastion takes nothing.
func (c *wayConn) Close() error {
	go c.endFar()
	return c.Conn.Close()
}

func (c *wayConn) LocalAddr() net.Addr  { return c.far.LocalAddr() }
func (c *wayConn) RemoteAddr() net.Addr { return c.far.RemoteAddr() }

// nodeWatch closes the connection to a node that is gone without a word. A
// direct connection has the keepalive of TCP for that, but behind another
// machine TCP ends there, and a command waits for ever.
type nodeWatch struct {
	ended   chan struct{}
	endOnce sync.Once
	lost    atomic.Bool
}

// watchNode starts the watch of a connection, which ends with end. After ctx
// is done the connection is closed when it was silent for abortGrace.
func watchNode(ctx context.Context, conn *wayConn, client *ssh.Client, interval time.Duration) *nodeWatch {
	w := &nodeWatch{ended: make(chan struct{})}
	go w.run(ctx, conn, client, interval)

	return w
}

func (w *nodeWatch) end() {
	if w != nil {
		w.endOnce.Do(func() { close(w.ended) })
	}
}

// gone tells whether the watch gave the node up.
func (w *nodeWatch) gone() bool { return w != nil && w.lost.Load() }

func (w *nodeWatch) run(ctx context.Context, conn *wayConn, client *ssh.Client, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var (
		aborted = ctx.Done()
		grace   <-chan time.Time
		asked   time.Time // of the request that has no answer yet
		answer  = make(chan error, 1)
	)

	for {
		select {
		case <-w.ended:
			return
		case <-aborted:
			aborted, grace = nil, time.After(abortGrace)
		case <-grace:
			silent := conn.silence()
			if silent >= abortGrace {
				_ = client.Close()

				return
			}

			grace = time.After(abortGrace - silent)
		case err := <-answer:
			if err != nil {
				return // the connection ended, and with it what waits
			}

			asked = time.Time{}
		case <-ticker.C:
			if asked.IsZero() {
				asked = time.Now()
				// Its own goroutine, which ends with the client: a node that
				// takes nothing holds the request itself.
				go func() {
					_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
					answer <- err
				}()

				continue
			}
			// The answer waits behind a file that is on its way, so
			// everything that comes from the node counts.
			if min(time.Since(asked), conn.silence()) >= nodeKeepaliveWait*interval {
				w.lost.Store(true)
				_ = client.Close()

				return
			}
		}
	}
}
