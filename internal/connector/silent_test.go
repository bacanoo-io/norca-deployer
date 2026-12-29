// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
)

// A node is silent when nothing takes the connection or it breaks, on each way to it. A node, or a
// bastion, that says no is not: that can be another machine, or a fault of the plan.
func TestSilent_Connect(t *testing.T) {
	stopped := func(t *testing.T) *sshtest.Server {
		s := sshtest.Start(t, sshtest.Options{})
		s.Stop()
		return s
	}
	to := func(s *sshtest.Server) SSHOptions { return SSHOptions{Host: s.Host, Port: s.Port} }
	through := func(t *testing.T, bastion *sshtest.Server, change ...func(*TunnelOptions)) SSHOptions {
		return SSHOptions{Host: "10.1.0.21", Via: "the bastion us-east", Dial: openTunnel(t, bastion, change...).DialContext}
	}
	for _, tt := range []struct {
		name   string
		silent bool
		opts   func(t *testing.T) SSHOptions
	}{
		{"nothing listens", true, func(t *testing.T) SSHOptions { return to(stopped(t)) }},
		{"it says nothing", true, func(t *testing.T) SSHOptions { return to(sshtest.Start(t, sshtest.Options{Silent: true})) }},
		{"the bastion cannot reach it", true, func(t *testing.T) SSHOptions {
			return through(t, sshtest.Start(t, sshtest.Options{Forward: nodeAt("10.1.0.21:22", stopped(t))}))
		}},
		{"nothing listens at the bastion", true, func(t *testing.T) SSHOptions { return through(t, stopped(t)) }},
		{"a wrong password", false, func(t *testing.T) SSHOptions { return to(sshtest.Start(t, sshtest.Options{Password: "another"})) }},
		{"another host key", false, func(t *testing.T) SSHOptions {
			opts := to(sshtest.Start(t, sshtest.Options{}))
			opts.HostKeyCallback = ssh.FixedHostKey(sshtest.NewKey(t).PublicKey())
			return opts
		}},
		{"no SFTP server", false, func(t *testing.T) SSHOptions {
			s := startSSHServerWith(t, []ssh.Signer{hostKey(t, "ed25519")}, nil, func(io.ReadWriteCloser) {})
			return SSHOptions{Host: s.host, Port: s.port}
		}},
		{"no key file on this machine", false, func(t *testing.T) SSHOptions {
			opts := to(sshtest.Start(t, sshtest.Options{}))
			opts.KeyPath = filepath.Join(t.TempDir(), "no-such-key")
			return opts
		}},
		{"the bastion does not forward", false, func(t *testing.T) SSHOptions { return through(t, sshtest.Start(t, sshtest.Options{})) }},
		{"a wrong password of the bastion", false, func(t *testing.T) SSHOptions {
			return through(t, sshtest.Start(t, sshtest.Options{Password: "another"}))
		}},
		{"the run was stopped", false, func(t *testing.T) SSHOptions {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			opts := to(sshtest.Start(t, sshtest.Options{}))
			opts.Context = ctx
			return opts
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := tt.opts(t)
			opts.User, opts.Password, opts.Timeout = "root", "x", 2*time.Second
			if opts.HostKeyCallback == nil {
				opts.HostKeyCallback = ssh.InsecureIgnoreHostKey()
			}
			conn, err := NewSSHConnector(opts)
			if err == nil {
				_ = conn.Close()
				t.Fatal("it is connected")
			}
			if Silent(err) != tt.silent {
				t.Errorf("silent is %v for %v", !tt.silent, err)
			}
		})
	}
}

// The SSH agent is a program of this machine. When it is away, or does not answer in time, nobody
// knows whether the node answers: that node is not silent, and neither is one behind a bastion
// whose login waits for the agent.
func TestSilent_Agent(t *testing.T) {
	key := sshtest.NewPrivateKey(t)
	public := sshtest.PublicKeyOf(t, key)
	for _, tt := range []struct {
		name   string
		silent bool
		agent  func(t *testing.T)
		node   sshtest.Options
	}{
		{"nobody touches the token", false, func(t *testing.T) { useAgent(t, key).WaitForTouch(t) }, sshtest.Options{Key: public}},
		{"the agent says nothing", false, func(t *testing.T) { t.Setenv("SSH_AUTH_SOCK", sshtest.StartSilentAgent(t).Addr) }, sshtest.Options{Key: public}},
		{"the agent has the questions of others", false, func(t *testing.T) { useAgent(t, key); takeTurns(t) }, sshtest.Options{Key: public}},
		{"the agent hangs up", false, func(t *testing.T) { useAgent(t, key).HangUp(func() {}) }, sshtest.Options{Key: public}},
		{"no agent", false, func(t *testing.T) { t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "none")) }, sshtest.Options{Key: public}},
		{"the agent does not have the key", false, func(t *testing.T) { useAgent(t) }, sshtest.Options{Key: public}},
		{"the machine says nothing", true, func(t *testing.T) { useAgent(t, key) }, sshtest.Options{Silent: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.agent(t)
			srv := sshtest.Start(t, tt.node)
			login := Login{User: "deploy", Agent: true}
			direct, through := nodeOptions(srv, login), nodeOptions(sshtest.Start(t, sshtest.Options{}), Login{User: "deploy", Password: "x"})
			bastion := bastionOptions(srv, login)
			direct.Timeout, through.Timeout, bastion.Timeout = 2*time.Second, 10*time.Second, 2*time.Second
			tun, err := NewSSHTunnel(bastion)
			if err != nil {
				t.Fatal(err)
			}
			defer tun.Close()
			through.Dial = tun.DialContext
			for name, opts := range map[string]SSHOptions{"node": direct, "bastion": through} {
				if _, err := NewSSHConnector(opts); err == nil || Silent(err) != tt.silent {
					t.Errorf("%s: silent is %t for %v", name, !tt.silent, err)
				}
			}
		})
	}
}

// A connection that broke is silent for all that follows, and a command that failed is an answer.
func TestSilent_Commands(t *testing.T) {
	started, wait := make(chan struct{}), make(chan struct{})
	defer close(wait)
	node := sshtest.Start(t, sshtest.Options{Exec: func(cmd string, _ []byte) (string, string, uint32) {
		if strings.Contains(cmd, "wait") {
			close(started)
			<-wait
		}
		return "", "no such shell", 127
	}})
	conn, err := NewSSHConnector(SSHOptions{Host: node.Host, Port: node.Port, User: "root", Password: "x",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := Answers(conn); err == nil || Silent(err) {
		t.Errorf("a shell that does not work: %v", err)
	}
	go func() { <-started; node.Break() }()
	if _, err := conn.ExecuteCommand("wait"); !Silent(err) {
		t.Errorf("the connection breaks during a command: %v", err)
	}
	if err := Answers(conn); !Silent(err) {
		t.Errorf("after it: %v", err)
	}
}

func TestSilent(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("exit status 1"), false},
		{fmt.Errorf("a question: %w within 1s", errNoAnswer), true},
		{noAnswer("10.0.0.2:22", errors.New("closed")), true},
		{context.DeadlineExceeded, true},
		{fmt.Errorf("the run ended: %w", context.Canceled), false},
		{errors.Join(net.ErrClosed, context.Canceled), false},
		{fmt.Errorf("%w (s2): %w", errNoSFTP, io.EOF), false},
		{fmt.Errorf("%w (s2): %w", errNoSFTP, &net.OpError{Op: "read", Err: io.EOF}), true},
		{&ssh.OpenChannelError{Reason: ssh.ResourceShortage}, false},
	} {
		if got := Silent(tt.err); got != tt.want {
			t.Errorf("%v: %v", tt.err, got)
		}
	}
}
