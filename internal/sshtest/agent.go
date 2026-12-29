// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package sshtest

import (
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// Agent is an SSH agent with keys in memory.
type Agent struct {
	// Addr is its address, as SSH_AUTH_SOCK has it: a named pipe on Windows, and a Unix
	// socket elsewhere.
	Addr string
	// Accepted counts the connections, and Open those that are open now.
	Accepted, Open atomic.Int32

	keys agent.ExtendedAgent
	// touch is closed when the agent signs again, and nil when it does not wait.
	touch atomic.Pointer[chan struct{}]
	// refused are the keys that the agent does not sign with, and refuses says that they are
	// all.
	refused []ssh.PublicKey
	refuses bool
	// unknown says that the agent also has a key of a type that nobody knows.
	unknown bool
	// hangsUp is not nil when the agent closes each connection without an answer, and it runs
	// before that. It is atomic, as a connection that nobody read from orders nothing between
	// the test and the agent.
	hangsUp atomic.Pointer[func()]
	// delay is how long the agent takes for an answer.
	delay time.Duration
	// oneByOne says that a question waits until the one before it has its answer, which holds
	// working. A signature takes the time signing then.
	oneByOne bool
	signing  time.Duration
	working  sync.Mutex
}

// StartAgent starts an agent with a random address, which ends with the test. It has the
// private keys, in the form of NewPrivateKey.
func StartAgent(t testing.TB, privateKeys ...string) *Agent {
	t.Helper()

	ln, addr := listenAgent(t)

	return startAgent(t, ln, addr, privateKeys)
}

// StartSocketAgent is StartAgent with a Unix socket on Windows too.
func StartSocketAgent(t testing.TB, privateKeys ...string) *Agent {
	t.Helper()

	ln, addr := ListenSocket(t)

	return startAgent(t, ln, addr, privateKeys)
}

func startAgent(t testing.TB, ln net.Listener, addr string, privateKeys []string) *Agent {
	t.Helper()

	a := newAgent(t)
	for _, key := range privateKeys {
		a.Add(t, key, nil)
	}

	a.Addr = addr
	a.serve(t, ln, a.answer)

	return a
}

// answer answers the questions of a connection.
func (a *Agent) answer(c net.Conn) {
	if before := a.hangsUp.Load(); before != nil {
		(*before)()

		return
	}

	_ = agent.ServeAgent(testAgent{a.keys, a}, c)
}

// StartSilentAgent starts an agent that accepts connections and never answers.
func StartSilentAgent(t testing.TB) *Agent {
	t.Helper()

	a := newAgent(t)
	ln, addr := listenAgent(t)
	a.Addr = addr
	a.serve(t, ln, func(c net.Conn) { _, _ = io.Copy(io.Discard, c) })

	return a
}

func newAgent(t testing.TB) *Agent {
	t.Helper()

	keys, ok := agent.NewKeyring().(agent.ExtendedAgent)
	if !ok {
		t.Fatal("the keyring signs without flags")
	}

	return &Agent{keys: keys}
}

// WaitForTouch makes the agent wait before each signature until the test ends, as one with a
// key on a token does until somebody touches it.
func (a *Agent) WaitForTouch(t testing.TB) {
	t.Helper()
	a.WaitUntilTouched(t)
}

// WaitUntilTouched is WaitForTouch until the test calls touch.
func (a *Agent) WaitUntilTouched(t testing.TB) (touch func()) {
	t.Helper()

	touched := make(chan struct{})
	a.touch.Store(&touched)

	touch = sync.OnceFunc(func() {
		a.touch.Store(nil)
		close(touched)
	})
	t.Cleanup(touch)

	return touch
}

// RefuseToSign makes the agent refuse each signature with these keys, as when a touch does not
// come or a token is not there. Without a key it refuses all. Call it before the first question.
func (a *Agent) RefuseToSign(keys ...ssh.PublicKey) { a.refused, a.refuses = keys, len(keys) == 0 }

// AddUnknown adds a key of a type that nobody knows. Call it before the first question.
func (a *Agent) AddUnknown() { a.unknown = true }

// Delay makes the agent take some time for each answer. Call it before the first question.
func (a *Agent) Delay(d time.Duration) { a.delay = d }

// OneByOne makes the agent answer one question after the other, as ssh-agent does, and take some
// time for each signature, as a card does. Call it before the first question.
func (a *Agent) OneByOne(signature time.Duration) { a.oneByOne, a.signing = true, signature }

// work waits until the agent has answered the questions before, if it is OneByOne.
func (a *Agent) work() (done func()) {
	if !a.oneByOne {
		return func() {}
	}

	a.working.Lock()

	return a.working.Unlock
}

// HangUp makes the agent close each connection without an answer, and run before ahead of that.
// Call it before the first question.
func (a *Agent) HangUp(before func()) { a.hangsUp.Store(&before) }

// testAgent has the keys of an agent, and does what the methods of Agent say.
type testAgent struct {
	agent.ExtendedAgent

	of *Agent
}

func (w testAgent) List() ([]*agent.Key, error) {
	defer w.of.work()()

	time.Sleep(w.of.delay)

	keys, err := w.ExtendedAgent.List()
	if w.of.unknown {
		const format = "key-of-tomorrow@example.com"

		blob := ssh.Marshal(struct{ Format, Rest string }{format, "a key"})
		keys = slices.Insert(keys, 0, &agent.Key{Format: format, Blob: blob, Comment: "unknown"})
	}

	return keys, err
}

func (w testAgent) SignWithFlags(key ssh.PublicKey, data []byte, flags agent.SignatureFlags) (*ssh.Signature, error) {
	defer w.of.work()()

	time.Sleep(w.of.delay + w.of.signing)

	if touch := w.of.touch.Load(); touch != nil {
		<-*touch
	}

	if w.of.refuses || slices.ContainsFunc(w.of.refused, func(k ssh.PublicKey) bool { return sameKey(k, key) }) {
		return nil, errors.New("no touch")
	}

	return w.ExtendedAgent.SignWithFlags(key, data, flags)
}

// Add adds a private key, with a certificate for it if that is not nil.
func (a *Agent) Add(t testing.TB, privateKey string, cert *ssh.Certificate) {
	t.Helper()

	key, err := ssh.ParseRawPrivateKey([]byte(privateKey))
	if err != nil {
		t.Fatal(err)
	}

	if err := a.keys.Add(agent.AddedKey{PrivateKey: key, Certificate: cert}); err != nil {
		t.Fatal(err)
	}
}

// Lock locks the agent: it then says that it has no key.
func (a *Agent) Lock(t testing.TB) {
	t.Helper()

	if err := a.keys.Lock([]byte("a passphrase of the test")); err != nil {
		t.Fatal(err)
	}
}

// serve answers each connection with answer, until the test ends.
func (a *Agent) serve(t testing.TB, ln net.Listener, answer func(net.Conn)) {
	t.Helper()

	var (
		mu    sync.Mutex
		conns []net.Conn
		ended bool
	)

	t.Cleanup(func() {
		_ = ln.Close()

		mu.Lock()
		defer mu.Unlock()

		ended = true
		for _, c := range conns {
			_ = c.Close()
		}
	})

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}

			mu.Lock()
			conns = append(conns, c)
			late := ended
			mu.Unlock()

			if late {
				_ = c.Close()

				return
			}

			a.Accepted.Add(1)
			a.Open.Add(1)

			go func() {
				defer a.Open.Add(-1)
				defer c.Close()

				answer(c)
			}()
		}
	}()
}

// NewCertificate makes a certificate of a CA for a key: for the login of a user, from an hour
// ago until an hour from now, with the extensions that a shell and a bastion want. change can
// make something else of it, before the CA signs it.
func NewCertificate(t testing.TB, ca ssh.Signer, key ssh.PublicKey, user string, change ...func(*ssh.Certificate)) *ssh.Certificate {
	t.Helper()

	cert := &ssh.Certificate{Key: key, CertType: ssh.UserCert, KeyId: "a login of the test", ValidPrincipals: []string{user},
		Extensions: map[string]string{"permit-port-forwarding": "", "permit-pty": ""}}
	ValidFor(time.Now().Add(-time.Hour), time.Now().Add(time.Hour))(cert)

	for _, c := range change {
		c(cert)
	}

	if err := cert.SignCert(rand.Reader, ca); err != nil {
		t.Fatal(err)
	}

	return cert
}

// ValidFor sets from when until when a certificate is valid.
func ValidFor(from, until time.Time) func(*ssh.Certificate) {
	return func(c *ssh.Certificate) {
		c.ValidAfter, c.ValidBefore = uint64(from.Unix()), uint64(until.Unix()) //nolint:gosec // G115: a time of a test is after 1970
	}
}

// PublicKeyOf is the public key of a private key, in the form of NewPrivateKey.
func PublicKeyOf(t testing.TB, privateKey string) ssh.PublicKey {
	t.Helper()

	signer, err := ssh.ParsePrivateKey([]byte(privateKey))
	if err != nil {
		t.Fatal(err)
	}

	return signer.PublicKey()
}

// PublicKeyFile is the text of the file of a public key or of a certificate.
func PublicKeyFile(key ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) + " a comment\n"
}

// ListenSocket listens at a Unix socket with a random name, which goes with the test. Windows
// has such sockets too.
func ListenSocket(t testing.TB) (ln net.Listener, addr string) {
	t.Helper()

	addr = newSocketPath(t)

	ln, err := net.Listen("unix", addr) //nolint:noctx // a socket of a test, which its end closes
	if err != nil {
		t.Fatal(err)
	}

	return ln, addr
}

// FullSocket is a Unix socket where somebody listens and takes no connection, and whose queue
// is full. It ends with the test.
func FullSocket(t testing.TB) (addr string) {
	t.Helper()

	addr = newSocketPath(t)
	listenWithoutAccept(t, addr)

	for range 100 {
		c, err := net.DialTimeout("unix", addr, time.Second) //nolint:noctx // the end of the test closes it
		if err != nil {
			return addr
		}

		t.Cleanup(func() { _ = c.Close() })
	}

	t.Fatal("the queue of the socket takes 100 connections")

	return ""
}

func newSocketPath(t testing.TB) string {
	t.Helper()

	// A path in t.TempDir can be too long for a socket.
	dir, err := os.MkdirTemp("", "agent")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	return filepath.Join(dir, "s")
}
