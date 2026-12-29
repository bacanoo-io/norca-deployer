// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pkg/sftp"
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

// slowNode is a node on which the end of a copy, which puts the file in place, waits for release.
type slowNode struct {
	sftp.PosixRenameFileCmder

	arrived, release, ended chan struct{}
	there                   atomic.Bool
}

func (n *slowNode) endCopy() {
	close(n.arrived)
	<-n.release
	n.there.Store(true)
	close(n.ended)
}

func (n *slowNode) PosixRename(r *sftp.Request) error {
	n.endCopy()
	return n.PosixRenameFileCmder.PosixRename(r)
}

// Over SSH too the removal comes after a copy that ended when nobody waited for it any more: the
// connection said nothing for longer than the limit, or somebody interrupted the run.
func TestSSHCleanup_CopyLeftBehind(t *testing.T) {
	for _, tt := range []struct {
		name                     string
		become, asOne, interrupt bool
	}{
		{"silent", false, false, false},
		{"silent, sudo", true, false, false},
		{"silent, one limit for all", false, true, false},
		{"interrupted", false, false, true},
		{"interrupted, sudo, one limit for all", true, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			files := sftp.InMemHandler()
			node := &slowNode{PosixRenameFileCmder: files.FileCmd.(sftp.PosixRenameFileCmder),
				arrived: make(chan struct{}), release: make(chan struct{}), ended: make(chan struct{})}
			files.FileCmd = node
			if err := files.FileCmd.Filecmd(sftp.NewRequest("Mkdir", "/tmp")); err != nil {
				t.Fatal(err)
			}
			removes := make(chan struct{}, 9)
			server := startSSHServerWith(t, []ssh.Signer{hostKey(t, "ed25519")}, func(cmd string, _ []byte) (string, string, uint32) {
				switch {
				case strings.Contains(cmd, "install -D"):
					node.endCopy()
				case strings.Contains(cmd, "rm -f"):
					node.there.Store(false)
					removes <- struct{}{}
				}
				return "", "", 0
			}, func(ch io.ReadWriteCloser) { serveFiles(ch, files) })
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			limit, want := 300*time.Millisecond, errNoAnswer
			if tt.interrupt {
				limit, want = time.Minute, context.Canceled
				go func() {
					<-node.arrived
					cancel()
				}()
			}
			conn := Limit(ctx, server.connect(t, tt.become, nil), limit)
			call := conn
			if tt.asOne {
				call = AsOne(conn)
			}
			if err := call.CopyFile(strings.NewReader("token"), "/x", 0o600); !errors.Is(err, want) {
				t.Fatalf("the copy: %v", err)
			}
			release := sync.OnceFunc(func() { close(node.release) })
			defer release()
			wait := func(what string, ch <-chan struct{}) {
				t.Helper()
				select {
				case <-ch:
				case <-time.After(10 * time.Second):
					t.Fatal("no " + what)
				}
			}
			_ = CleanupNode(call, "rm -f '/x'")
			wait("first removal, which comes too early", removes)
			wait("copy on the node", node.arrived)
			release()
			if err := conn.Close(); err != nil {
				t.Error(err)
			}
			wait("end of the copy", node.ended)
			if node.there.Load() {
				t.Error("the file stays on the node")
			}
		})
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
