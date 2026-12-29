// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

var (
	errNoAgentKey = errors.New("the SSH agent has no key, or it is locked")
	// errAgentWaits is the error of an agent that owes an answer.
	errAgentWaits = errors.New("the SSH agent did not answer")
)

// agentSigner signs with a key of the SSH agent, and its error names the agent.
type agentSigner struct{ ssh.AlgorithmSigner }

func (s agentSigner) SignWithAlgorithm(rand io.Reader, data []byte, algorithm string) (*ssh.Signature, error) {
	signature, err := s.AlgorithmSigner.SignWithAlgorithm(rand, data, algorithm)
	if err != nil {
		return nil, fmt.Errorf("the SSH agent did not sign: %w", err)
	}

	return signature, nil
}

// agentKey is a key of the SSH agent, or a certificate that it has.
type agentKey struct {
	agentSigner

	// cert is the certificate, or nil for a key.
	cert *ssh.Certificate
	// tried says that the key was offered to a server.
	tried atomic.Bool
}

// PublicKey is what the SSH library asks for when it offers the key to a server.
func (k *agentKey) PublicKey() ssh.PublicKey {
	k.tried.Store(true)

	return k.public()
}

func (k *agentKey) public() ssh.PublicKey { return k.agentSigner.PublicKey() }

// askAgent connects to the SSH agent and lists its keys, in their order. The connection stays
// open for the signatures, and it is closed when ctx ends. waits is true while the agent owes
// an answer.
func askAgent(ctx context.Context, waits *atomic.Bool) ([]*agentKey, error) {
	waits.Store(true)

	conn, err := dialAgent(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%w: %w", errAgentWaits, ctx.Err())
		}

		waits.Store(false)

		return nil, err
	}

	context.AfterFunc(ctx, func() { _ = conn.Close() })

	signers, err := agent.NewClient(&agentConn{Conn: conn, waits: waits}).Signers()
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%w: %w", errAgentWaits, ctx.Err())
		}

		return nil, fmt.Errorf("the SSH agent did not list its keys: %w", err)
	}

	keys := make([]*agentKey, 0, len(signers))

	for _, s := range signers {
		signer, ok := s.(ssh.AlgorithmSigner)
		if !ok {
			return nil, fmt.Errorf("the SSH library has a key of the agent that is a %T", s)
		}

		k := &agentKey{agentSigner: agentSigner{signer}}
		// A type of key that the library does not know is no certificate for it.
		if public, err := ssh.ParsePublicKey(signer.PublicKey().Marshal()); err == nil {
			k.cert, _ = public.(*ssh.Certificate)
		}

		keys = append(keys, k)
	}

	return keys, nil
}

// agentConn is a connection to the agent that knows whether an answer is missing.
type agentConn struct {
	net.Conn

	waits *atomic.Bool
}

func (c *agentConn) Write(b []byte) (int, error) {
	c.waits.Store(true)

	return c.Conn.Write(b)
}

func (c *agentConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 {
		c.waits.Store(false)
	}

	return n, err
}

// dialSocket connects to an agent behind a Unix socket, which SSH_AUTH_SOCK names.
func dialSocket(ctx context.Context, path string) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return nil, fmt.Errorf("no SSH agent at SSH_AUTH_SOCK (%s): %w", path, err)
	}

	return conn, nil
}
