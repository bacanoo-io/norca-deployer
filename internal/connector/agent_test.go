// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"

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

// The logins of a run ask the agent over few connections, as its queue is short and other
// programs use it too.
func TestLogin_FewConnectionsToTheAgent(t *testing.T) {
	keys := newKeys(t, 100)
	a := sshtest.StartSocketAgent(t, keys...)
	a.Delay(150 * time.Millisecond) // so that the logins come together, also on a slow machine
	t.Setenv("SSH_AUTH_SOCK", a.Addr)
	most, _ := queue(t, len(keys)*2, errnoFull)
	loginAtOnce(t, time.Minute, keys)
	if n := most(); n > 32 {
		t.Errorf("%d connections to the agent at the same time", n)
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
			_, failed := queue(t, 4, errno)
			loginAtOnce(t, time.Minute, keys)
			if failed() == 0 {
				t.Error("the queue was never full")
			}
		})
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
	for range agentQuestions {
		agentTurns <- struct{}{}
	}
	release = sync.OnceFunc(func() {
		for range agentQuestions {
			<-agentTurns
		}
	})
	t.Cleanup(release)
	return release
}

// The time that a login waits for the logins before it is not its own, and an abort ends the
// wait.
func TestLogin_WaitsForItsTurn(t *testing.T) {
	noGoroutinesLeft(t)
	key := sshtest.NewPrivateKey(t)
	a := useAgent(t, key)
	srv := sshtest.Start(t, sshtest.Options{Key: sshtest.PublicKeyOf(t, key)})
	opts := nodeOptions(srv, Login{User: "deploy", Agent: true})
	opts.Timeout = 500 * time.Millisecond

	release := takeTurns(t)
	time.AfterFunc(3*opts.Timeout, release)
	if conn, err := NewSSHConnector(opts); err != nil {
		t.Errorf("the turn came after three times the limit: %v", err)
	} else {
		_ = conn.Close()
	}

	// The limit goes on after the wait.
	release = takeTurns(t)
	a.WaitForTouch(t)
	time.AfterFunc(opts.Timeout, release)
	err := within(t, 10*time.Second, func() error { _, err := NewSSHConnector(opts); return err })
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "waits for a touch") {
		t.Errorf("nobody touches the token after the wait: %v", err)
	}

	takeTurns(t)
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
		if err := within(t, 10*time.Second, func() error { return login(ctx) }); !errors.Is(err, context.Canceled) {
			t.Errorf("%s: an abort: %v", name, err)
		}
	}
}

// The limit of a login has the time after a wait that it had before.
func TestLimitLogin_StandsStill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, limit := limitLogin(t.Context(), 10*time.Second)
		defer limit.end()
		for range 2 {
			time.Sleep(4 * time.Second)
			limit.pause()
			time.Sleep(time.Minute)
			limit.resume()
		}
		time.Sleep(2*time.Second - time.Millisecond)
		synctest.Wait()
		if err := ctx.Err(); err != nil {
			t.Errorf("it ended early: %v", err)
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if err := context.Cause(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("after ten seconds of its own: %v", err)
		}
	})
}

// An agent whose queue is full is there: its error is not that of an agent that is away.
func TestLogin_FullAgent(t *testing.T) {
	srv := sshtest.Start(t, sshtest.Options{Key: sshtest.NewKey(t).PublicKey()})
	t.Setenv("SSH_AUTH_SOCK", sshtest.FullSocket(t))
	limit := 300 * time.Millisecond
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
	if conn, err := NewSSHConnector(opts); err != nil {
		t.Errorf("with a key: %v", err)
	} else {
		_ = conn.Close()
	}
	_, err := Login{User: "deploy", Agent: true}.Check(t.Context(), time.Now())
	if err == nil || !strings.HasPrefix(err.Error(), errAgentRefuses.Error()+": SSH_AUTH_SOCK ("+addr+"): ") {
		t.Errorf("got %v", err)
	}
	if took := time.Since(start); took > 8*time.Second {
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
	keys, err := (&agentLine{ctx: t.Context()}).keys()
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
	opts.Timeout = 500 * time.Millisecond
	err = within(t, 10*time.Second, func() error { _, err := NewSSHConnector(opts); return err })
	(<-thaw)()
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "agent") {
		t.Errorf("a slow node: %v", err)
	}
}

// An agent that answered owes nothing: when a login takes too long after that, its error does
// not name the agent.
func TestAgentLine_WaitsFor(t *testing.T) {
	useAgent(t, sshtest.NewPrivateKey(t))
	line := &agentLine{ctx: t.Context()}
	keys, err := line.keys()
	if err != nil || len(keys) != 1 || line.waitsFor() != nil {
		t.Fatalf("%d keys, %v, waits for %v", len(keys), err, line.waitsFor())
	}
	if _, err := keys[0].Sign(rand.Reader, []byte("data")); err != nil || line.waitsFor() != nil {
		t.Errorf("a signature: %v, waits for %v", err, line.waitsFor())
	}
}
