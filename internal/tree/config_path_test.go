// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"os"
	"path/filepath"
	"testing"
)

// A path of the startup configuration that starts with ~/ is in the home
// directory, not under the directory of the configuration
// (doc/errors.md 4.1); a relative one is under it.
func TestConfigPathExpandsTheHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip(err)
	}
	c := &Config{dir: filepath.FromSlash("/etc/norca")}
	if got, want := c.Path("~/.ssh/norca_deployer"), filepath.Join(home, ".ssh", "norca_deployer"); got != want {
		t.Fatalf("~/: %s, want %s", got, want)
	}
	if got, want := c.Path("keys/id"), filepath.Join(filepath.FromSlash("/etc/norca"), "keys", "id"); got != want {
		t.Fatalf("relative: %s, want %s", got, want)
	}
}
