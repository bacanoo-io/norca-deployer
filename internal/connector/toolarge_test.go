// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

const tooLargeText = "the answer is too large (more than 1000 bytes)"

// A command and a file have a limit of their own for each stream, and the connection works
// after an answer that was too large. A node that does not stop to write holds up nobody.
func TestSSHConnector_MaxAnswer(t *testing.T) {
	for _, become := range []bool{false, true} {
		srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, func(cmd string, _ []byte) (string, string, uint32) {
			switch {
			case strings.Contains(cmd, "just as much"), strings.Contains(cmd, "/small"):
				return strings.Repeat("x", 1000), "", 0
			case strings.Contains(cmd, "in the errors"):
				return "", strings.Repeat("x", 1001), 1
			case strings.Contains(cmd, "endless"):
				return strings.Repeat("x", 64<<20), "", 0 // more than the window of the channel
			}
			return strings.Repeat("x", 1001), "", 0
		})
		conn := srv.connect(t, become, nil)
		if out, err := conn.ExecuteCommand("one more"); err != nil || len(out) != 1001 {
			t.Fatalf("without a limit: %d bytes, %v", len(out), err)
		}
		files := map[string]int{"/small": 1000, "/large": 1001}
		if !become {
			for name, size := range files {
				if err := conn.CopyFile(bytes.NewReader(make([]byte, size)), name, 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		conn.maxAnswer = 1000
		start := time.Now()
		for _, cmd := range []string{"one more", "in the errors", "endless", "one more"} {
			for name, run := range map[string]func(string) (string, error){"ExecuteCommand": conn.ExecuteCommand, "ExecuteStdout": conn.ExecuteStdout} {
				if out, err := run(cmd); !errors.Is(err, ErrTooLarge) || out != "" || !strings.HasSuffix(err.Error(), tooLargeText) {
					t.Errorf("become %t, %s of %q: %d bytes, %.200v", become, name, cmd, len(out), err)
				}
			}
		}
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("took %s", d)
		}
		if out, err := conn.ExecuteCommand("just as much"); err != nil || len(out) != 1000 {
			t.Errorf("become %t, at the limit: %d bytes, %v", become, len(out), err)
		}
		for name, size := range files {
			data, err := conn.ReadFile(name)
			if fits := size <= 1000; fits != (err == nil) || !fits && (!errors.Is(err, ErrTooLarge) || len(data) > 0) || fits && len(data) != size {
				t.Errorf("become %t, %s: %d bytes, %.200v", become, name, len(data), err)
			}
		}
	}
}

func TestLocalConnector_MaxAnswer(t *testing.T) {
	write := func(n string) string { return "head -c " + n + " /dev/zero | tr '\\0' x" }
	endless := "while true; do echo xxxxxxxxxxxxxxxx; done"
	if runtime.GOOS == "windows" {
		write = func(n string) string { return "[Console]::Out.Write('x' * " + n + ")" }
		endless = "while ($true) { 'xxxxxxxxxxxxxxxx' }"
	}
	l := &LocalConnector{ctx: t.Context(), MaxAnswer: 1000}
	if out, err := l.ExecuteStdout(write("1000")); err != nil || len(out) != 1000 {
		t.Errorf("at the limit: %d bytes, %v", len(out), err)
	}
	for _, cmd := range []string{write("1001"), endless} {
		if out, err := l.ExecuteCommand(cmd); !errors.Is(err, ErrTooLarge) || out != "" || !strings.HasSuffix(err.Error(), tooLargeText) {
			t.Errorf("%s: %d bytes, %.200v", cmd, len(out), err)
		}
	}
	for size, want := range map[int]error{1000: nil, 1001: ErrTooLarge} {
		file := filepath.Join(t.TempDir(), "f")
		if err := os.WriteFile(file, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		if data, err := l.ReadFile(file); !errors.Is(err, want) || want == nil && len(data) != size {
			t.Errorf("a file of %d bytes: %d, %v", size, len(data), err)
		}
	}
	if _, err := l.ReadFile(filepath.Join(t.TempDir(), "none")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a missing file: %v", err)
	}
	if !OfReading(ErrTooLarge) {
		t.Error("the limit says something about the node")
	}
}

var _ io.Writer = (*answer)(nil)
