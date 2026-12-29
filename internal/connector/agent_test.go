// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
)

// loginAtOnce logs in to a node of its own with each key of the agent, all at the same time,
// and runs a command there.
func loginAtOnce(t *testing.T, limit time.Duration, keys []string) {
	t.Helper()
	var wg sync.WaitGroup
	for i, key := range keys {
		public := sshtest.PublicKeyOf(t, key)
		srv := sshtest.Start(t, sshtest.Options{Key: public, Exec: func(string, []byte) (string, string, uint32) { return fmt.Sprint(i), "", 0 }})
		opts := nodeOptions(srv, Login{User: "deploy", KeyPath: testFile(t, sshtest.PublicKeyFile(public)), Agent: true})
		opts.Timeout = limit
		wg.Go(func() {
			conn, err := NewSSHConnector(opts)
			if err != nil {
				t.Errorf("%d: %v", i, err)
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
			if out, err := conn.ExecuteCommand("id"); err != nil || out != fmt.Sprint(i) {
				t.Errorf("%d: answer %q, %v", i, out, err)
			}
		})
	}
	wg.Wait()
}

// Many logins at the same time each get the answers of the agent that are theirs, and leave no
// connection to it behind while the sessions of the nodes are open.
func TestLogin_ManyAtOnce(t *testing.T) {
	noGoroutinesLeft(t)
	keys := newKeys(t, 100)
	a := useAgent(t, keys...)
	loginAtOnce(t, time.Minute, keys)
	waitClosed(t, a)
	if n := a.Accepted.Load(); n != 200 {
		t.Errorf("%d connections to the agent, want two for each login: the list of the keys and a signature", n)
	}
}

// queue puts a queue of some places before the agent behind SSH_AUTH_SOCK. A place is taken
// until the deployer closes the connection. most is how many were taken at the same time, and
// failed how many connections found none and got errno.
func queue(t *testing.T, places int, errno syscall.Errno) (most, failed func() int) {
	t.Helper()
	var mu sync.Mutex
	var open, highest, none int
	dial := dialUnix
	t.Cleanup(func() { dialUnix = dial })
	leave := func() {
		mu.Lock()
		defer mu.Unlock()
		open--
	}
	dialUnix = func(ctx context.Context, path string) (net.Conn, error) {
		mu.Lock()
		full := open == places
		if full {
			none++
		} else {
			open++
			highest = max(highest, open)
		}
		mu.Unlock()
		if full {
			return nil, &net.OpError{Op: "dial", Net: "unix", Err: os.NewSyscallError("connect", errno)}
		}
		c, err := dial(ctx, path)
		if err != nil {
			leave()
			return nil, err
		}
		return &closingConn{Conn: c, closed: sync.OnceFunc(leave)}, nil
	}
	value := func(n *int) func() int {
		return func() int {
			mu.Lock()
			defer mu.Unlock()
			return *n
		}
	}
	return value(&highest), value(&none)
}

// silentCard is an agent in the memory of the test. It lists a key, and does not sign until the end
// of a round.
type silentCard struct {
	agent.Agent

	key ssh.PublicKey
	// oneByOne says that it does nothing else while a signature waits, and mute that it does not
	// list its key either.
	oneByOne, mute bool
	works          chan struct{}
	end            chan struct{}
}

// newSilentCard makes it the agent of the test. It has places for that many connections, and is
// full with them.
func newSilentCard(t *testing.T, places int) *silentCard {
	t.Helper()
	t.Setenv("SSH_AUTH_SOCK", "in memory")
	private := sshtest.NewPrivateKey(t)
	raw, err := ssh.ParseRawPrivateKey([]byte(private))
	if err != nil {
		t.Fatal(err)
	}
	card := &silentCard{Agent: agent.NewKeyring(), key: sshtest.PublicKeyOf(t, private)}
	if err := card.Add(agent.AddedKey{PrivateKey: raw}); err != nil {
		t.Fatal(err)
	}
	dial := dialUnix
	t.Cleanup(func() { dialUnix = dial })
	dialUnix = func(context.Context, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() { _ = agent.ServeAgent(card, server) }()
		return client, nil
	}
	queue(t, places, errnoFull)
	return card
}

// inVirtualTime runs a test in virtual time, with a queue of its own, as that has times too.
func inVirtualTime(t *testing.T, run func(*testing.T)) {
	t.Helper()
	real := agentQueue
	defer func() { agentQueue = real }()
	synctest.Test(t, func(t *testing.T) {
		agentQueue = newQuestions()
		run(t)
	})
}

// round is a test with this agent in virtual time: only the order of what happens at the same
// moment is another one each time.
func (c *silentCard) round(t *testing.T, run func(*testing.T)) {
	t.Helper()
	inVirtualTime(t, func(t *testing.T) {
		c.end, c.works = make(chan struct{}), make(chan struct{}, 1)
		defer close(c.end)
		run(t)
	})
}

// login asks as a login does, and returns its error when it ended for the agent.
func (c *silentCard) login(ctx context.Context, patience time.Duration) error {
	ctx, giveUp := context.WithCancelCause(ctx)
	defer giveUp(nil)
	l := &agentLine{ctx: ctx, queue: agentQueue, patience: patience, giveUp: func() { giveUp(context.DeadlineExceeded) }}
	_, err := l.keys()
	if err == nil {
		_, err = (&agentSigner{line: l, key: c.key}).Sign(rand.Reader, []byte("data"))
	}
	switch {
	case err == nil:
		return errors.New("the agent signed")
	case ctx.Err() == nil:
		return err
	default:
		return l.silent(context.Cause(ctx))
	}
}

var errRoundIsOver = errors.New("the round is over")

func (c *silentCard) List() ([]*agent.Key, error) {
	if c.mute {
		<-c.end
		return nil, errRoundIsOver
	}
	if c.oneByOne {
		select {
		case c.works <- struct{}{}:
			defer func() { <-c.works }()
		case <-c.end:
			return nil, errRoundIsOver
		}
	}
	return c.Agent.List()
}

func (c *silentCard) Sign(ssh.PublicKey, []byte) (*ssh.Signature, error) {
	if c.oneByOne {
		select {
		case c.works <- struct{}{}:
		case <-c.end:
		}
	}
	<-c.end
	return nil, errRoundIsOver
}

// Nobody touches the token, and all logins give up at the same moment, each after its own time: a
// login that gives up is no answer to the others. Each says what kept it for that time, in
// whichever order they end: a turn, a place or a connection that comes free when the others give
// up is no reason. The queue of the agent can be full too, with the questions of this process. Then
// a login that gets no connection waits behind them.
func TestAgentLine_AllGiveUpAtOnce(t *testing.T) {
	const logins, limit = 12, 10 * time.Second
	want := map[string]int{
		"the SSH agent did not answer within 10s (a key on a token waits for a touch): context deadline exceeded":         1,
		"the SSH agent still had the questions of other logins, and gave no answer within 10s: context deadline exceeded": logins - 1,
	}
	for _, places := range []int{logins, 2, 1} {
		t.Run(fmt.Sprintf("an agent with %d places", places), func(t *testing.T) {
			card := newSilentCard(t, places)
			card.oneByOne = true
			for i := range 30 {
				card.round(t, func(t *testing.T) {
					start, got := time.Now(), map[string]int{}
					texts := make(chan string, logins)
					for range logins {
						go func() { texts <- card.login(t.Context(), limit).Error() }()
					}
					for range logins {
						got[<-texts]++
					}
					if took := time.Since(start); took != limit || !maps.Equal(got, want) {
						t.Errorf("round %d: got %v after %s", i, got, took)
					}
				})
				if t.Failed() {
					return
				}
			}
		})
	}
}

// An agent that ended refuses each connection, and only a few logins ask it at the same time. A
// login that waits for its turn all the time has the same reason as those that were refused. A
// refusal is no answer, so it does not wait longer for them.
func TestAgentLine_RefusesAll(t *testing.T) {
	const logins, limit = 40, 10 * time.Second
	_, addr := sshtest.ListenSocket(t) // the file of the socket is there
	t.Setenv("SSH_AUTH_SOCK", addr)
	dial := dialUnix
	t.Cleanup(func() { dialUnix = dial })
	dialUnix = func(context.Context, string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "unix", Err: os.NewSyscallError("connect", errnoRefused)}
	}
	inVirtualTime(t, func(t *testing.T) {
		start := time.Now()
		faults := make(chan error, logins)
		for range logins {
			go func() { faults <- (&silentCard{}).login(t.Context(), limit) }()
		}
		var late int
		for range logins {
			err := <-faults
			if !errors.Is(err, errAgentRefuses) || errors.Is(err, errAgentFull) {
				t.Errorf("got %v", err)
			}
			if errors.Is(err, context.DeadlineExceeded) {
				late++
			}
		}
		if took := time.Since(start); took != limit || late == 0 {
			t.Errorf("%d logins gave up, the last one after %s", late, took)
		}
	})
}

// An agent can answer others and never this login, for example when it asks a person for one of
// its keys. The login ends all the same, after the time that the questions before it can take.
func TestAgentLine_AnswersOnlyOthers(t *testing.T) {
	const limit = 10 * time.Second
	card := newSilentCard(t, 100)
	card.round(t, func(t *testing.T) {
		var wg sync.WaitGroup
		defer wg.Wait()
		stop := make(chan struct{})
		defer close(stop)
		wg.Go(func() {
			for {
				if _, err := newAgentLine(t.Context()).keys(); err != nil {
					t.Errorf("another login: %v", err)
				}
				select {
				case <-time.After(limit / 4):
				case <-stop:
					return
				}
			}
		})
		start := time.Now()
		err := card.login(t.Context(), limit)
		if took := time.Since(start); took != 4*limit {
			t.Errorf("it ended after %s", took)
		}
		if err.Error() != "the SSH agent did not answer within 40s (a key on a token waits for a touch): context deadline exceeded" {
			t.Errorf("got %v", err)
		}
	})
}

// A login that waits for its turn has the time of the agent from its last answer on. What it says
// at its end is what took nearly all of that.
func TestAgentLine_WaitsForItsTurn(t *testing.T) {
	const limit = 10 * time.Second
	const touch, behind = "the SSH agent did not answer within 10s (a key on a token waits for a touch): ", "the SSH agent still had the questions of other logins, and gave no answer within 10s: "
	for _, tt := range []struct {
		name  string
		mute  bool
		turn  time.Duration // when the turn comes, 0 when it does not come
		after time.Duration
		want  string
	}{
		{"the turn and the list came, and then no touch", false, limit / 2, limit * 3 / 2, touch},
		{"the agent had the question for half of the time", true, limit / 2, limit, behind},
		{"no turn came", false, 0, limit, behind},
	} {
		t.Run(tt.name, func(t *testing.T) {
			card := newSilentCard(t, 100)
			card.mute = tt.mute
			card.round(t, func(t *testing.T) {
				release := takeTurns(t)
				if tt.turn > 0 {
					time.AfterFunc(tt.turn, release)
				}
				start := time.Now()
				err := card.login(t.Context(), limit)
				if took := time.Since(start); took != tt.after || !strings.HasPrefix(err.Error(), tt.want) {
					t.Errorf("after %s: %v", took, err)
				}
			})
		})
	}
}

// The logins of a run ask the agent over few connections, as its queue is short and other
// programs use it too.
func TestLogin_FewConnectionsToTheAgent(t *testing.T) {
	keys := newKeys(t, 40)
	a := sshtest.StartSocketAgent(t, keys...)
	a.Delay(50 * time.Millisecond) // so that the logins come together, also on a slow machine
	t.Setenv("SSH_AUTH_SOCK", a.Addr)
	most, _ := queue(t, len(keys)*2, errnoFull)
	loginAtOnce(t, time.Minute, keys)
	if n := most(); n < 2 || n > 4 {
		t.Errorf("%d connections to the agent at the same time, want some, and at most 4", n)
	}
}

// Other programs ask the agent too, so its queue can be full: the login tries again. On macOS a
// full queue refuses the connection.
func TestLogin_QueueIsFull(t *testing.T) {
	for name, errno := range map[string]syscall.Errno{"full": errnoFull, "refused": errnoRefused} {
		t.Run(name, func(t *testing.T) {
			keys := newKeys(t, 100)
			a := sshtest.StartSocketAgent(t, keys...)
			a.Delay(5 * time.Millisecond)
			t.Setenv("SSH_AUTH_SOCK", a.Addr)
			_, failed := queue(t, 2, errno)
			loginAtOnce(t, time.Minute, keys)
			if failed() == 0 {
				t.Error("the queue was never full")
			}
		})
	}
}

// A card needs some time for a signature, and an agent makes one after the other. No login loses
// its time while the agent works for the others, also when that takes longer than a login may.
func TestLogin_SlowCard(t *testing.T) {
	keys := newKeys(t, 15)
	useAgent(t, keys...).OneByOne(300 * time.Millisecond)
	loginAtOnce(t, 3*time.Second, keys)
}

// The reason of a login that ends is the question that the agent worked on, as long as that was not
// its own. A tenth of the time does not count.
func TestQuestions_WaitsFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 10 * time.Second
		q := newQuestions()
		first, second, third := &agentLine{}, &agentLine{}, &agentLine{}
		check := func(when string, l *agentLine, want error) {
			t.Helper()
			if got := q.keeps(l, limit); !errors.Is(got, want) {
				t.Errorf("%s: got %v, want %v", when, got, want)
			}
		}
		if _, got := q.waitsFor(first, false); got != nil {
			t.Errorf("no question waits for %v", got)
		}
		q.begins(first)
		q.begins(second)
		time.Sleep(limit)
		check("nobody has a connection", first, errAgentFull)
		check("nobody has a connection, and it has no turn", second, errAgentFull)
		q.refuses(errAgentRefuses)
		check("the socket refuses", first, errAgentRefuses)
		check("the socket refuses another login, and it has no turn", second, errAgentRefuses)
		q.asks(first)
		check("at the agent", first, errAgentWaits)
		check("no connection, and another question is at the agent", second, errAgentBusy)
		q.asks(second)
		time.Sleep(limit)
		check("still at the agent", first, errAgentWaits)
		check("behind the first question", second, errAgentBusy)

		// The first one gives up. Its reason stays, whatever comes after it.
		if _, got := q.waitsFor(first, true); !errors.Is(got, errAgentWaits) {
			t.Errorf("the first one ended for %v", got)
		}
		q.ended(first, false)
		check("the first one is gone", second, errAgentBusy)
		q.begins(third)
		time.Sleep(limit*9/10 - time.Millisecond)
		check("the first one is gone for less than nine tenths", second, errAgentBusy)
		time.Sleep(time.Millisecond)
		check("the first one is gone for nine tenths", second, errAgentWaits)
		if _, got := q.waitsFor(first, false); !errors.Is(got, errAgentWaits) {
			t.Errorf("later the first one ended for %v", got)
		}
		q.ended(second, true)
		check("the others are gone in this moment", third, errAgentBusy)
		time.Sleep(limit)
		check("the others are gone for long", third, errAgentFull)
		q.ended(third, false)
		if _, got := q.waitsFor(third, false); got != nil {
			t.Errorf("a question that ended waits for %v", got)
		}
	})
}

// Each answer of the agent gives the logins that wait for it their time again. A login that gives
// up is no answer.
func TestQuestions_Patience(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQuestions()
		first, second := &agentLine{patience: 10 * time.Second}, &agentLine{patience: 10 * time.Second}
		check := func(when string, l *agentLine, want time.Duration) {
			t.Helper()
			if got := q.patience(l); got != want {
				t.Errorf("%s: %s left, want %s", when, got, want)
			}
		}
		q.begins(first)
		q.asks(first)
		time.Sleep(4 * time.Second)
		q.begins(second)
		check("the first question", first, 6*time.Second)
		check("a question that came later", second, 10*time.Second)
		q.ended(first, false)
		time.Sleep(time.Second)
		check("after one that gave up", second, 9*time.Second)
		q.begins(first)
		q.asks(first)
		q.ended(first, true)
		check("after an answer to another login", second, 10*time.Second)
		time.Sleep(10 * time.Second)
		check("a question that has just ended", first, 10*time.Second)
		check("the agent is silent", second, 0)
		if waited, reason := q.waitsFor(second, false); !errors.Is(reason, errAgentFull) || waited != 10*time.Second {
			t.Errorf("it ended for %v after %s", reason, waited)
		}
		q.answered = time.Now()
		check("an answer after its end", second, 0)
	})
}

// When nobody touches a token, the login that the agent works for says so. Those behind it wait
// for another question, and none of them waits longer than for one answer. How many say what is a
// matter of TestAgentLine_AllGiveUpAtOnce.
func TestLogin_OneTouchIsMissing(t *testing.T) {
	const logins, limit = 12, 3 * time.Second
	key := sshtest.NewPrivateKey(t)
	a := useAgent(t, key)
	a.OneByOne(0)
	a.WaitForTouch(t)
	srv := sshtest.Start(t, sshtest.Options{Key: sshtest.PublicKeyOf(t, key)})
	opts := nodeOptions(srv, Login{User: "deploy", Agent: true})
	opts.Timeout = limit
	faults := make(chan error, logins)
	start := time.Now()
	for range logins {
		go func() { _, err := NewSSHConnector(opts); faults <- err }()
	}
	var touch, others int
	for range logins {
		err := within(t, 20*time.Second, func() error { return <-faults })
		switch {
		case !errors.Is(err, context.DeadlineExceeded):
			t.Errorf("got %v", err)
		case strings.Contains(err.Error(), "the SSH agent did not answer within 3s (a key on a token waits for a touch)"):
			touch++
		case strings.Contains(err.Error(), "the SSH agent still had the questions of other logins, and gave no answer within 3s"):
			others++
		default:
			t.Errorf("got %v", err)
		}
	}
	if touch == 0 || others == 0 {
		t.Errorf("%d logins say that a touch is missing, and %d that others were before them", touch, others)
	}
	if took := time.Since(start); took > 5*limit {
		t.Errorf("%d logins with an agent that stands still took %s", logins, took)
	}
}

// The time that a question may be at the agent starts with its connection, and each question of a
// login has its own.
func TestAgentLine_TimeAtTheAgent(t *testing.T) {
	inVirtualTime(t, func(t *testing.T) {
		ctx, giveUp := context.WithCancel(t.Context())
		l := &agentLine{ctx: ctx, queue: agentQueue, patience: 10 * time.Second, giveUp: giveUp}
		others := time.NewTicker(3 * time.Second)
		defer others.Stop()
		go func() {
			for {
				select {
				case <-others.C:
					other := &agentLine{}
					agentQueue.begins(other)
					agentQueue.asks(other)
					agentQueue.ended(other, true)
				case <-t.Context().Done():
					return
				}
			}
		}()
		first := make(chan struct{})
		agentQueue.begins(l)
		go l.watch(first)
		time.Sleep(25 * time.Second) // it waits for its turn
		agentQueue.asks(l)
		time.Sleep(35 * time.Second)
		agentQueue.ended(l, true)
		close(first)

		agentQueue.begins(l)
		go l.watch(t.Context().Done())
		time.Sleep(20 * time.Second)
		if err := ctx.Err(); err != nil {
			t.Fatalf("the second question had no time: %v", err)
		}
		start := time.Now()
		agentQueue.asks(l)
		defer agentQueue.ended(l, false)
		<-ctx.Done()
		if took := time.Since(start); took != 40*time.Second {
			t.Errorf("the login ended after %s", took)
		}
		if got := l.silent(context.DeadlineExceeded).Error(); got != "the SSH agent did not answer within 40s (a key on a token waits for a touch): context deadline exceeded" {
			t.Errorf("got %s", got)
		}
	})
}

// A wait that another limit ended names the agent when it was waited for. An answer of the
// machine and the end of the run have nothing to do with the agent.
func TestAgentLine_CutShort(t *testing.T) {
	refusal, waits := errors.New("the login was refused"), newAgentLine(t.Context())
	agentQueue.begins(waits)
	agentQueue.asks(waits)
	defer agentQueue.ended(waits, false)
	named := waits.cutShort(context.DeadlineExceeded)
	if got := named.Error(); got != "the SSH agent did not answer: context deadline exceeded" || !errors.Is(named, context.DeadlineExceeded) || Silent(named) {
		t.Errorf("got %q", got)
	}
	if got := waits.silent(context.DeadlineExceeded).Error(); got != named.Error() {
		t.Errorf("its patience is not over, and it says %q", got)
	}
	for _, tt := range []struct {
		name  string
		line  *agentLine
		cause error
	}{
		{"named already", waits, fmt.Errorf("the login: %w", named)},
		{"a refusal", waits, refusal},
		{"the end of the run", waits, context.Canceled},
		{"no question", newAgentLine(t.Context()), context.DeadlineExceeded},
	} {
		if got := tt.line.cutShort(tt.cause); got.Error() != tt.cause.Error() {
			t.Errorf("%s: %v", tt.name, got)
		}
	}
}

// When the time of the machine is over as the login comes to the agent, that is not asked any more,
// and it is not the reason.
func TestAgentLine_LimitWasOver(t *testing.T) {
	a := useAgent(t, sshtest.NewPrivateKey(t))
	limit := NewCountdown(0)
	over := make(chan struct{})
	limit.start(func() { close(over) })
	<-over
	l := &agentLine{ctx: t.Context(), queue: agentQueue, limits: []*Countdown{nil, limit}}
	_, err := l.keys()
	if _, blamed := errors.AsType[*agentFault](err); blamed || !errors.Is(err, context.DeadlineExceeded) || l.waitsFor() != nil {
		t.Errorf("got %v, and the login waits for %v", err, l.waitsFor())
	}
	if n := a.Accepted.Load(); n != 0 {
		t.Errorf("%d connections to the agent", n)
	}
}

// A connection to the agent that failed takes no turn from the logins after it.
func TestLogin_FailedConnectionGivesItsTurnBack(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "none"))
	for range agentQuestions + 1 {
		err := within(t, 10*time.Second, func() error {
			_, err := Login{User: "deploy", Agent: true}.Check(t.Context(), time.Now())
			return err
		})
		if err == nil || !strings.HasPrefix(err.Error(), "no SSH agent at SSH_AUTH_SOCK (") {
			t.Fatalf("got %v", err)
		}
	}
}

// closingConn calls closed when it is closed.
type closingConn struct {
	net.Conn
	closed func()
}

func (c *closingConn) Close() error {
	defer c.closed()
	return c.Conn.Close()
}

// takeTurns opens all questions to the agent that this process has at the same time, until
// release.
func takeTurns(t *testing.T) (release func()) {
	t.Helper()
	others := make([]*agentLine, agentQuestions)
	for i := range others {
		others[i] = newAgentLine(t.Context())
		agentQueue.begins(others[i])
		agentQueue.takeTurn(others[i])
		agentQueue.asks(others[i])
	}
	release = sync.OnceFunc(func() {
		for _, other := range others {
			agentQueue.ended(other, false)
			agentQueue.giveTurn()
		}
	})
	t.Cleanup(release)
	return release
}

// A login that waits for its turn goes on when it comes, and an abort ends the wait.
func TestLogin_WaitsForItsTurn(t *testing.T) {
	noGoroutinesLeft(t)
	key := sshtest.NewPrivateKey(t)
	useAgent(t, key)
	srv := sshtest.Start(t, sshtest.Options{Key: sshtest.PublicKeyOf(t, key)})
	opts := nodeOptions(srv, Login{User: "deploy", Agent: true})
	time.AfterFunc(100*time.Millisecond, takeTurns(t))
	if conn, err := NewSSHConnector(opts); err != nil {
		t.Errorf("the turn came: %v", err)
	} else {
		_ = conn.Close()
	}

	takeTurns(t)
	opts.Timeout = time.Minute
	for name, login := range map[string]func(context.Context) error{
		"node": func(ctx context.Context) error {
			opts.Context = ctx
			_, err := NewSSHConnector(opts)
			return err
		},
		"check": func(ctx context.Context) error {
			_, err := Login{User: "deploy", Agent: true}.Check(ctx, time.Now())
			return err
		},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(100*time.Millisecond, cancel)
		if err := within(t, 30*time.Second, func() error { return login(ctx) }); !errors.Is(err, context.Canceled) {
			t.Errorf("%s: an abort: %v", name, err)
		}
	}
}

// The error of a login is about the last try, as an agent that was away can come back and be
// full then.
func TestLogin_FullAfterARefusal(t *testing.T) {
	_, addr := sshtest.ListenSocket(t)
	t.Setenv("SSH_AUTH_SOCK", addr)
	dial := dialUnix
	t.Cleanup(func() { dialUnix = dial })
	errno := errnoRefused
	dialUnix = func(context.Context, string) (net.Conn, error) {
		defer func() { errno = errnoFull }()
		return nil, &net.OpError{Op: "dial", Net: "unix", Err: os.NewSyscallError("connect", errno)}
	}
	inVirtualTime(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err := Login{User: "deploy", Agent: true}.Check(ctx, time.Now())
		if errno != errnoFull || !errors.Is(err, errAgentFull) || errors.Is(err, errAgentRefuses) {
			t.Errorf("got %v", err)
		}
	})
}

// An agent whose queue is full is there: its error is not that of an agent that is away.
func TestLogin_FullAgent(t *testing.T) {
	srv := sshtest.Start(t, sshtest.Options{Key: sshtest.NewKey(t).PublicKey()})
	t.Setenv("SSH_AUTH_SOCK", sshtest.FullSocket(t))
	limit := 2 * time.Second
	want := "the SSH agent takes no connection"
	if runtime.GOOS == "darwin" { // a full queue looks like an agent that ended there
		limit, want = 10*time.Second, "refuses the connection"
	}
	for name, login := range map[string]func() error{
		"node": func() error {
			opts := nodeOptions(srv, Login{User: "deploy", Agent: true})
			opts.Timeout = limit
			_, err := NewSSHConnector(opts)
			return err
		},
		"check": func() error {
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			defer cancel()
			_, err := Login{User: "deploy", Agent: true}.Check(ctx, time.Now())
			return err
		},
	} {
		err := within(t, 20*time.Second, login)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "no SSH agent") || strings.Contains(err.Error(), "touch") {
			t.Errorf("%s: %v, want %q", name, err, want)
		}
		if name == "node" && Silent(err) {
			t.Errorf("the node is silent for %v", err)
		}
	}
}

// A socket whose agent ended refuses each connection for ever. That does not take the time of
// a login that has another way.
func TestLogin_AgentEnded(t *testing.T) {
	key := sshtest.NewPrivateKey(t)
	ln, addr := sshtest.ListenSocket(t)
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = ln.Close()
	if _, err := os.Lstat(addr); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSH_AUTH_SOCK", addr)
	srv := sshtest.Start(t, sshtest.Options{Key: sshtest.PublicKeyOf(t, key)})
	start := time.Now()
	opts := nodeOptions(srv, Login{User: "deploy", Agent: true, KeyData: []byte(key)})
	opts.Timeout = time.Minute
	if conn, err := NewSSHConnector(opts); err != nil {
		t.Errorf("with a key: %v", err)
	} else {
		_ = conn.Close()
	}
	_, err := Login{User: "deploy", Agent: true}.Check(t.Context(), time.Now())
	if err == nil || !strings.HasPrefix(err.Error(), errAgentRefuses.Error()+": SSH_AUTH_SOCK ("+addr+"): ") {
		t.Errorf("got %v", err)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("two logins took %s", took)
	}
}

// A Unix socket works on Windows too, and an RSA key signs with the algorithm that the server
// asks for.
func TestLogin_SocketAgent(t *testing.T) {
	key := newRSAKey(t)
	t.Setenv("SSH_AUTH_SOCK", sshtest.StartSocketAgent(t, key).Addr)
	loginAtOnce(t, time.Minute, []string{key})
}

// A key of a type that nobody knows does not hide the others.
func TestLogin_UnknownKeyInTheAgent(t *testing.T) {
	key := sshtest.NewPrivateKey(t)
	useAgent(t, key).AddUnknown()
	l := Login{User: "deploy", Agent: true}
	if _, err := l.Check(t.Context(), time.Now()); err != nil {
		t.Errorf("check: %v", err)
	}
	conn, err := NewSSHConnector(nodeOptions(sshtest.Start(t, sshtest.Options{Key: sshtest.PublicKeyOf(t, key)}), l))
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
}

// An RSA key signs with the algorithm that the login asks for. Without a flag an agent takes
// SHA-1, which servers of today refuse.
func TestAgentSigner_Algorithms(t *testing.T) {
	useAgent(t, newRSAKey(t))
	keys, err := newAgentLine(t.Context()).keys()
	if err != nil || len(keys) != 1 {
		t.Fatalf("%d keys, %v", len(keys), err)
	}
	for _, algorithm := range []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512} {
		signature, err := keys[0].SignWithAlgorithm(rand.Reader, []byte("data"), algorithm)
		if err != nil {
			t.Fatal(err)
		}
		if signature.Format != algorithm {
			t.Errorf("asked for %s, got %s", algorithm, signature.Format)
		}
		if err := keys[0].key.Verify([]byte("data"), signature); err != nil {
			t.Errorf("%s: %v", algorithm, err)
		}
	}
}

// An agent that closes the connection without an answer owes nothing any more: when the node is
// slow after that, the error does not name the agent.
func TestLogin_AgentHangsUp(t *testing.T) {
	noGoroutinesLeft(t)
	key := sshtest.NewPrivateKey(t)
	node := sshtest.Start(t, sshtest.Options{Key: sshtest.PublicKeyOf(t, key)})
	opts := nodeOptions(node, Login{User: "deploy", Agent: true, KeyData: []byte(key)})
	useAgent(t, key).HangUp(func() {})
	conn, err := NewSSHConnector(opts)
	if err != nil {
		t.Fatalf("the key alone: %v", err)
	}
	_ = conn.Close()

	thaw := make(chan func(), 1)
	useAgent(t, key).HangUp(func() { thaw <- node.Freeze() })
	opts.Timeout = 3 * time.Second
	err = within(t, 30*time.Second, func() error { _, err := NewSSHConnector(opts); return err })
	(<-thaw)()
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "agent") {
		t.Errorf("a slow node: %v", err)
	}
}

// An agent that answered owes nothing: when a login takes too long after that, its error does
// not name the agent.
func TestAgentLine_WaitsFor(t *testing.T) {
	useAgent(t, sshtest.NewPrivateKey(t))
	line := newAgentLine(t.Context())
	keys, err := line.keys()
	if err != nil || len(keys) != 1 || line.waitsFor() != nil {
		t.Fatalf("%d keys, %v, waits for %v", len(keys), err, line.waitsFor())
	}
	if _, err := keys[0].Sign(rand.Reader, []byte("data")); err != nil || line.waitsFor() != nil {
		t.Errorf("a signature: %v, waits for %v", err, line.waitsFor())
	}
}
