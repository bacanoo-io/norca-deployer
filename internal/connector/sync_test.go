// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
