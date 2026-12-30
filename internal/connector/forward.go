// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"

	"golang.org/x/crypto/ssh"
)

// ErrNoForwarding says that the SSH server of a node opens no TCP connections for the login. So
// nobody on this machine reaches a port of the node, or knows what the node itself can reach.
var ErrNoForwarding = errors.New("the SSH server does not allow TCP forwarding")

// Forwarder is a connection through which a program on this machine reaches a port of the node.
type Forwarder interface {
	// Forward makes remote, an address as the node sees it ("127.0.0.1:4646"), available on this
	// machine at local, until stop, the end of ctx or the end of the connection to the node. It
	// fails when nobody listens at remote now. Later that only ends the connection of the client:
	// the agent may restart.
	//
	// Each user of this machine can connect to local. So the server behind it must ask who is
	// there, and a client must check the server by its name, as local says nothing about it.
	Forward(ctx context.Context, remote string) (local string, stop func(), err error)
}

var (
	_ Forwarder = (*SSHConnector)(nil)
	_ Forwarder = (*LocalConnector)(nil)
)

// Forward is Forwarder.Forward of a connection that can do it.
func Forward(ctx context.Context, conn Connector, remote string) (local string, stop func(), err error) {
	f, ok := conn.(Forwarder)
	if !ok {
		return "", nil, fmt.Errorf("a port of the node cannot be forwarded through a %T", conn)
	}
	return f.Forward(ctx, remote)
}

// Forward implements Forwarder: the node is this machine, so its address needs no other way.
func (l *LocalConnector) Forward(_ context.Context, remote string) (local string, stop func(), err error) {
	return remote, func() {}, nil
}

// Forward implements Forwarder with a free port of the loopback interface. The connections go
// through the SSH connection of the node, and so through its bastion too.
func (s *SSHConnector) Forward(ctx context.Context, remote string) (local string, stop func(), err error) {
	// The first look: a server that forbids it refuses each connection, and the client of the
	// port would see only a connection that ends.
	first, err := s.client.DialContext(ctx, "tcp", remote)
	if err != nil {
		return "", nil, fmt.Errorf("the node %s: %w", s.addr, s.notOpened(remote, err))
	}
	_ = first.Close()

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, fmt.Errorf("no port of this machine for %s of the node %s: %w", remote, s.addr, err)
	}

	ctx, cancel := context.WithCancel(ctx)
	ofConn := context.AfterFunc(s.ctx, cancel)
	end := sync.OnceFunc(func() {
		ofConn()
		cancel()
		_ = ln.Close()
	})
	context.AfterFunc(ctx, end)
	// Without the connection the port would take clients only to end them.
	go func() {
		_ = s.client.Wait()
		end()
	}()

	go func() {
		defer end()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.forward(ctx, c, remote)
		}
	}()
	return ln.Addr().String(), end, nil
}

// notOpened is the error of a connection to remote that the node did not open. It does not name the
// node: several can say the same.
func (s *SSHConnector) notOpened(remote string, err error) error {
	refused, ok := errors.AsType[*ssh.OpenChannelError](err)
	switch {
	case ok && (refused.Reason == ssh.Prohibited || refused.Reason == ssh.UnknownChannelType):
		return fmt.Errorf("%w to %s: set \"AllowTcpForwarding local\" in its sshd_config, and look there at "+
			"DisableForwarding and PermitOpen, and at the options of the key in authorized_keys (%q)", ErrNoForwarding, remote, refused.Message)
	case ok:
		return fmt.Errorf("the node has no connection to %s: %q", remote, refused.Message)
	}
	s.named(&err)
	return fmt.Errorf("no connection from the node to %s: %w", remote, err)
}

// forward connects a client of the local port with remote, until both sides are done, one side
// fails, or ctx ends.
func (s *SSHConnector) forward(ctx context.Context, near net.Conn, remote string) {
	far, err := s.client.DialContext(ctx, "tcp", remote)
	if err != nil {
		_ = near.Close()
		return
	}
	// The near side first: the close of the far one waits while the machine takes nothing.
	both := sync.OnceFunc(func() {
		_ = near.Close()
		_ = far.Close()
	})
	defer both()
	defer context.AfterFunc(ctx, both)()

	var wg sync.WaitGroup
	wg.Go(func() { pass(far, near, both) })
	wg.Go(func() { pass(near, far, both) })
	wg.Wait()
}

// pass copies from src to dst. The end of src ends only this direction: a server can answer and
// close while the client still sends, and the answer must arrive.
func pass(dst, src net.Conn, fail func()) {
	if _, err := io.Copy(dst, src); err != nil {
		fail()
		return
	}
	if w, ok := dst.(interface{ CloseWrite() error }); !ok || w.CloseWrite() != nil {
		fail()
	}
}
