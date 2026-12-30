// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
)

// agentAddr is the address of a server on the node, as the node knows it.
const agentAddr = "127.0.0.1:4646"

// echoServer answers each line with the same line, until the client ends.
func echoServer(t *testing.T) (addr string) {
	t.Helper()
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
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	return ln.Addr().String()
}

// closedPort is an address of this machine where nobody listens.
func closedPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
	return ln.Addr().String()
}

// forwardingNode is a node whose agent is at addr on this machine.
func forwardingNode(t *testing.T, addr string) *sshtest.Server {
	t.Helper()
	return sshtest.Start(t, sshtest.Options{Forward: func(asked string) (string, error) {
		if asked != agentAddr {
			return "", errors.New("no route to host " + asked)
		}
		return addr, nil
	}})
}

func connectTo(t *testing.T, node *sshtest.Server, change ...func(*SSHOptions)) *SSHConnector {
	t.Helper()
	opts := SSHOptions{Host: node.Host, Port: node.Port, User: "root", Password: "x",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second}
	for _, c := range change {
		c(&opts)
	}
	conn, err := NewSSHConnector(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// client is a connection to a forwarded port.
type client struct {
	net.Conn
	r *bufio.Reader
}

func dialLocal(t *testing.T, addr string) *client {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	return &client{c, bufio.NewReader(c)}
}

func (c *client) ask(line string) (string, error) {
	if _, err := io.WriteString(c, line+"\n"); err != nil {
		return "", err
	}
	answer, err := c.r.ReadString('\n')
	return strings.TrimSuffix(answer, "\n"), err
}

func TestSSHConnector_Forward(t *testing.T) {
	noGoroutinesLeft(t)
	conn := connectTo(t, forwardingNode(t, echoServer(t)))
	local, stop, err := conn.Forward(t.Context(), agentAddr)
	if err != nil {
		t.Fatal(err)
	}
	if host, _, err := net.SplitHostPort(local); err != nil || host != "127.0.0.1" {
		t.Errorf("listens on %s: other machines could use the port", local)
	}

	// Two at once: the answers do not mix, and the end of one leaves the other.
	first, second := dialLocal(t, local), dialLocal(t, local)
	for i := range 3 {
		for name, c := range map[string]*client{"first": first, "second": second} {
			want := fmt.Sprintf("%s %d", name, i)
			if got, err := c.ask(want); err != nil || got != want {
				t.Fatalf("got %q, %v, want %q", got, err, want)
			}
		}
	}
	_ = first.Close()
	if got, err := second.ask("still there"); err != nil || got != "still there" {
		t.Errorf("after the end of the other one: %q, %v", got, err)
	}

	stop()
	stop() // a second call does nothing
	if _, err := second.ask("after the end"); err == nil {
		t.Error("the open connection goes on after stop")
	}
	if c, err := net.Dial("tcp", local); err == nil {
		_ = c.Close()
		t.Error("the port still takes connections after stop")
	}
	if err := conn.CopyFile(strings.NewReader("x"), "/etc/norca.hcl", 0o600); err != nil {
		t.Errorf("stop broke the connection to the node: %v", err)
	}
}

// What the server says before it closes arrives whole, also when the client still sends.
func TestSSHConnector_Forward_LastAnswer(t *testing.T) {
	noGoroutinesLeft(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	answer := strings.Repeat("no ", 1<<18)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.WriteString(c, answer); _ = c.Close() }()
		}
	}()
	local, stop, err := connectTo(t, forwardingNode(t, ln.Addr().String())).Forward(t.Context(), agentAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	got, err := io.ReadAll(dialLocal(t, local))
	if err != nil || string(got) != answer {
		t.Errorf("got %d bytes, %v, want %d", len(got), err, len(answer))
	}
}

// The certificate of the server is checked by its name through the forwarded port, as
// the address there says nothing.
func TestSSHConnector_Forward_TLS(t *testing.T) {
	noGoroutinesLeft(t)
	agent := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	t.Cleanup(agent.Close)
	local, stop, err := connectTo(t, forwardingNode(t, agent.Listener.Addr().String())).Forward(t.Context(), agentAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	ca := x509.NewCertPool()
	ca.AddCert(agent.Certificate())
	for name, want := range map[string]bool{"example.com": true, "server.other.norca": false} {
		tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: ca, ServerName: name}, DisableKeepAlives: true}
		resp, err := (&http.Client{Transport: tr}).Get("https://" + local)
		if err == nil {
			_ = resp.Body.Close()
		}
		if (err == nil) != want {
			t.Errorf("the name %s: %v, want success %v", name, err, want)
		}
	}
}

func TestSSHConnector_Forward_Refused(t *testing.T) {
	noGoroutinesLeft(t)

	t.Run("forbidden", func(t *testing.T) {
		node := sshtest.Start(t, sshtest.Options{}) // forwards nothing
		_, _, err := connectTo(t, node).Forward(t.Context(), agentAddr)
		if !errors.Is(err, ErrNoForwarding) {
			t.Fatalf("got %v", err)
		}
		for _, want := range []string{node.Addr(), agentAddr, "AllowTcpForwarding"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%v: no %s in it", err, want)
			}
		}
	})
	// An SSH server that has no forwarding at all does not know the kind of the connection, and
	// one that is short of resources forbids nothing.
	for _, tc := range []struct {
		reason ssh.RejectionReason
		forbid bool
	}{{ssh.UnknownChannelType, true}, {ssh.ResourceShortage, false}} {
		t.Run(tc.reason.String(), func(t *testing.T) {
			node := sshtest.Start(t, sshtest.Options{Forward: func(string) (string, error) {
				return "", &ssh.OpenChannelError{Reason: tc.reason, Message: "no way"}
			}})
			conn := connectTo(t, node)
			_, _, err := conn.Forward(t.Context(), agentAddr)
			_, dialErr := conn.DialFromNode(t.Context(), agentAddr)
			for _, err := range []error{err, dialErr} {
				if errors.Is(err, ErrNoForwarding) != tc.forbid || !strings.Contains(fmt.Sprint(err), "no way") {
					t.Errorf("got %v", err)
				}
			}
		})
	}
	t.Run("nobody listens", func(t *testing.T) {
		node := forwardingNode(t, closedPort(t))
		_, _, err := connectTo(t, node).Forward(t.Context(), agentAddr)
		if err == nil || errors.Is(err, ErrNoForwarding) || strings.Contains(err.Error(), "AllowTcpForwarding") ||
			!strings.Contains(err.Error(), agentAddr) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("the node is gone", func(t *testing.T) {
		node := forwardingNode(t, echoServer(t))
		conn := connectTo(t, node)
		node.Break()
		if _, _, err := conn.Forward(t.Context(), agentAddr); err == nil || errors.Is(err, ErrNoForwarding) {
			t.Errorf("got %v", err)
		}
	})
}

// The agent restarts: a connection meanwhile ends, and a later one works again.
func TestSSHConnector_Forward_AgentRestarts(t *testing.T) {
	noGoroutinesLeft(t)
	echo := echoServer(t)
	at := make(chan string, 3)
	node := sshtest.Start(t, sshtest.Options{Forward: func(string) (string, error) { return <-at, nil }})
	at <- echo // the first look of Forward
	local, stop, err := connectTo(t, node).Forward(t.Context(), agentAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	at <- closedPort(t)
	if _, err := dialLocal(t, local).ask("down"); err == nil || isTimeout(err) {
		t.Errorf("a connection to an agent that does not run does not end: %v", err)
	}
	at <- echo
	if got, err := dialLocal(t, local).ask("up"); err != nil || got != "up" {
		t.Errorf("after the restart: %q, %v", got, err)
	}
}

func TestSSHConnector_Forward_ContextEnds(t *testing.T) {
	for name, over := range map[string]func(own, ofConn context.CancelFunc){
		"the own context":               func(own, _ context.CancelFunc) { own() },
		"the context of the connection": func(_, ofConn context.CancelFunc) { ofConn() },
	} {
		t.Run(name, func(t *testing.T) {
			noGoroutinesLeft(t)
			ofConn, endConn := context.WithCancel(t.Context())
			defer endConn()
			conn := connectTo(t, forwardingNode(t, echoServer(t)), func(o *SSHOptions) { o.Context = ofConn })
			own, endOwn := context.WithCancel(t.Context())
			defer endOwn()
			local, _, err := conn.Forward(own, agentAddr)
			if err != nil {
				t.Fatal(err)
			}
			c := dialLocal(t, local)
			if _, err := c.ask("before"); err != nil {
				t.Fatal(err)
			}

			over(endOwn, endConn)
			if _, err := io.ReadAll(c.r); errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
				t.Errorf("the open connection goes on: %v", err)
			}
			portCloses(t, local)
		})
	}
	for name, over := range map[string]func(*SSHConnector, *sshtest.Server){
		"the connection is closed": func(c *SSHConnector, _ *sshtest.Server) { _ = c.Close() },
		"the connection breaks":    func(_ *SSHConnector, node *sshtest.Server) { node.Break() },
	} {
		t.Run(name, func(t *testing.T) {
			noGoroutinesLeft(t)
			node := forwardingNode(t, echoServer(t))
			conn := connectTo(t, node)
			local, _, err := conn.Forward(t.Context(), agentAddr)
			if err != nil {
				t.Fatal(err)
			}
			over(conn, node)
			portCloses(t, local)
		})
	}
	t.Run("over before it begins", func(t *testing.T) {
		noGoroutinesLeft(t)
		conn := connectTo(t, forwardingNode(t, echoServer(t)))
		own, end := context.WithCancel(t.Context())
		end()
		if _, _, err := conn.Forward(own, agentAddr); !errors.Is(err, context.Canceled) {
			t.Errorf("got %v", err)
		}
	})
}

func isTimeout(err error) bool {
	ne, ok := errors.AsType[net.Error](err)
	return ok && ne.Timeout()
}

// portCloses waits until a port takes no connection any more.
func portCloses(t *testing.T, addr string) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			return
		}
		_ = c.Close()
	}
	t.Errorf("%s still takes connections", addr)
}

// Behind a bastion the forwarded port goes through the connection of the node: the
// bastion opens nothing more, and the node decides.
func TestSSHConnector_Forward_Bastion(t *testing.T) {
	for _, name := range []string{"tunnel", "forwarded port"} {
		t.Run(name, func(t *testing.T) {
			noGoroutinesLeft(t)
			node := forwardingNode(t, echoServer(t))
			opts, freeze := waysToNode(node)[name](t)
			conn, err := NewSSHConnector(opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			local, stop, err := conn.Forward(t.Context(), agentAddr)
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			c := dialLocal(t, local)
			if got, err := c.ask("through"); err != nil || got != "through" {
				t.Errorf("got %q, %v", got, err)
			}
			if freeze == nil {
				return
			}
			// A bastion that is gone does not hold the end up.
			freeze()
			start := time.Now()
			_ = within(t, 10*time.Second, func() error { stop(); return nil })
			if _, err := c.ask("after"); err == nil || isTimeout(err) {
				t.Errorf("the open connection after %s: %v", time.Since(start), err)
			}
		})
	}
	t.Run("forbidden", func(t *testing.T) {
		noGoroutinesLeft(t)
		opts, _ := waysToNode(sshtest.Start(t, sshtest.Options{}))["tunnel"](t)
		conn, err := NewSSHConnector(opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		_, _, err = conn.Forward(t.Context(), agentAddr)
		if !errors.Is(err, ErrNoForwarding) || !strings.Contains(err.Error(), "10.1.0.21:22") || strings.Contains(err.Error(), "bastion") {
			t.Errorf("the node forbids it, not the bastion: %v", err)
		}
	})
}

// tcpPair is both ends of a connection.
func tcpPair(t *testing.T) (a, b *net.TCPConn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	d, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(); _ = d.Close() })
	return c.(*net.TCPConn), d.(*net.TCPConn)
}

// A side that is done sending can still get an answer. A side that broke gets none, so both end.
func TestPass(t *testing.T) {
	client, near := tcpPair(t)
	far, server := tcpPair(t)
	failed := make(chan struct{}, 1)
	fail := func() { failed <- struct{}{} }

	_, _ = io.WriteString(client, "the question")
	_ = client.CloseWrite()
	pass(far, near, fail)
	if got, err := io.ReadAll(server); err != nil || string(got) != "the question" {
		t.Errorf("the server gets %q, %v", got, err)
	}
	if len(failed) != 0 {
		t.Error("the end of the question ends the answer")
	}

	_ = server.SetLinger(0) // the close is a reset
	_ = server.Close()
	pass(near, far, fail)
	if len(failed) != 1 {
		t.Error("the other direction goes on after a side broke")
	}
}

func TestForward(t *testing.T) {
	noGoroutinesLeft(t)
	local, stop, err := Forward(t.Context(), NewLocalConnector(t.Context()), agentAddr)
	if err != nil || local != agentAddr {
		t.Errorf("a local node: %q, %v, want its own address", local, err)
	}
	stop()

	conn := connectTo(t, forwardingNode(t, echoServer(t)))
	if local, stop, err = Forward(t.Context(), conn, agentAddr); err != nil {
		t.Fatal(err)
	}
	defer stop()
	if got, err := dialLocal(t, local).ask("x"); err != nil || got != "x" {
		t.Errorf("got %q, %v", got, err)
	}

	if _, _, err := Forward(t.Context(), Preview(conn), agentAddr); err == nil {
		t.Error("a preview forwards a port")
	}
}
