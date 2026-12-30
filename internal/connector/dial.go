// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"fmt"
	"net"
)

// NodeDialer is a connection that can open others from the network of the node.
type NodeDialer interface {
	// DialFromNode opens a TCP connection from the node to an address, whose name the node looks
	// up. The error is ErrNoForwarding when the node does not do that for the login.
	DialFromNode(ctx context.Context, address string) (net.Conn, error)
}

var (
	_ NodeDialer = (*SSHConnector)(nil)
	_ NodeDialer = (*LocalConnector)(nil)
	_ NodeDialer = (*PreviewConn)(nil)
	_ NodeDialer = (*limitedConn)(nil)
)

// DialFromNode is NodeDialer.DialFromNode of a connection. One that cannot do it answers as a
// node that does not allow it.
func DialFromNode(ctx context.Context, conn Connector, address string) (net.Conn, error) {
	d, ok := conn.(NodeDialer)
	if !ok {
		return nil, fmt.Errorf("%w (a %T)", ErrNoForwarding, conn)
	}
	return d.DialFromNode(ctx, address)
}

// DialFromNode implements NodeDialer: the node is this machine.
func (l *LocalConnector) DialFromNode(ctx context.Context, address string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "tcp", address)
}

// DialFromNode implements NodeDialer through the SSH connection, and so through a bastion too.
func (s *SSHConnector) DialFromNode(ctx context.Context, address string) (net.Conn, error) {
	c, err := s.client.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, s.notOpened(address, err)
	}
	// A channel has no deadlines, and its Close waits for the node.
	return newWayConn(c), nil
}

// DialFromNode implements NodeDialer. Nothing of the node changes, so there is nothing to record.
func (p *PreviewConn) DialFromNode(ctx context.Context, address string) (net.Conn, error) {
	return DialFromNode(ctx, p.conn, address)
}

// DialFromNode implements NodeDialer. The caller limits it with ctx: an address that does not
// answer says nothing about the node, so no later operation fails for that.
func (c *limitedConn) DialFromNode(ctx context.Context, address string) (net.Conn, error) {
	if err := c.over(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(c.ctx, cancel)()
	return DialFromNode(ctx, c.conn, address)
}
