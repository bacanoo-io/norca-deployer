// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"
)

// The context of a cleanup goes on for the grace after the abort, whether the
// abort comes before it or in the middle, and without an abort it has no end.
func TestGraceContext(t *testing.T) {
	for _, tt := range []struct {
		name        string
		abort, ends time.Duration
	}{
		{"aborted before", 0, 5 * time.Second},
		{"aborted in the middle", time.Minute, time.Minute + 5*time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, abort := context.WithCancel(t.Context())
				if tt.abort == 0 {
					abort()
				}
				ctx, cancel := graceContext(parent, 5*time.Second)
				defer cancel()
				time.Sleep(tt.abort)
				abort()
				time.Sleep(tt.ends - tt.abort - time.Nanosecond)
				synctest.Wait()
				if ctx.Err() != nil {
					t.Error("it ended before the grace")
				}
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				if ctx.Err() == nil {
					t.Error("it goes on after the grace")
				}
			})
		})
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := graceContext(t.Context(), 5*time.Second)
		time.Sleep(time.Hour)
		if ctx.Err() != nil {
			t.Error("it ended without an abort")
		}
		cancel()
		if ctx.Err() == nil {
			t.Error("cancel does not end it")
		}
	})
}

func TestLocalCleanup_AfterAbort(t *testing.T) {
	ctx, abort := context.WithCancel(t.Context())
	conn := NewLocalConnector(ctx)
	abort()
	p := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := "rm -f " + ShellQuote(p)
	if runtime.GOOS == "windows" {
		cmd = "Remove-Item -Force -LiteralPath " + PSQuote(p)
	}
	if _, err := conn.ExecuteCommand(cmd); err == nil {
		t.Fatal("a command runs after the abort, so the test shows nothing")
	}
	if err := CleanupNode(conn, cmd); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file stays (%v)", err)
	}
}

// Over SSH a cleanup reaches the node after the abort. A node that does not
// answer it holds up the end for the grace only, and a connection that is closed
// not at all.
func TestSSHCleanup_AfterAbort(t *testing.T) {
	var (
		mu   sync.Mutex
		cmds []string
	)
	silent := make(chan struct{})
	t.Cleanup(func() { close(silent) })
	server := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, func(cmd string, _ []byte) (string, string, uint32) {
		mu.Lock()
		cmds = append(cmds, cmd)
		mu.Unlock()
		if strings.Contains(cmd, "hang") {
			<-silent
		}
		return "", "", 0
	})
	ctx, abort := context.WithCancel(t.Context())
	conn, err := NewSSHConnector(SSHOptions{
		Context: ctx, Host: server.host, Port: server.port, User: "deploy", Password: "x", Become: true,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	abort()

	if err := CleanupNode(conn, "rm -f 'secret'"); err != nil {
		t.Error(err)
	}
	mu.Lock()
	ran := slices.ContainsFunc(cmds, func(c string) bool { return strings.HasPrefix(c, "sudo ") && strings.Contains(c, "rm -f") })
	mu.Unlock()
	if !ran {
		t.Errorf("the node did not get the command with its escalation: %q", cmds)
	}

	start := time.Now()
	if err := CleanupNode(conn, "hang"); err == nil {
		t.Error("no error of a node that does not answer")
	}
	if took := time.Since(start); took < abortGrace/2 || took > 2*abortGrace {
		t.Errorf("it took %s, want about %s", took, abortGrace)
	}

	_ = conn.Close()
	start = time.Now()
	if err := CleanupNode(conn, "rm -f 'secret'"); err == nil {
		t.Error("no error of a closed connection")
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("a closed connection took %s", took)
	}
}

// A connector without a way of its own runs the command as any other.
func TestCleanup_OtherConnector(t *testing.T) {
	conn := NewFakeConnector()
	if err := CleanupNode(conn, "rm -f 'x'"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(conn.Commands, []string{"rm -f 'x'"}) {
		t.Errorf("commands %q", conn.Commands)
	}
}
