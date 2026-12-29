// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"errors"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh/agent"

	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
)

// checkAgent asks the agent of this machine. The tests here start agents without a key, so
// errNoAgentKey says that one answered.
func checkAgent(t *testing.T) error {
	t.Helper()
	_, err := Login{User: "deploy", Agent: true}.Check(t.Context(), time.Now())
	return err
}

// Without SSH_AUTH_SOCK the agent is the one of OpenSSH for Windows. The tests never ask the
// real one.
func TestDialAgent_Pipe(t *testing.T) {
	if agentPipe != `\\.\pipe\openssh-ssh-agent` {
		t.Errorf("the pipe is %s", agentPipe)
	}
	standard := agentPipe
	t.Cleanup(func() { agentPipe = standard })
	t.Setenv("SSH_AUTH_SOCK", "")

	agentPipe = sshtest.NewPipeName()
	if err := checkAgent(t); err == nil || !strings.Contains(err.Error(), agentPipe) || !strings.Contains(err.Error(), "OpenSSH Authentication Agent") {
		t.Errorf("no agent: %v", err)
	}
	agentPipe = sshtest.StartAgent(t).Addr
	if err := checkAgent(t); !errors.Is(err, errNoAgentKey) {
		t.Errorf("an agent at the pipe: %v", err)
	}
}

// SSH_AUTH_SOCK wins, and it is a pipe in both ways to write one, or a Unix socket.
func TestDialAgent_Variable(t *testing.T) {
	standard := agentPipe
	t.Cleanup(func() { agentPipe = standard })
	agentPipe = sshtest.NewPipeName()

	addr := sshtest.StartAgent(t).Addr
	ln, socket := sshtest.ListenSocket(t)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_ = agent.ServeAgent(agent.NewKeyring(), c)
	}()
	for _, path := range []string{addr, strings.ReplaceAll(addr, `\`, "/"), strings.Replace(addr, "pipe", "PIPE", 1), socket} {
		t.Setenv("SSH_AUTH_SOCK", path)
		if err := checkAgent(t); !errors.Is(err, errNoAgentKey) {
			t.Errorf("%s: %v", path, err)
		}
	}
	none := sshtest.NewPipeName()
	t.Setenv("SSH_AUTH_SOCK", none)
	if err := checkAgent(t); err == nil || !strings.Contains(err.Error(), "SSH_AUTH_SOCK ("+none+")") {
		t.Errorf("no agent: %v", err)
	}
}
