// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// execFunc answers an exec request of the test SSH server: the command line
// as the client sent it and its stdin; it returns the output and the exit
// status.
type execFunc func(cmd string, stdin []byte) (stdout, stderr string, status uint32)

// testSSHServer is an SSH server in the test process: it accepts any
// password, answers exec requests with exec and serves SFTP from memory.
type testSSHServer struct {
	host string
	port int
}

// startSSHServer starts a test SSH server with the given host keys.
func startSSHServer(t *testing.T, hostKeys []ssh.Signer, run execFunc) *testSSHServer {
	t.Helper()
	return startSSHServerWith(t, hostKeys, run, func(ch io.ReadWriteCloser) { serveFiles(ch, sftp.InMemHandler()) })
}

// serveFiles is the SFTP server of a session.
func serveFiles(ch io.ReadWriteCloser, files sftp.Handlers) {
	srv := sftp.NewRequestServer(ch, files)
	_ = srv.Serve()
	_ = srv.Close()
}

// startSSHServerFS starts a test SSH server whose SFTP serves the file
// system of this machine (a POSIX system), as the SFTP server of a node does
// for root.
func startSSHServerFS(t *testing.T, run execFunc) *testSSHServer {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX paths and modes")
	}
	return startSSHServerWith(t, []ssh.Signer{hostKey(t, "ed25519")}, run, func(ch io.ReadWriteCloser) {
		srv, err := sftp.NewServer(ch)
		if err == nil {
			_ = srv.Serve()
			_ = srv.Close()
		}
	})
}

// startSSHServerWith starts a test SSH server whose SFTP sessions are those of serve.
func startSSHServerWith(t *testing.T, hostKeys []ssh.Signer, run execFunc, serve func(io.ReadWriteCloser)) *testSSHServer {
	t.Helper()
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil },
	}
	for _, k := range hostKeys {
		cfg.AddHostKey(k)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveSSHConn(c, cfg, run, serve)
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return &testSSHServer{host: "127.0.0.1", port: addr.Port}
}

func serveSSHConn(c net.Conn, cfg *ssh.ServerConfig, run execFunc, serve func(io.ReadWriteCloser)) {
	sconn, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		_ = c.Close()
		return
	}
	defer sconn.Close()
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "session" {
			_ = nc.Reject(ssh.UnknownChannelType, "only sessions")
			continue
		}
		ch, chReqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go serveSSHSession(ch, chReqs, run, serve)
	}
}

func serveSSHSession(ch ssh.Channel, reqs <-chan *ssh.Request, run execFunc, serve func(io.ReadWriteCloser)) {
	defer ch.Close()
	for req := range reqs {
		switch req.Type {
		case "exec":
			var p struct{ Command string }
			if err := ssh.Unmarshal(req.Payload, &p); err != nil {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			stdin, _ := io.ReadAll(ch)
			stdout, stderr, status := run(p.Command, stdin)
			_, _ = io.WriteString(ch, stdout)
			_, _ = io.WriteString(ch.Stderr(), stderr)
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
			return
		case "subsystem":
			_ = req.Reply(true, nil)
			serve(ch)
			return
		default:
			_ = req.Reply(false, nil)
		}
	}
}

// connect opens a connector to the server as a user that is not root, with
// sudo without a password when become is set.
func (s *testSSHServer) connect(t *testing.T, become bool, cb ssh.HostKeyCallback) *SSHConnector {
	t.Helper()
	conn, err := s.dial(become, cb)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func (s *testSSHServer) dial(become bool, cb ssh.HostKeyCallback) (*SSHConnector, error) {
	if cb == nil {
		cb = ssh.InsecureIgnoreHostKey()
	}
	return NewSSHConnector(SSHOptions{
		Host: s.host, Port: s.port, User: "deploy", Password: "x", Become: become,
		HostKeyCallback: cb, Timeout: 10 * time.Second,
	})
}

// shellExec runs the commands of the connector in sh on this machine, as
// sudo would on a node (the sudo prefix is dropped): the commands meet a
// real shell and file system. It needs a POSIX system.
func shellExec(t *testing.T) execFunc {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the commands run in sh")
	}
	return func(cmd string, stdin []byte) (string, string, uint32) {
		for _, prefix := range []string{"sudo -n -- ", "sudo -S -p '' -- ", "doas -n -- "} {
			cmd = strings.TrimPrefix(cmd, prefix)
		}
		c := exec.Command("sh", "-c", cmd)
		c.Stdin = strings.NewReader(string(stdin))
		var stdout, stderr strings.Builder
		c.Stdout, c.Stderr = &stdout, &stderr
		status := uint32(0)
		if err := c.Run(); err != nil {
			status = 1
			if ee, ok := errors.AsType[*exec.ExitError](err); ok {
				status = uint32(ee.ExitCode())
			}
		}
		return stdout.String(), stderr.String(), status
	}
}

// hostKey makes a host key of a type: ed25519 or ecdsa.
func hostKey(t *testing.T, kind string) ssh.Signer {
	t.Helper()
	var key any
	var err error
	switch kind {
	case "ed25519":
		_, key, err = ed25519.GenerateKey(rand.Reader)
	case "ecdsa":
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	default:
		t.Fatalf("key type %q", kind)
	}
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// knownHostsLine is the known_hosts line of the server's key.
func (s *testSSHServer) knownHostsLine(key ssh.PublicKey) string {
	return "[" + s.host + "]:" + strconv.Itoa(s.port) + " " + string(ssh.MarshalAuthorizedKey(key))
}
