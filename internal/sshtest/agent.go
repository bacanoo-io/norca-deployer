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
	// refuses says that the agent signs nothing.
	refuses atomic.Bool
}

// StartAgent starts an agent with a random address, which ends with the test. It has the
// private keys, in the form of NewPrivateKey.
func StartAgent(t testing.TB, privateKeys ...string) *Agent {
	t.Helper()

	a := newAgent(t)
	for _, key := range privateKeys {
		a.Add(t, key, nil)
	}

	a.Addr = a.serve(t, func(c net.Conn) { _ = agent.ServeAgent(waitingAgent{a.keys, a}, c) })

	return a
}

// StartSilentAgent starts an agent that accepts connections and never answers.
func StartSilentAgent(t testing.TB) *Agent {
	t.Helper()

	a := newAgent(t)
	a.Addr = a.serve(t, func(c net.Conn) { _, _ = io.Copy(io.Discard, c) })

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

	touch := make(chan struct{})
	a.touch.Store(&touch)
	t.Cleanup(func() { close(touch) })
}

// RefuseToSign makes the agent refuse each signature, as when a touch does not come.
func (a *Agent) RefuseToSign() { a.refuses.Store(true) }

// waitingAgent has the keys of an agent, and does what WaitForTouch and RefuseToSign say.
type waitingAgent struct {
	agent.ExtendedAgent

	of *Agent
}

func (w waitingAgent) SignWithFlags(key ssh.PublicKey, data []byte, flags agent.SignatureFlags) (*ssh.Signature, error) {
	if touch := w.of.touch.Load(); touch != nil {
		<-*touch
	}

	if w.of.refuses.Load() {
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
func (a *Agent) serve(t testing.TB, answer func(net.Conn)) (addr string) {
	t.Helper()

	ln, addr := listenAgent(t)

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

	return addr
}

// NewCertificate makes a certificate of a CA for a key: for the login of a user, from an hour
// ago until an hour from now. change can make something else of it, before the CA signs it.
func NewCertificate(t testing.TB, ca ssh.Signer, key ssh.PublicKey, user string, change ...func(*ssh.Certificate)) *ssh.Certificate {
	t.Helper()

	cert := &ssh.Certificate{Key: key, CertType: ssh.UserCert, KeyId: "a login of the test", ValidPrincipals: []string{user}}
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

	// A path in t.TempDir can be too long for a socket.
	dir, err := os.MkdirTemp("", "agent")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	addr = filepath.Join(dir, "s")

	ln, err = net.Listen("unix", addr) //nolint:noctx // a socket of a test, which its end closes
	if err != nil {
		t.Fatal(err)
	}

	return ln, addr
}
