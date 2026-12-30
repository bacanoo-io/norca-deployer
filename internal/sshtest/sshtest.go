// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package sshtest has an SSH server for the tests of the packages that
// connect to nodes: a node that runs commands and keeps files in memory, and
// a bastion that forwards connections. It can also behave badly: accept a
// connection and stay silent, stop answering, or break its sessions.
package sshtest

import (
	"bytes"
	"cmp"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// Options are what a server does.
type Options struct {
	// Host is the address of this machine on which it listens, for a test with
	// nodes of different addresses. Without it that is 127.0.0.1.
	Host string
	// Password is the password it takes, Key the public key, and Keys are more of
	// them. With none of them, and without UserCA, it takes every password.
	Password string
	Key      ssh.PublicKey
	Keys     []ssh.PublicKey
	// UserCA is a CA for logins: the server takes a user certificate that it signed,
	// that is valid now, and that names the user of the login, or Principal.
	UserCA ssh.PublicKey
	// Principal is a name of a certificate that the server maps to each user, as OpenSSH
	// does with AuthorizedPrincipalsFile.
	Principal string
	// MaxAuthTries is that of ssh.ServerConfig. A client can offer twice as many wrong
	// keys before the server ends the connection.
	MaxAuthTries int
	// HostKeys are the keys it shows. Without them it makes one.
	HostKeys []ssh.Signer
	// Exec answers a command.
	Exec func(cmd string, stdin []byte) (stdout, stderr string, status uint32)
	// Files answers the SFTP requests. Without it the server keeps files in
	// memory, without their modes.
	Files *sftp.Handlers
	// Forward says where an address that a client asks for is, so that a
	// test can use the addresses of a private network. An error refuses the
	// connection. Without Forward the server forwards nothing.
	Forward func(addr string) (string, error)
	// Silent accepts connections and never says a word.
	Silent bool
	// NoSFTP accepts the SFTP subsystem and never answers in it.
	NoSFTP bool
}

// Server is a running server.
type Server struct {
	Host string
	Port int
	// Accepted counts the connections, Logins the tries to log in with a
	// password or a key, Sessions the logins that succeeded, and Forwarded
	// the connections that were asked for through it.
	Accepted, Logins, Sessions, Forwarded atomic.Int32

	opts  Options
	files sftp.Handlers
	ln    net.Listener

	mu       sync.Mutex
	password string
	keys     []ssh.PublicKey
	tried    []string
	conns    map[*gate]struct{}
	frozen   chan struct{} // closed when the server goes on; nil: it runs
	closed   bool
}

// Start starts a server on this machine, which ends with the test.
func Start(t testing.TB, opts Options) *Server {
	t.Helper()

	if len(opts.HostKeys) == 0 {
		opts.HostKeys = []ssh.Signer{NewKey(t)}
	}

	host := cmp.Or(opts.Host, "127.0.0.1")

	ln, err := net.Listen("tcp", net.JoinHostPort(host, "0")) //nolint:noctx // a server of a test, which its end closes
	if err != nil {
		t.Fatal(err)
	}

	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("address %v", ln.Addr())
	}

	files := opts.Files
	if files == nil {
		inMemory := sftp.InMemHandler()
		files = &inMemory
	}

	s := &Server{Host: host, Port: addr.Port, opts: opts, password: opts.Password,
		files: *files, ln: ln, conns: map[*gate]struct{}{}}

	t.Cleanup(func() {
		_ = ln.Close()

		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		s.Break()
	})

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}

			s.Accepted.Add(1)

			g := &gate{Conn: c, s: s, done: make(chan struct{})}
			if !s.add(g) {
				_ = g.Close()

				continue
			}

			go s.serve(g)
		}
	}()

	return s
}

// Addr is the address of the server.
func (s *Server) Addr() string { return net.JoinHostPort(s.Host, strconv.Itoa(s.Port)) }

// HostKey is the first key that the server shows.
func (s *Server) HostKey() ssh.PublicKey { return s.opts.HostKeys[0].PublicKey() }

// SetPassword changes the password for the logins that follow, as an
// administrator does while a client works.
func (s *Server) SetPassword(password string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.password = password
}

// AddKey lets one more key in, beside what the options say, for the logins that follow.
func (s *Server) AddKey(key ssh.PublicKey) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.keys = append(s.keys, key)
}

// Tried are the logins that were tried, in their order: "password", or the fingerprint of
// the key or of the certificate (ssh.FingerprintSHA256).
func (s *Server) Tried() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.tried)
}

func (s *Server) try(what string) {
	s.Logins.Add(1)

	s.mu.Lock()
	defer s.mu.Unlock()

	s.tried = append(s.tried, what)
}

// Open is the number of connections that are open now.
func (s *Server) Open() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.conns)
}

// Stop makes the server refuse new connections. Those that are open stay.
func (s *Server) Stop() { _ = s.ln.Close() }

// Break closes the connections that are open. New ones are accepted.
func (s *Server) Break() {
	s.mu.Lock()
	conns := s.conns
	s.conns = map[*gate]struct{}{}
	s.mu.Unlock()

	for c := range conns {
		_ = c.Close()
	}
}

// Freeze makes the server stop reading and writing, as a machine does that
// is gone without a word: its connections stay open. The function that it
// returns lets it go on.
func (s *Server) Freeze() (thaw func()) {
	s.mu.Lock()
	defer s.mu.Unlock()

	frozen := make(chan struct{})
	s.frozen = frozen

	return sync.OnceFunc(func() {
		s.mu.Lock()
		s.frozen = nil
		s.mu.Unlock()
		close(frozen)
	})
}

func (s *Server) add(c *gate) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return false
	}

	s.conns[c] = struct{}{}

	return true
}

func (s *Server) remove(c *gate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, c)
}

// gate is a connection that waits while the server is frozen.
type gate struct {
	net.Conn
	s    *Server
	once sync.Once
	done chan struct{}
}

func (g *gate) wait() {
	g.s.mu.Lock()
	frozen := g.s.frozen
	g.s.mu.Unlock()

	if frozen == nil {
		return
	}

	select {
	case <-frozen:
	case <-g.done:
	}
}

func (g *gate) Read(b []byte) (int, error) {
	n, err := g.Conn.Read(b)
	g.wait()

	return n, err
}

func (g *gate) Write(b []byte) (int, error) {
	g.wait()

	return g.Conn.Write(b)
}

func (g *gate) Close() error {
	g.once.Do(func() { close(g.done) })

	return g.Conn.Close()
}

func (s *Server) config() *ssh.ServerConfig {
	cfg := &ssh.ServerConfig{
		MaxAuthTries: s.opts.MaxAuthTries,
		// This runs before the server tells the client that it is logged in. A
		// count after the handshake can come later than what the client does next.
		AuthLogCallback: func(_ ssh.ConnMetadata, _ string, err error) {
			if err == nil {
				s.Sessions.Add(1)
			}
		},
	}
	keys := s.opts.Keys
	if s.opts.Key != nil {
		keys = append(slices.Clone(keys), s.opts.Key)
	}

	if s.opts.Password != "" || len(keys) == 0 && s.opts.UserCA == nil {
		cfg.PasswordCallback = func(_ ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
			s.try("password")

			s.mu.Lock()
			want := s.password
			s.mu.Unlock()

			if want != "" && string(password) != want {
				return nil, errors.New("wrong password")
			}

			return &ssh.Permissions{}, nil
		}
	}

	s.mu.Lock()
	keys = slices.Concat(keys, s.keys)
	s.mu.Unlock()

	if len(keys) > 0 || s.opts.UserCA != nil {
		certificates := ssh.CertChecker{
			IsUserAuthority: func(ca ssh.PublicKey) bool { return s.opts.UserCA != nil && sameKey(ca, s.opts.UserCA) },
			UserKeyFallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
				if !slices.ContainsFunc(keys, func(k ssh.PublicKey) bool { return sameKey(key, k) }) {
					return nil, errors.New("unknown key")
				}

				return &ssh.Permissions{}, nil
			},
		}
		cfg.PublicKeyCallback = func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			s.try(ssh.FingerprintSHA256(key))

			if s.opts.Principal != "" {
				conn = asUser{conn, s.opts.Principal}
			}

			return certificates.Authenticate(conn, key)
		}
	}

	for _, k := range s.opts.HostKeys {
		cfg.AddHostKey(k)
	}

	return cfg
}

// asUser is a login with the name of another user.
type asUser struct {
	ssh.ConnMetadata

	user string
}

func (u asUser) User() string { return u.user }

func sameKey(a, b ssh.PublicKey) bool { return bytes.Equal(a.Marshal(), b.Marshal()) }

func (s *Server) serve(c *gate) {
	defer s.remove(c)
	defer c.Close()

	if s.opts.Silent {
		_, _ = io.Copy(io.Discard, c)

		return
	}

	conn, chans, reqs, err := ssh.NewServerConn(c, s.config())
	if err != nil {
		return
	}
	defer conn.Close()

	go func() {
		// A keepalive of a client wants an answer.
		for req := range reqs {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}()

	for nc := range chans {
		switch nc.ChannelType() {
		case "session":
			if ch, chReqs, err := nc.Accept(); err == nil {
				go s.session(ch, chReqs)
			}
		case "direct-tcpip":
			go s.forward(nc)
		default:
			_ = nc.Reject(ssh.UnknownChannelType, "only sessions and forwarding")
		}
	}
}

// forward connects a client to the address that it asks for.
func (s *Server) forward(nc ssh.NewChannel) {
	s.Forwarded.Add(1)

	var to struct {
		Addr       string
		Port       uint32
		OriginAddr string
		OriginPort uint32
	}
	if err := ssh.Unmarshal(nc.ExtraData(), &to); err != nil {
		_ = nc.Reject(ssh.ConnectionFailed, "no address")

		return
	}

	if s.opts.Forward == nil {
		_ = nc.Reject(ssh.Prohibited, "open failed")

		return
	}

	addr, err := s.opts.Forward(net.JoinHostPort(to.Addr, strconv.Itoa(int(to.Port))))
	if refused, ok := errors.AsType[*ssh.OpenChannelError](err); ok {
		_ = nc.Reject(refused.Reason, refused.Message)

		return
	}
	if err != nil {
		_ = nc.Reject(ssh.ConnectionFailed, err.Error())

		return
	}

	node, err := net.Dial("tcp", addr) //nolint:noctx // the server of a test on this machine
	if err != nil {
		_ = nc.Reject(ssh.ConnectionFailed, "connect failed")

		return
	}
	defer node.Close()

	ch, reqs, err := nc.Accept()
	if err != nil {
		return
	}
	defer ch.Close()

	go ssh.DiscardRequests(reqs)

	// The end of either side ends both, as the close of a channel does at a
	// real server.
	done := make(chan struct{}, 2)

	go func() { _, _ = io.Copy(node, ch); done <- struct{}{} }()
	go func() { _, _ = io.Copy(ch, node); done <- struct{}{} }()
	<-done
}

func (s *Server) session(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()

	for req := range reqs {
		switch req.Type {
		case "exec":
			var p struct{ Command string }
			if err := ssh.Unmarshal(req.Payload, &p); err != nil || s.opts.Exec == nil {
				_ = req.Reply(false, nil)

				continue
			}

			_ = req.Reply(true, nil)
			stdin, _ := io.ReadAll(ch)
			stdout, stderr, status := s.opts.Exec(p.Command, stdin)
			_, _ = io.WriteString(ch, stdout)
			_, _ = io.WriteString(ch.Stderr(), stderr)
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))

			return
		case "subsystem":
			_ = req.Reply(true, nil)

			if s.opts.NoSFTP {
				_, _ = io.Copy(io.Discard, ch)

				return
			}

			srv := sftp.NewRequestServer(ch, s.files)
			_ = srv.Serve()
			_ = srv.Close()

			return
		default:
			_ = req.Reply(false, nil)
		}
	}
}

// NewKey makes a key, for a host or for a login.
func NewKey(t testing.TB) ssh.Signer {
	t.Helper()

	signer, err := ssh.ParsePrivateKey([]byte(NewPrivateKey(t)))
	if err != nil {
		t.Fatal(err)
	}

	return signer
}

// NewPrivateKey makes a private key without a passphrase, as a key file has
// it.
func NewPrivateKey(t testing.TB) string {
	t.Helper()

	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}

	return string(pem.EncodeToMemory(block))
}

// KnownHostsLine is the line of a known_hosts file with a key for a host, as
// the file writes it ("10.0.0.1" or "[10.0.0.1]:2222").
func KnownHostsLine(host string, key ssh.PublicKey) string {
	return host + " " + string(ssh.MarshalAuthorizedKey(key))
}
