// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
)

// waysToNode are the ways to a node that a bastion gives: through a tunnel,
// and to a port that it forwards.
func waysToNode(node *sshtest.Server) map[string]func(t *testing.T) (opts SSHOptions, freezeWay func()) {
	base := SSHOptions{Host: "10.1.0.21", User: "root", Password: "x", HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second}
	return map[string]func(t *testing.T) (SSHOptions, func()){
		"tunnel": func(t *testing.T) (SSHOptions, func()) {
			bastion := sshtest.Start(t, sshtest.Options{Forward: nodeAt("10.1.0.21:22", node)})
			opts := base
			opts.Dial, opts.Via = openTunnel(t, bastion).DialContext, "the bastion us-east"
			return opts, func() { t.Cleanup(bastion.Freeze()) }
		},
		"forwarded port": func(*testing.T) (SSHOptions, func()) {
			opts := base
			opts.Dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, node.Addr())
			}
			opts.Via = "the bastion us-east (" + node.Addr() + ")"
			return opts, nil
		},
	}
}

// within fails a test whose operation still waits after some seconds.
func within(t *testing.T, limit time.Duration, op func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- op() }()
	select {
	case err := <-done:
		return err
	case <-time.After(limit):
		t.Fatalf("still waiting after %s", limit)
		return nil
	}
}

// A node that is gone without a word, behind a bastion that works: what waits
// for it ends, and the error says that it is the node.
func TestSSHConnector_DeadNode(t *testing.T) {
	const gone = "the node 10.1.0.21:22 does not answer any more"
	for _, name := range []string{"tunnel", "forwarded port"} {
		t.Run(name, func(t *testing.T) {
			noGoroutinesLeft(t)
			started := make(chan struct{})
			wait := make(chan struct{})
			node := sshtest.Start(t, sshtest.Options{Exec: func(string, []byte) (string, string, uint32) {
				close(started)
				<-wait
				return "", "", 0
			}})
			t.Cleanup(func() { close(wait) })
			opts, _ := waysToNode(node)[name](t)
			opts.Keepalive = 50 * time.Millisecond
			conn, err := NewSSHConnector(opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })

			go func() { <-started; t.Cleanup(node.Freeze()) }()
			err = within(t, 10*time.Second, func() error { _, err := conn.ExecuteCommand("install"); return err })
			if err == nil || !strings.HasPrefix(err.Error(), gone) || strings.Contains(err.Error(), "bastion") {
				t.Errorf("the running command: %v", err)
			}
			err = within(t, 10*time.Second, func() error { _, err := conn.ReadFile("/x"); return err })
			if err == nil || !strings.HasPrefix(err.Error(), gone) || strings.Contains(err.Error(), "bastion") {
				t.Errorf("a file: %v", err)
			}
		})
	}
	t.Run("while it starts SFTP", func(t *testing.T) {
		noGoroutinesLeft(t)
		node := sshtest.Start(t, sshtest.Options{NoSFTP: true})
		opts, _ := waysToNode(node)["tunnel"](t)
		opts.Keepalive = 50 * time.Millisecond
		thaw := make(chan func(), 1)
		time.AfterFunc(500*time.Millisecond, func() { thaw <- node.Freeze() })
		err := within(t, 10*time.Second, func() error { _, err := NewSSHConnector(opts); return err })
		if err == nil || !strings.Contains(err.Error(), gone) || strings.Contains(err.Error(), "bastion") {
			t.Errorf("got %v", err)
		}
		(<-thaw)()
	})
}

// A command that says nothing for long, as the installation of a package
// does, runs to its end on a node that answers the keepalives.
func TestSSHConnector_LongSilentCommand(t *testing.T) {
	for _, name := range []string{"tunnel", "forwarded port"} {
		t.Run(name, func(t *testing.T) {
			noGoroutinesLeft(t)
			node := sshtest.Start(t, sshtest.Options{Exec: func(string, []byte) (string, string, uint32) {
				time.Sleep(3 * time.Second)
				return "done", "", 0
			}})
			opts, _ := waysToNode(node)[name](t)
			opts.Keepalive = 200 * time.Millisecond // cut after 800ms without an answer
			conn, err := NewSSHConnector(opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			if out, err := conn.ExecuteCommand("install"); err != nil || out != "done" {
				t.Errorf("got %q, %v", out, err)
			}
		})
	}
}

// slowReader gives as much as it is asked for at each interval.
type slowReader struct {
	pieces int
	every  time.Duration
}

func (r *slowReader) Read(b []byte) (int, error) {
	if r.pieces == 0 {
		return 0, io.EOF
	}
	r.pieces--
	time.Sleep(r.every)
	return len(b), nil
}

// An abort while the bastion is gone: the command ends and the connection
// closes after some seconds, not after the keepalives of the tunnel.
func TestSSHConnector_Abort(t *testing.T) {
	t.Run("the bastion is gone", func(t *testing.T) {
		noGoroutinesLeft(t)
		started := make(chan struct{})
		wait := make(chan struct{})
		node := sshtest.Start(t, sshtest.Options{Exec: func(string, []byte) (string, string, uint32) {
			close(started)
			<-wait
			return "", "", 0
		}})
		t.Cleanup(func() { close(wait) })
		opts, freeze := waysToNode(node)["tunnel"](t)
		ctx, cancel := context.WithCancel(t.Context())
		opts.Context = ctx
		var conns []*SSHConnector
		for range 2 { // one that works and one that does nothing
			conn, err := NewSSHConnector(opts)
			if err != nil {
				t.Fatal(err)
			}
			conns = append(conns, conn)
		}
		go func() { <-started; freeze(); cancel() }()
		start := time.Now()
		err := within(t, 15*time.Second, func() error { _, err := conns[0].ExecuteCommand("install"); return err })
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the command: %v", err)
		}
		for _, conn := range conns {
			_ = within(t, 15*time.Second, conn.Close)
		}
		if took := time.Since(start); took > 2*abortGrace {
			t.Errorf("after %s", took)
		}
	})
	t.Run("a file on its way", func(t *testing.T) {
		// The way works, so the file is written to its end, as over a direct
		// connection.
		noGoroutinesLeft(t)
		node := sshtest.Start(t, sshtest.Options{})
		opts, _ := waysToNode(node)["tunnel"](t)
		ctx, cancel := context.WithCancel(t.Context())
		opts.Context = ctx
		conn, err := NewSSHConnector(opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		time.AfterFunc(100*time.Millisecond, cancel)
		if err := conn.CopyFile(&slowReader{pieces: 14, every: abortGrace / 10}, "/etc/norca.hcl", 0o600); err != nil {
			t.Error(err)
		}
	})
}
