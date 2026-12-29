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
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

const (
	// agentQuestions is how many questions this process asks the SSH agent at the same time,
	// each over a connection of its own. An agent answers one after the other, so more are not
	// faster: a question then only waits at the agent and not here, and takes a place in the
	// queue of the socket, which other programs use too (128 with OpenSSH, 64 with GnuPG). A few
	// are open, so that the agent has the next one when it has answered one.
	agentQuestions = 4
	// agentRetry is the pause before the next try to connect to an agent that takes no
	// connection.
	agentRetry = 20 * time.Millisecond
	// agentRefusal is how long a connection that the socket refuses is tried again. On macOS a
	// full queue refuses, and so does everywhere a socket whose agent ended. That one does it
	// for ever, and a login that has another key or a password needs its time for them.
	agentRefusal = 2 * time.Second
)

// agentQueue has the questions of this process to the SSH agent.
var agentQueue = questions{turns: make(chan struct{}, agentQuestions)}

type questions struct {
	// turns has an item for each question that is open.
	turns chan struct{}

	mu sync.Mutex
	// atAgent are the open questions that have a connection, in the order in which the agent
	// answers them, as far as this process can know. working is since when it works on the first.
	atAgent []*agentLine
	working time.Time
	// answered is when the agent gave its last answer.
	answered time.Time
}

func (q *questions) asks(l *agentLine) {
	q.mu.Lock()
	defer q.mu.Unlock()

	l.asked = time.Now()
	q.atAgent = append(q.atAgent, l)
	if len(q.atAgent) == 1 {
		q.working = l.asked
	}
}

// ended takes a question away that has its answer, or that nobody waits for any more.
func (q *questions) ended(l *agentLine, answered bool) {
	q.mu.Lock()
	defer q.mu.Unlock()

	l.asked = time.Time{}
	i := slices.Index(q.atAgent, l)
	q.atAgent = slices.Delete(q.atAgent, i, i+1)

	if i == 0 {
		q.working = time.Now()
	}

	if answered {
		q.answered = time.Now()
	}
}

// silence is how long the agent has given no answer to this process, counted from since.
func (q *questions) silence(since time.Time) time.Duration {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.answered.After(since) {
		since = q.answered
	}

	return time.Since(since)
}

// atAgentFor is how long the agent has had the question of l, 0 when it does not have it.
func (q *questions) atAgentFor(l *agentLine) time.Duration {
	q.mu.Lock()
	defer q.mu.Unlock()

	if l.asked.IsZero() {
		return 0
	}

	return time.Since(l.asked)
}

// takeTurn waits until fewer than agentQuestions questions are open, and says whether it is the
// turn of l now. The turn ends with giveTurn.
func (q *questions) takeTurn(l *agentLine) bool {
	select {
	case q.turns <- struct{}{}:
	case <-l.ctx.Done():
		return false
	}

	q.mu.Lock()
	defer q.mu.Unlock()

	l.turn = time.Now()

	return true
}

func (q *questions) giveTurn() { <-q.turns }

// alone says whether the last d was for the question of l and for no other one: the agent worked
// on it, or did not take its connection. A tenth of d may have been for others.
func (q *questions) alone(l *agentLine, d time.Duration) bool {
	q.mu.Lock()
	defer q.mu.Unlock()

	since := l.turn

	switch slices.Index(q.atAgent, l) {
	case -1: // it has no connection
	case 0:
		since = q.working
	default:
		return false
	}

	return !since.IsZero() && time.Since(since) >= d-d/10
}

var (
	errNoAgentKey = errors.New("the SSH agent has no key, or it is locked")
	// errAgentWaits is the error of an agent that owes an answer, and errAgentBusy that of one
	// that did not come to the question.
	errAgentWaits = errors.New("the SSH agent did not answer")
	errAgentBusy  = errors.New("the SSH agent still had the questions of other logins")
	// errAgentFull is the error of an agent that is there and takes no connection, and
	// errAgentRefuses that of a socket that is there without a sign of its agent.
	errAgentFull    = errors.New("the SSH agent takes no connection at the moment, as too many programs ask it")
	errAgentRefuses = errors.New("the SSH agent refuses the connection, as it ended or too many programs ask it")
)

// agentFault is a fault of the SSH agent, which is a program of this machine: it says nothing
// about the machine to log in to (Silent).
type agentFault struct{ err error }

func (f *agentFault) Error() string { return f.err.Error() }
func (f *agentFault) Unwrap() error { return f.err }

// agentLine asks the SSH agent for one login, or for a check of logins. Each question has a
// connection that is open only until the answer, so a login that waits for its machine holds
// none.
type agentLine struct {
	// ctx ends each question.
	ctx context.Context
	// limits stand still while a question is open or waits for its turn. The agent has a limit of
	// its own then: when this process gets no answer of it for patience, giveUp ends the login.
	// The answers to the other logins count, as the agent comes to this one after them. But an
	// agent can also answer the others and never this one. So a question that the agent has ends
	// after agentQuestions times patience: at most the other open ones are before it, and none of
	// them takes longer than patience. Without patience only ctx is the limit.
	limits   []*Countdown
	patience time.Duration
	giveUp   func()
	// waited is the limit that was over when giveUp ran.
	waited time.Duration
	// open says what an open question waits for, and is nil when there is none. behind says that
	// the login ended while the agent had questions of others.
	open   atomic.Pointer[error]
	behind atomic.Bool
	// turn is when the question had its turn, and asked when it got its connection, zero without
	// one; agentQueue guards them.
	turn, asked time.Time
}

// waitsFor is one of the errors above while a question is open, and nil otherwise. It keeps its
// value when ctx ended a question.
func (l *agentLine) waitsFor() error {
	if l.behind.Load() {
		return errAgentBusy
	}

	if err := l.open.Load(); err != nil {
		return *err
	}

	return nil
}

// silent is the error of a login that waited for the agent until its patience was over, with the
// cause. Only a login whose question was the one that the agent had can lack a touch.
func (l *agentLine) silent(cause error) error {
	wait := l.waitsFor()

	switch {
	case errors.Is(wait, errAgentWaits):
		return &agentFault{fmt.Errorf("%w within %s (a key on a token waits for a touch): %w", wait, l.waited, cause)}
	case errors.Is(wait, errAgentBusy):
		return &agentFault{fmt.Errorf("%w, and gave no answer within %s: %w", wait, l.waited, cause)}
	default:
		return &agentFault{fmt.Errorf("%w: %w", wait, cause)}
	}
}

// cutShort is the error of a wait that another limit ended, with the cause. It names the agent when
// the login waited for it.
func (l *agentLine) cutShort(cause error) error {
	if _, named := errors.AsType[*agentFault](cause); named {
		return cause
	}

	if wait := l.waitsFor(); wait != nil && errors.Is(cause, context.DeadlineExceeded) {
		return &agentFault{fmt.Errorf("%w: %w", wait, cause)}
	}

	return cause
}

// ask connects to the agent and asks one question. Its error is an agentFault.
func (l *agentLine) ask(question func(agent.ExtendedAgent) error) error {
	if err := l.tryAsk(question); err != nil {
		return &agentFault{err}
	}

	return nil
}

func (l *agentLine) tryAsk(question func(agent.ExtendedAgent) error) error {
	for _, limit := range l.limits {
		limit.pause()
		defer limit.resume()
	}

	if l.patience > 0 {
		done := make(chan struct{})
		defer close(done)

		go l.watch(done)
	}

	l.open.Store(&errAgentBusy)

	if !agentQueue.takeTurn(l) {
		return l.late()
	}
	defer agentQueue.giveTurn()

	// Windows itself waits for a pipe that is busy.
	l.open.Store(&errAgentFull)

	conn, err := l.dial()
	if err == nil {
		defer conn.Close()
		defer context.AfterFunc(l.ctx, func() { _ = conn.Close() })()

		agentQueue.asks(l)
		// The client gets no Close: it would start a goroutine for more questions.
		err = question(agent.NewClient(struct{ io.ReadWriter }{conn}))
		agentQueue.ended(l, l.ctx.Err() == nil)
	}

	if l.ctx.Err() != nil {
		return l.late()
	}

	l.open.Store(nil)

	return err
}

func (l *agentLine) late() error {
	return fmt.Errorf("%w: %w", l.waitsFor(), context.Cause(l.ctx))
}

// watch gives up when the agent is silent for too long, or has the question for too long, until
// done.
func (l *agentLine) watch(done <-chan struct{}) {
	start := time.Now()

	timer := time.NewTimer(l.patience)
	defer timer.Stop()

	for {
		select {
		case <-done:
			return
		case <-l.ctx.Done():
			return
		case <-timer.C:
		}

		silence := l.patience - agentQueue.silence(start)
		own := agentQuestions*l.patience - agentQueue.atAgentFor(l)

		switch {
		case own <= 0:
			l.waited = agentQuestions * l.patience
		case silence <= 0:
			l.waited = l.patience
			l.behind.Store(!agentQueue.alone(l, l.patience))
		default:
			timer.Reset(min(silence, own))

			continue
		}

		l.giveUp()

		return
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
