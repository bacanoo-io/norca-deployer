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
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

const (
	// agentQuestions is how many questions this process asks the SSH agent at the same time,
	// each over a connection of its own. An agent answers one after the other, so more would
	// only fill the queue of its socket, which other programs use too: it takes 128
	// connections with OpenSSH, and 64 with GnuPG. It is also more than the nodes that a run
	// which only reads talks to at the same time, so none of them waits for its turn.
	agentQuestions = 32
	// agentRetry is the pause before the next try to connect to an agent that takes no
	// connection.
	agentRetry = 20 * time.Millisecond
	// agentRefusal is how long a connection that the socket refuses is tried again. On macOS a
	// full queue refuses, and so does everywhere a socket whose agent ended. That one does it
	// for ever, and a login that has another key or a password needs its time for them.
	agentRefusal = 2 * time.Second
)

// agentTurns has an item for each question that is open.
var agentTurns = make(chan struct{}, agentQuestions)

var (
	errNoAgentKey = errors.New("the SSH agent has no key, or it is locked")
	// errAgentWaits is the error of an agent that owes an answer.
	errAgentWaits = errors.New("the SSH agent did not answer")
	// errAgentFull is the error of an agent that is there and takes no connection, and
	// errAgentRefuses that of a socket that is there without a sign of its agent.
	errAgentFull    = errors.New("the SSH agent takes no connection at the moment, as too many programs ask it")
	errAgentRefuses = errors.New("the SSH agent refuses the connection, as it ended or too many programs ask it")
)

// agentLine asks the SSH agent for one login, or for a check of logins. Each question has a
// connection that is open only until the answer, so a login that waits for its machine holds
// none.
type agentLine struct {
	// ctx ends each question.
	ctx context.Context
	// limit stands still while a question waits for its turn; nil when ctx has no such limit.
	limit *loginLimit
	// open says what an open question waits for, and is nil when there is none.
	open atomic.Pointer[error]
}

// waitsFor is one of the three errors above while a question is open, and nil otherwise. It keeps
// its value when ctx ended a question.
func (l *agentLine) waitsFor() error {
	if err := l.open.Load(); err != nil {
		return *err
	}

	return nil
}

// ask connects to the agent and asks one question.
func (l *agentLine) ask(question func(agent.ExtendedAgent) error) error {
	if err := l.takeTurn(); err != nil {
		return err
	}
	defer func() { <-agentTurns }()

	l.open.Store(&errAgentWaits)

	conn, err := l.dial()
	if err == nil {
		defer conn.Close()
		defer context.AfterFunc(l.ctx, func() { _ = conn.Close() })()

		// The client gets no Close: it would start a goroutine for more questions.
		err = question(agent.NewClient(struct{ io.ReadWriter }{conn}))
	}

	if err != nil && l.ctx.Err() != nil {
		return fmt.Errorf("%w: %w", l.waitsFor(), context.Cause(l.ctx))
	}

	l.open.Store(nil)

	return err
}

// takeTurn waits until fewer than agentQuestions questions are open. The time limit of a login
// does not count that, as the others are the logins of this process.
func (l *agentLine) takeTurn() error {
	select {
	case agentTurns <- struct{}{}:
		return nil
	default:
	}

	l.limit.pause()
	defer l.limit.resume()

	select {
	case agentTurns <- struct{}{}:
		return nil
	case <-l.ctx.Done():
		return fmt.Errorf("the SSH agent still had the questions of other logins: %w", context.Cause(l.ctx))
	}
}

// dial connects to the agent. Other programs ask it too, so it tries again when the queue of
// the agent is full.
func (l *agentLine) dial() (net.Conn, error) {
	var refused time.Time

	for {
		conn, err := dialAgent(l.ctx)

		switch {
		case err == nil:
			l.open.Store(&errAgentWaits)

			return conn, nil
		case errors.Is(err, errAgentFull):
			l.open.Store(&errAgentFull)
		case errors.Is(err, errAgentRefuses):
			l.open.Store(&errAgentRefuses)

			if refused.IsZero() {
				refused = time.Now()
			} else if time.Since(refused) > agentRefusal {
				return nil, err
			}
		default:
			return nil, err
		}

		select {
		case <-l.ctx.Done():
			return nil, err
		case <-time.After(agentRetry):
		}
	}
}

// keys lists the keys of the agent, in their order.
func (l *agentLine) keys() ([]*agentKey, error) {
	var listed []*agent.Key

	if err := l.ask(func(a agent.ExtendedAgent) (err error) {
		if listed, err = a.List(); err != nil {
			err = fmt.Errorf("the SSH agent did not list its keys: %w", err)
		}

		return err
	}); err != nil {
		return nil, err
	}

	keys := make([]*agentKey, 0, len(listed))

	for _, key := range listed {
		k := &agentKey{line: l, key: key}
		// A type of key that the library does not know is no certificate for it.
		if public, err := ssh.ParsePublicKey(key.Marshal()); err == nil {
			k.cert, _ = public.(*ssh.Certificate)
		}

		keys = append(keys, k)
	}

	return keys, nil
}

// agentSigner signs with a key of the SSH agent.
type agentSigner struct {
	line *agentLine
	key  ssh.PublicKey
	// refusal is why the agent did not sign, or nil. The login that asks for the signature
	// reads it.
	refusal error
}

func (s *agentSigner) PublicKey() ssh.PublicKey { return s.key }

func (s *agentSigner) Sign(rand io.Reader, data []byte) (*ssh.Signature, error) {
	return s.SignWithAlgorithm(rand, data, "")
}

// SignWithAlgorithm signs with one of the algorithms of the key. Only a key of the type RSA has
// more than one, and the agent wants them as flags.
func (s *agentSigner) SignWithAlgorithm(_ io.Reader, data []byte, algorithm string) (signature *ssh.Signature, err error) {
	var flags agent.SignatureFlags

	switch algorithm {
	case ssh.KeyAlgoRSASHA256:
		flags = agent.SignatureFlagRsaSha256
	case ssh.KeyAlgoRSASHA512:
		flags = agent.SignatureFlagRsaSha512
	}

	err = s.line.ask(func(a agent.ExtendedAgent) (err error) {
		signature, err = a.SignWithFlags(s.key, data, flags)

		return err
	})
	if err != nil {
		s.refusal = fmt.Errorf("the SSH agent did not sign with the key %s: %w", ssh.FingerprintSHA256(s.key), err)

		return nil, s.refusal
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

	return k.key
}

// dialUnix connects to a Unix socket. It is a variable for the tests.
var dialUnix = func(ctx context.Context, path string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "unix", path)
}

// dialSocket connects to an agent behind a Unix socket, which SSH_AUTH_SOCK names.
func dialSocket(ctx context.Context, path string) (net.Conn, error) {
	conn, err := dialUnix(ctx, path)

	switch {
	case err == nil:
		return conn, nil
	case errors.Is(err, errnoFull):
		return nil, fmt.Errorf("%w: SSH_AUTH_SOCK (%s): %w", errAgentFull, path, err)
	case errors.Is(err, errnoRefused) && isSocket(path): // Windows refuses for a file that is not there too
		return nil, fmt.Errorf("%w: SSH_AUTH_SOCK (%s): %w", errAgentRefuses, path, err)
	default:
		return nil, fmt.Errorf("no SSH agent at SSH_AUTH_SOCK (%s): %w", path, err)
	}
}

func isSocket(path string) bool {
	info, err := os.Stat(path) //nolint:gosec // G703: the user names the socket of the agent

	return err == nil && info.Mode()&os.ModeSocket != 0
}
