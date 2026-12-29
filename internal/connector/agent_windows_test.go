// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"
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
// Whoever owns the pipe cannot act as the user of the deployer: a program can make a pipe with
// the name of the agent when that does not run. Windows gives the server of a pipe the identity
// of its client, up to the level that the client allows.
func TestDialAgent_PipeCannotImpersonate(t *testing.T) {
	const errCannotOpenAnonymous = syscall.Errno(1347) // ERROR_CANT_OPEN_ANONYMOUS
	advapi := syscall.NewLazyDLL("advapi32.dll")
	impersonate, revert := advapi.NewProc("ImpersonateNamedPipeClient"), advapi.NewProc("RevertToSelf")
	openThreadToken := advapi.NewProc("OpenThreadToken")
	currentThread := syscall.NewLazyDLL("kernel32.dll").NewProc("GetCurrentThread")

	// identity is what the server of a pipe can learn of the client that dial connects.
	identity := func(name string, dial func() (net.Conn, error)) error {
		t.Helper()
		ln, err := winio.ListenPipe(name, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		got := make(chan error, 1)
		go func() {
			c, err := ln.Accept()
			if err != nil {
				got <- err
				return
			}
			defer c.Close()
			if _, err := io.ReadFull(c, make([]byte, 1)); err != nil { // Windows wants that first
				got <- err
				return
			}
			runtime.LockOSThread() // the identity belongs to the thread
			defer runtime.UnlockOSThread()
			if ok, _, err := impersonate.Call(c.(interface{ Fd() uintptr }).Fd()); ok == 0 {
				got <- fmt.Errorf("ImpersonateNamedPipeClient: %w", err)
				return
			}
			defer revert.Call()
			thread, _, _ := currentThread.Call()
			var token syscall.Token
			if ok, _, err := openThreadToken.Call(thread, syscall.TOKEN_QUERY, 1, uintptr(unsafe.Pointer(&token))); ok == 0 {
				got <- err
				return
			}
			_ = token.Close()
			got <- nil
		}()
		c, err := dial()
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err := c.Write([]byte{0}); err != nil {
			t.Fatal(err)
		}
		return <-got
	}

	name := sshtest.NewPipeName()
	if err := identity(name, func() (net.Conn, error) {
		return winio.DialPipeAccessImpLevel(t.Context(), name, syscall.GENERIC_READ|syscall.GENERIC_WRITE, winio.PipeImpLevelImpersonation)
	}); err != nil {
		t.Fatalf("this test cannot see an identity: %v", err)
	}

	standard := agentPipe
	t.Cleanup(func() { agentPipe = standard })
	agentPipe = sshtest.NewPipeName()
	t.Setenv("SSH_AUTH_SOCK", "")
	dial := func() (net.Conn, error) { return dialAgent(t.Context()) }
	if err := identity(agentPipe, dial); !errors.Is(err, errCannotOpenAnonymous) {
		t.Errorf("the pipe of OpenSSH: %v", err)
	}
	name = sshtest.NewPipeName()
	t.Setenv("SSH_AUTH_SOCK", name)
	if err := identity(name, dial); !errors.Is(err, errCannotOpenAnonymous) {
		t.Errorf("a pipe in SSH_AUTH_SOCK: %v", err)
	}
}

// Windows holds up who connects to a pipe that takes no connection. That is an agent which is
// there, and no missing touch.
func TestLogin_BusyPipe(t *testing.T) {
	name := sshtest.NewPipeName()
	ln, err := winio.ListenPipe(name, nil) // nobody accepts
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	t.Setenv("SSH_AUTH_SOCK", name)
	opts := nodeOptions(sshtest.Start(t, sshtest.Options{Key: sshtest.NewKey(t).PublicKey()}), Login{User: "deploy", Agent: true})
	opts.Timeout = 300 * time.Millisecond
	err = within(t, 10*time.Second, func() error { _, err := NewSSHConnector(opts); return err })
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "the SSH agent takes no connection at the moment") || strings.Contains(err.Error(), "touch") || Silent(err) {
		t.Errorf("got %v", err)
	}
}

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
