// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// A Windows binary staged earlier (norca.exe.new) whose run ended before
// the restart is removed when the plan goes back to the binary the node
// runs: a later restart must not swap it in.
func TestSyncLocalFileRemovesAStaleStagedWindowsBinary(t *testing.T) {
	local := filepath.Join(t.TempDir(), "norca.exe")
	if err := os.WriteFile(local, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	const exe = `C:\Program Files\norca\bin\norca.exe`
	c := NewFakeConnector()
	c.Handler = func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "Get-FileHash") {
			return "abc123\r\n", nil, true
		}
		return "", nil, false
	}
	changed, err := SyncLocalFile(c, local, "abc123", exe, 0o755, true)
	if err != nil || changed {
		t.Fatalf("changed=%t err=%v", changed, err)
	}
	var removed bool
	for _, cmd := range c.Commands {
		if strings.Contains(cmd, "Remove-Item") && strings.Contains(cmd, PSQuote(exe+PendingSuffix)) {
			removed = true
		}
	}
	if !removed {
		t.Fatalf("the staged binary is not removed:\n%s", strings.Join(c.Commands, "\n"))
	}
	if len(c.Files) != 0 {
		t.Fatalf("copied although unchanged: %v", c.Files)
	}
}

// A file with the right content and a wrong mode gets its mode, as put_file
// of the install script does; that is a change.
func TestSyncFileCorrectsTheMode(t *testing.T) {
	content := []byte("key\n")

	t.Run("fake", func(t *testing.T) {
		c := NewFakeConnector()
		c.Files["/etc/norca.d/tls/key.pem"] = content
		c.Modes["/etc/norca.d/tls/key.pem"] = 0o644
		changed, err := SyncFile(c, "/etc/norca.d/tls/key.pem", content, 0o600)
		if err != nil || !changed || c.Modes["/etc/norca.d/tls/key.pem"] != 0o600 {
			t.Fatalf("changed=%t err=%v mode=%o", changed, err, c.Modes["/etc/norca.d/tls/key.pem"])
		}
		if changed, err := SyncFile(c, "/etc/norca.d/tls/key.pem", content, 0o600); err != nil || changed {
			t.Fatalf("second sync: changed=%t err=%v", changed, err)
		}
	})

	check := func(t *testing.T, conn Connector) {
		t.Helper()
		p := filepath.Join(t.TempDir(), "key.pem")
		if err := os.WriteFile(p, content, 0o644); err != nil {
			t.Fatal(err)
		}
		changed, err := SyncFile(conn, p, content, 0o600)
		if err != nil || !changed {
			t.Fatalf("changed=%t err=%v", changed, err)
		}
		if m := modeOf(t, p); m != 0o600 {
			t.Fatalf("mode %o, want 600", m)
		}
		if changed, err := SyncFile(conn, p, content, 0o600); err != nil || changed {
			t.Fatalf("second sync: changed=%t err=%v", changed, err)
		}
	}
	t.Run("local", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX modes")
		}
		check(t, NewLocalConnector(context.Background()))
	})
	t.Run("ssh with become", func(t *testing.T) {
		srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, shellExec(t))
		check(t, srv.connect(t, true, nil))
	})
	t.Run("ssh as root", func(t *testing.T) {
		srv := startSSHServerFS(t, shellExec(t))
		check(t, srv.connect(t, false, nil))
	})
}
