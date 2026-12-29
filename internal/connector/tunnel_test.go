// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
)

// A connection the bastion refuses (no route, a forwarding it does not
// allow) is a failure of that dial only: the session stays, and the other
// connections through it go on (doc/errors.md 5.1).
func TestTunnelKeepsTheSessionWhenTheBastionRefusesADial(t *testing.T) {
	srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, nil)
	tun, err := NewSSHTunnel(TunnelOptions{
		Host: srv.host, Port: srv.port, User: "deploy", Password: "x",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tun.Close() })

	first, err := tun.session(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, err = tun.DialContext(t.Context(), "tcp", "10.0.0.1:4646")
	var refused *ssh.OpenChannelError
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "through the bastion") {
		t.Fatalf("DialContext = %v, want the refusal of the bastion", err)
	}
	tun.mu.Lock()
	same := tun.client == first
	tun.mu.Unlock()
	if !same {
		t.Fatal("the refused dial closed the session, and every connection through it")
	}
}

// Open says why there is no session: the bastion by its name and address,
// and no secret.
func TestSSHTunnel_Open(t *testing.T) {
	noGoroutinesLeft(t)
	bastion := sshtest.Start(t, sshtest.Options{Password: "bastion-secret"})

	tun := openTunnel(t, bastion)
	for range 2 {
		if err := tun.Open(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if n := bastion.Sessions.Load(); n != 1 {
		t.Errorf("%d sessions, want 1", n)
	}

	name := "bastion us-east (" + bastion.Addr() + "): "
	err := openTunnel(t, bastion, func(o *TunnelOptions) { o.Password = "wrong-secret" }).Open(t.Context())
	if err == nil || !strings.HasPrefix(err.Error(), name) || strings.Contains(err.Error(), "wrong-secret") {
		t.Errorf("a wrong password: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close() // a port where nobody listens
	err = openTunnel(t, bastion, func(o *TunnelOptions) { o.Port = ln.Addr().(*net.TCPAddr).Port }).Open(t.Context())
	if err == nil || !strings.HasPrefix(err.Error(), "bastion us-east (") {
		t.Errorf("nobody there: %v", err)
	}
}

func TestNewSSHTunnel_KeyFromMemory(t *testing.T) {
	noGoroutinesLeft(t)
	pem := sshtest.NewPrivateKey(t)
	signer, err := ssh.ParsePrivateKey([]byte(pem))
	if err != nil {
		t.Fatal(err)
	}
	bastion := sshtest.Start(t, sshtest.Options{Key: signer.PublicKey()})
	tun := openTunnel(t, bastion, func(o *TunnelOptions) { o.Password, o.PrivateKeyData = "", []byte(pem) })
	if err := tun.Open(t.Context()); err != nil {
		t.Error(err)
	}

	_, err = NewSSHTunnel(TunnelOptions{Name: "us-east", Host: "b", User: "jump", PrivateKeyData: []byte("no key: secret-text"),
		HostKeyCallback: ssh.InsecureIgnoreHostKey()})
	if err == nil || strings.Contains(err.Error(), "secret-text") {
		t.Errorf("a broken key: %v", err)
	}
}

// A bastion that accepts the connection and says nothing: the login ends
// after the timeout, and at once with the context, also that of a caller who
// waits for the login of another one.
func TestSSHTunnel_SilentBastion(t *testing.T) {
	bastion := sshtest.Start(t, sshtest.Options{Silent: true})

	t.Run("timeout", func(t *testing.T) {
		noGoroutinesLeft(t)
		start := time.Now()
		err := openTunnel(t, bastion, func(o *TunnelOptions) { o.Timeout = 200 * time.Millisecond }).Open(t.Context())
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
			t.Errorf("after %s: %v", time.Since(start), err)
		}
	})
	t.Run("abort", func(t *testing.T) {
		noGoroutinesLeft(t)
		tun := openTunnel(t, bastion, func(o *TunnelOptions) { o.Timeout = time.Minute })
		ctx, cancel := context.WithCancel(t.Context())
		first := make(chan error, 1)
		go func() { first <- tun.Open(ctx) }()

		waiting, end := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer end()
		start := time.Now()
		if _, err := tun.DialContext(waiting, "tcp", "10.1.0.21:22"); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
			t.Errorf("the one who waits, after %s: %v", time.Since(start), err)
		}
		start = time.Now()
		cancel()
		if err := <-first; !errors.Is(err, context.Canceled) || time.Since(start) > 5*time.Second {
			t.Errorf("after %s: %v", time.Since(start), err)
		}
	})
	t.Run("close", func(t *testing.T) {
		noGoroutinesLeft(t)
		tun := openTunnel(t, bastion, func(o *TunnelOptions) { o.Timeout = time.Minute })
		first := make(chan error, 1)
		go func() { first <- tun.Open(t.Context()) }()
		for bastion.Accepted.Load() < 3 {
			time.Sleep(time.Millisecond)
		}
		start := time.Now()
		_ = tun.Close()
		if err := <-first; err == nil || time.Since(start) > 5*time.Second {
			t.Errorf("after %s: %v", time.Since(start), err)
		}
	})
}

// A closed tunnel stays closed: no late connection opens a session that
// nobody closes.
func TestSSHTunnel_Closed(t *testing.T) {
	noGoroutinesLeft(t)
	bastion := sshtest.Start(t, sshtest.Options{})
	tun := openTunnel(t, bastion)
	if err := tun.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := tun.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tun.DialContext(t.Context(), "tcp", "10.1.0.21:22"); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Errorf("DialContext = %v", err)
	}
	if n := bastion.Sessions.Load(); n != 1 {
		t.Errorf("%d sessions, want 1", n)
	}
}

// A bastion that is gone without a word answers no keepalive. The session is
// closed then, which ends what waits on it.
func TestSSHTunnel_NoAnswerToAKeepalive(t *testing.T) {
	noGoroutinesLeft(t)
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = echo.Close() })
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() })
		}
	}()
	bastion := sshtest.Start(t, sshtest.Options{Forward: func(string) (string, error) { return echo.Addr().String(), nil }})
	tun := openTunnel(t, bastion, func(o *TunnelOptions) { o.Keepalive = 50 * time.Millisecond })
	conn, err := tun.DialContext(t.Context(), "tcp", "10.1.0.21:22")
	if err != nil {
		t.Fatal(err)
	}
	// It lives as long as the bastion answers.
	time.Sleep(500 * time.Millisecond)
	if n := bastion.Sessions.Load(); n != 1 {
		t.Fatalf("%d sessions, want 1", n)
	}
	tun.mu.Lock()
	open := tun.client != nil
	tun.mu.Unlock()
	if !open {
		t.Fatal("the session of a bastion that answers was closed")
	}

	thaw := bastion.Freeze()
	defer thaw()
	ended := make(chan error, 1)
	go func() {
		_, err := conn.Read(make([]byte, 1))
		ended <- err
	}()
	select {
	case err := <-ended:
		if err == nil {
			t.Error("something was read")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the read still waits")
	}
}

// A bastion that forwards nothing is the first thing to look at.
func TestSSHTunnel_ForwardingNotAllowed(t *testing.T) {
	bastion := sshtest.Start(t, sshtest.Options{})
	_, err := openTunnel(t, bastion).DialContext(t.Context(), "tcp", "10.1.0.21:22")
	if err == nil || !strings.Contains(err.Error(), "bastion us-east") || !strings.Contains(err.Error(), "does not allow TCP forwarding") {
		t.Errorf("got %v", err)
	}
}

// The password of the bastion changes during a run, and then its session
// breaks. The new login is tried once, however many nodes ask for it: each
// try counts towards a lock-out of the user.
func TestSSHTunnel_RefusedLogin(t *testing.T) {
	start := func(t *testing.T, change ...func(*TunnelOptions)) (*sshtest.Server, *SSHTunnel) {
		noGoroutinesLeft(t)
		node := sshtest.Start(t, sshtest.Options{})
		bastion := sshtest.Start(t, sshtest.Options{Password: "bastion-secret", Forward: nodeAt("10.1.0.21:22", node)})
		tun := openTunnel(t, bastion, change...)
		if err := tun.Open(t.Context()); err != nil {
			t.Fatal(err)
		}
		return bastion, tun
	}
	keep := func(o *TunnelOptions) { o.KeepRefusal = true }
	dial := func(tun *SSHTunnel) error {
		conn, err := tun.DialContext(t.Context(), "tcp", "10.1.0.21:22")
		if err == nil {
			_ = conn.Close()
		}
		return err
	}

	t.Run("a wrong password", func(t *testing.T) {
		bastion, tun := start(t, keep)
		bastion.SetPassword("another-secret")
		bastion.Break()
		var wg sync.WaitGroup
		errs := make([]error, 50)
		for i := range errs {
			wg.Go(func() { errs[i] = dial(tun) })
		}
		wg.Wait()
		for _, err := range errs {
			if err == nil || !strings.HasPrefix(err.Error(), "bastion us-east (") || !strings.Contains(err.Error(), "unable to authenticate") {
				t.Fatalf("got %v", err)
			}
		}
		if n := bastion.Logins.Load(); n != 2 {
			t.Errorf("%d logins, want the first and one after the break", n)
		}
	})
	t.Run("another host key", func(t *testing.T) {
		known := atomic.Bool{}
		known.Store(true)
		bastion, tun := start(t, keep, func(o *TunnelOptions) {
			o.HostKeyCallback = func(string, net.Addr, ssh.PublicKey) error {
				if known.Load() {
					return nil
				}
				return errors.New("host key of the bastion changed")
			}
		})
		known.Store(false)
		bastion.Break()
		before := bastion.Accepted.Load()
		for range 3 {
			if err := dial(tun); err == nil || !strings.Contains(err.Error(), "changed") {
				t.Fatalf("got %v", err)
			}
		}
		if n := bastion.Accepted.Load() - before; n != 1 {
			t.Errorf("%d connections, want 1", n)
		}
	})
	t.Run("no answer is no refusal", func(t *testing.T) {
		bastion, tun := start(t, keep, func(o *TunnelOptions) { o.Timeout = 300 * time.Millisecond })
		thaw := bastion.Freeze()
		bastion.Break()
		if err := dial(tun); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a silent bastion: %v", err)
		}
		thaw()
		if err := dial(tun); err != nil {
			t.Errorf("the bastion is back: %v", err)
		}
	})
	t.Run("a program that runs for long", func(t *testing.T) {
		bastion, tun := start(t)
		bastion.SetPassword("another-secret")
		bastion.Break()
		if err := dial(tun); err == nil {
			t.Fatal("the wrong password was accepted")
		}
		bastion.SetPassword("bastion-secret")
		if err := dial(tun); err != nil {
			t.Errorf("the login was repaired: %v", err)
		}
	})
}

// lateContext is a context whose deadline a dial sees before the context itself says that it is over.
type lateContext struct {
	context.Context
	deadline time.Time
}

func (c lateContext) Deadline() (time.Time, bool) { return c.deadline, true }

// Two nodes behind one bastion have the same time. When it is over, the login of the first one has
// waited for the SSH agent, and the second one begins a login of its own that ends at once. That is
// the time of the agent too, and no bastion that does not answer.
func TestSSHTunnel_NextLoginAtTheDeadline(t *testing.T) {
	key := sshtest.NewPrivateKey(t)
	a := useAgent(t, key)
	bastion := sshtest.Start(t, sshtest.Options{Key: sshtest.PublicKeyOf(t, key)})
	tun := openTunnel(t, bastion, func(o *TunnelOptions) { o.Password, o.Agent = "", true })
	touch := a.WaitUntilTouched(t)
	defer touch()

	deadline := time.Now().Add(3 * time.Second)
	first := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithDeadline(t.Context(), deadline)
		defer cancel()
		first <- tun.Open(ctx)
	}()
	for tun.trying.Load() == nil {
		time.Sleep(time.Millisecond)
	}
	for name, err := range map[string]error{"second": tun.Open(lateContext{t.Context(), deadline}), "first": <-first} {
		if err == nil || !strings.Contains(err.Error(), "the SSH agent did not answer") || Silent(err) {
			t.Errorf("%s: silent %t: %v", name, Silent(err), err)
		}
	}
}

// The session of a bastion breaks, and its new login waits for the SSH agent. Each node behind the
// bastion waits for the one login, and its error names both: the bastion and what it waits for.
func TestSSHTunnel_NewLoginWaitsForTheAgent(t *testing.T) {
	key := sshtest.NewPrivateKey(t)
	a := useAgent(t, key)
	node := sshtest.Start(t, sshtest.Options{Password: "node-secret"})
	bastion := sshtest.Start(t, sshtest.Options{Key: sshtest.PublicKeyOf(t, key), Forward: nodeAt("10.1.0.21:22", node)})
	tun := openTunnel(t, bastion, func(o *TunnelOptions) { o.Password, o.Agent, o.KeepRefusal = "", true, true })
	connect := func() error {
		opts := nodeOptions(node, Login{User: "deploy", Password: "node-secret"})
		opts.Host, opts.Port, opts.Dial, opts.Timeout = "10.1.0.21", 22, tun.DialContext, 3*time.Second
		conn, err := NewSSHConnector(opts)
		if err == nil {
			_ = conn.Close()
		}
		return err
	}
	if err := connect(); err != nil {
		t.Fatal(err)
	}
	touch := a.WaitUntilTouched(t)
	bastion.Break()

	var wg sync.WaitGroup
	errs := make([]error, 5)
	for i := range errs {
		wg.Go(func() { errs[i] = connect() })
	}
	wg.Wait()
	for _, err := range errs {
		want := "bastion us-east (" + bastion.Addr() + "): "
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "the SSH agent did not answer") {
			t.Errorf("got %v", err)
		}
		if !errors.Is(err, context.DeadlineExceeded) || Silent(err) {
			t.Errorf("deadline %t, silent %t: %v", errors.Is(err, context.DeadlineExceeded), Silent(err), err)
		}
	}

	// It was no refusal, so the next login is a new one.
	touch()
	if err := connect(); err != nil {
		t.Error(err)
	}

	// A bastion that is slow itself has nothing to do with the agent.
	thaw := bastion.Freeze()
	defer thaw()
	bastion.Break()
	if err := connect(); err == nil || strings.Contains(err.Error(), "agent") {
		t.Errorf("got %v", err)
	}
}
