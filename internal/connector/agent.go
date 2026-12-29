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
var agentQueue = newQuestions()

// questions has all that several goroutines look at. One lock holds it together, so that the reason
// of a login that ends does not depend on what the others do in the same moment.
type questions struct {
	// turns has an item for each question that is open.
	turns chan struct{}

	mu sync.Mutex
	// atAgent are the open questions that have a connection, in the order in which the agent
	// answers them, as far as this process can know. left is when the first one of them ended.
	atAgent []*agentLine
	left    time.Time
	// answered is when the agent gave its last answer.
	answered time.Time
	// refused is why the last try to connect to the agent failed, nil after one that worked.
	refused error
}

func newQuestions() *questions { return &questions{turns: make(chan struct{}, agentQuestions)} }

// begins opens a question, which has no connection yet.
func (q *questions) begins(l *agentLine) {
	q.mu.Lock()
	defer q.mu.Unlock()

	l.began = time.Now()
}

// asks says that the question of l has its connection.
func (q *questions) asks(l *agentLine) {
	q.mu.Lock()
	defer q.mu.Unlock()

	l.asked, q.refused = time.Now(), nil
	q.atAgent = append(q.atAgent, l)
}

// ended closes a question that has its answer, that got no connection, or that nobody waits for
// any more.
func (q *questions) ended(l *agentLine, answered bool) {
	q.mu.Lock()
	defer q.mu.Unlock()

	l.began, l.asked = time.Time{}, time.Time{}

	if i := slices.Index(q.atAgent, l); i >= 0 {
		q.atAgent = slices.Delete(q.atAgent, i, i+1)

		if i == 0 {
			q.left = time.Now()
		}
	}

	if answered {
		q.answered = time.Now()
	}
}

// refuses notes why the agent takes no connection. That is the same for each login that has none,
// also for one that still waits for its turn.
func (q *questions) refuses(err error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	q.refused = err
}

// takeTurn waits until fewer than agentQuestions questions are open, and says whether it is the
// turn of l now. The turn ends with giveTurn.
func (q *questions) takeTurn(l *agentLine) bool {
	select {
	case q.turns <- struct{}{}:
		return true
	case <-l.ctx.Done():
		return false
	}
}

func (q *questions) giveTurn() { <-q.turns }

// waitsFor is what the open question of l waits for, one of the errors below, and nil when none is
// open. When the login ended during a question, it is the reason of that, with the time that the
// agent had, if it was that which was over. ends says that the login ends now.
func (q *questions) waitsFor(l *agentLine, ends bool) (waited time.Duration, reason error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	reason = l.reason
	if reason == nil && !l.began.IsZero() {
		reason = q.keeps(l, time.Since(l.began))
	}

	if ends {
		l.reason = reason
	}

	return l.waited, reason
}

// keeps says what kept the question of l for the last d. Other questions of this process come
// first: while they are at the agent, it is no news that it takes no more connections. They may
// have had a tenth of d.
func (q *questions) keeps(l *agentLine, d time.Duration) error {
	place := slices.Index(q.atAgent, l)

	switch {
	case place > 0, place < 0 && len(q.atAgent) > 0, time.Since(q.left) < d-d/10:
		return errAgentBusy
	case place == 0:
		return errAgentWaits
	case q.refused != nil:
		return q.refused
	default: // the connection is open for all of the time, as with a pipe of Windows that is busy
		return errAgentFull
	}
}

// patience is how long the login of l still waits for the agent. When that is over, it is 0, and
// the reason of the login stays as it is now.
func (q *questions) patience(l *agentLine) time.Duration {
	q.mu.Lock()
	defer q.mu.Unlock()

	silence := min(time.Since(l.began), time.Since(q.answered))

	switch {
	case l.reason != nil:
		return 0
	case l.began.IsZero(): // the question has just ended
		return l.patience
	case !l.asked.IsZero() && time.Since(l.asked) >= agentQuestions*l.patience:
		l.reason, l.waited = errAgentWaits, agentQuestions*l.patience
		return 0
	case silence >= l.patience:
		l.reason, l.waited = q.keeps(l, l.patience), l.patience
		return 0
	case l.asked.IsZero():
		return l.patience - silence
	default:
		return min(l.patience-silence, agentQuestions*l.patience-time.Since(l.asked))
	}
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

	// queue has the open questions of this process, and guards the rest. began is when the open
	// question of the login began, and asked when it got its connection, zero without one.
	queue        *questions
	began, asked time.Time
	// reason is what the login waited for when it ended, and waited the time that the agent had
	// then, 0 when another limit was over.
	reason error
	waited time.Duration
}

func newAgentLine(ctx context.Context) *agentLine { return &agentLine{ctx: ctx, queue: agentQueue} }

func (l *agentLine) waitsFor() error {
	_, reason := l.queue.waitsFor(l, false)

	return reason
}

// silent is the error of a login that waited for the agent until its patience was over, with the
// cause. Only a login whose question was the one that the agent had can lack a touch.
func (l *agentLine) silent(cause error) error {
	waited, wait := l.queue.waitsFor(l, false)

	switch {
	case waited == 0:
		return l.cutShort(cause)
	case errors.Is(wait, errAgentWaits):
		return &agentFault{fmt.Errorf("%w within %s (a key on a token waits for a touch): %w", wait, waited, cause)}
	case errors.Is(wait, errAgentBusy):
		return &agentFault{fmt.Errorf("%w, and gave no answer within %s: %w", wait, waited, cause)}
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

// ask connects to the agent and asks one question. Its error is an agentFault, unless the login
// ended before the question.
func (l *agentLine) ask(question func(agent.ExtendedAgent) error) error {
	for _, limit := range l.limits {
		if !limit.pause() {
			return context.DeadlineExceeded
		}
		defer limit.resume()
	}

	if err := l.tryAsk(question); err != nil {
		return &agentFault{err}
	}

	return nil
}

func (l *agentLine) tryAsk(question func(agent.ExtendedAgent) error) error {
	l.queue.begins(l)

	if l.patience > 0 {
		done := make(chan struct{})
		defer close(done)

		go l.watch(done)
	}

	if !l.queue.takeTurn(l) {
		return l.late()
	}
	defer l.queue.giveTurn()

	conn, err := l.dial()
	if err == nil {
		defer conn.Close()
		defer context.AfterFunc(l.ctx, func() { _ = conn.Close() })()

		l.queue.asks(l)
		// The client gets no Close: it would start a goroutine for more questions.
		err = question(agent.NewClient(struct{ io.ReadWriter }{conn}))
	}

	if l.ctx.Err() != nil {
		return l.late()
	}

	l.queue.ended(l, conn != nil)

	return err
}

// late ends a question whose login ended.
func (l *agentLine) late() error {
	_, reason := l.queue.waitsFor(l, true)
	l.queue.ended(l, false)

	return fmt.Errorf("%w: %w", reason, context.Cause(l.ctx))
}

// watch gives up when the agent is silent for too long, or has the question for too long, until
// done.
func (l *agentLine) watch(done <-chan struct{}) {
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

		if left := l.queue.patience(l); left > 0 {
			timer.Reset(left)

			continue
		}

		l.giveUp()

		return
	}
}

// dial connects to the agent. Other programs ask it too, so it tries again when the queue of
// the agent is full. Windows itself waits for a pipe that is busy.
func (l *agentLine) dial() (net.Conn, error) {
	var refused time.Time

	for {
		conn, err := dialAgent(l.ctx)

		switch {
		case err == nil:
			return conn, nil
		case errors.Is(err, errAgentFull):
			l.queue.refuses(errAgentFull)
		case errors.Is(err, errAgentRefuses):
			l.queue.refuses(errAgentRefuses)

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
