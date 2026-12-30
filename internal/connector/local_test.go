// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The command of a local connector is killed when the context is done.
func TestLocalConnectorStopsACommandOnAbort(t *testing.T) {
	sleep := "sleep 30"
	if runtime.GOOS == "windows" {
		sleep = "Start-Sleep -Seconds 30"
	}
	ctx, abort := context.WithCancel(t.Context())
	conn := NewLocalConnector(ctx)
	go func() {
		time.Sleep(200 * time.Millisecond)
		abort()
	}()

	start := time.Now()
	_, err := conn.ExecuteCommand(sleep)
	if err == nil {
		t.Fatal("the command finished without an error")
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("the command ran for %v after the abort", time.Since(start))
	}
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("ctx.Err() = %v", ctx.Err())
	}
}

func TestLocalConnectorRunsACommand(t *testing.T) {
	out, err := NewLocalConnector(context.Background()).ExecuteCommand("echo hello")
	if err != nil {
		t.Fatalf("%v (%s)", err, out)
	}
}

// modeOf returns the permission bits of a path.
func modeOf(t *testing.T, p string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

// A directory gets its mode whatever the umask, also when it exists; mode 0
// only creates it.
func TestLocalMkdirAllSetsTheMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes")
	}
	conn := NewLocalConnector(context.Background())
	base := t.TempDir()

	fresh := filepath.Join(base, "fresh", "dir")
	if err := conn.MkdirAll(fresh, 0o775); err != nil {
		t.Fatal(err)
	}
	if m := modeOf(t, fresh); m != 0o775 {
		t.Fatalf("new directory %o, want 775 (the umask applied)", m)
	}

	existing := filepath.Join(base, "existing")
	if err := os.Mkdir(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := conn.MkdirAll(existing, 0o700); err != nil {
		t.Fatal(err)
	}
	if m := modeOf(t, existing); m != 0o700 {
		t.Fatalf("existing directory %o, want 700", m)
	}

	if err := conn.MkdirAll(existing, 0); err != nil {
		t.Fatal(err)
	}
	if m := modeOf(t, existing); m != 0o700 {
		t.Fatalf("mode 0 changed the mode to %o", m)
	}
}

// A mode with the sticky bit keeps it, whether given with the flags of
// os.FileMode or in its octal places (review of fix/review-2026-12-01, B4).
func TestLocalMkdirAllKeepsTheSpecialBits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes")
	}
	conn := NewLocalConnector(context.Background())
	for i, mode := range []os.FileMode{os.FileMode(0o1755), os.ModeSticky | 0o755} {
		dir := filepath.Join(t.TempDir(), "shared")
		if err := conn.MkdirAll(dir, mode); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode()&os.ModeSticky == 0 || fi.Mode().Perm() != 0o755 {
			t.Fatalf("case %d: mode %v, want the sticky bit and 755", i, fi.Mode())
		}
		if m, err := conn.FileMode(dir); err != nil || m != 0o755|os.ModeSticky {
			t.Fatalf("case %d: FileMode %v, %v", i, m, err)
		}
	}
}

// A local write replaces the file by rename (a broken transfer leaves the
// old file whole) and gives it its mode whatever the umask.
func TestLocalCopyFileReplacesByRename(t *testing.T) {
	conn := NewLocalConnector(context.Background())
	dir := t.TempDir()
	dest := filepath.Join(dir, "norca.hcl")
	if err := conn.CopyFile(strings.NewReader("old"), dest, 0o664); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if m := modeOf(t, dest); m != 0o664 {
			t.Fatalf("mode %o, want 664 (the umask applied)", m)
		}
	}
	if err := conn.CopyFile(&failingReader{}, dest, 0o664); err == nil {
		t.Fatal("a broken transfer succeeded")
	}
	if data, err := os.ReadFile(dest); err != nil || string(data) != "old" {
		t.Fatalf("after a broken transfer the file is %q, %v", data, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("files left behind: %v", entries)
	}
}

// ExecuteStdout of the local connector leaves standard error out, as the
// one over SSH does.
func TestLocalExecuteStdout(t *testing.T) {
	cmd := "echo warn >&2; echo out"
	if runtime.GOOS == "windows" {
		cmd = "[Console]::Error.WriteLine('warn'); 'out'"
	}
	l := NewLocalConnector(context.Background())
	out, err := ExecuteStdout(l, cmd)
	if err != nil || strings.TrimSpace(out) != "out" {
		t.Fatalf("ExecuteStdout = %q, %v", out, err)
	}
	if out, _ := l.ExecuteCommand(cmd); !strings.Contains(out, "warn") {
		t.Fatalf("ExecuteCommand = %q, want standard error with it", out)
	}
}

// An empty file of Windows can have an access list that a new file would not have, so the copy
// writes into it.
func TestLocalCopyFileKeepsAnEmptyFileOfWindows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key.pem")
	conn := NewLocalConnector(t.Context())
	for _, tt := range []struct {
		old  string
		same bool
	}{{"", runtime.GOOS == "windows"}, {"old", false}} {
		if err := os.WriteFile(path, []byte(tt.old), 0o600); err != nil {
			t.Fatal(err)
		}
		before, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		// On Windows the identity of a file is read from its path at the first comparison.
		if !os.SameFile(before, before) {
			t.Fatal("a file is not itself")
		}
		if err := conn.CopyFile(strings.NewReader("new"), path, 0o600); err != nil {
			t.Fatal(err)
		}
		after, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := os.SameFile(before, after); got != tt.same {
			t.Errorf("a file with %q: written in place %t, want %t", tt.old, got, tt.same)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "new" {
			t.Errorf("got %q, %v", data, err)
		}
	}
}
