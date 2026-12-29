// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package engine

import (
	"os"
	"syscall"
	"testing"
)

// Everybody can make a directory with this name in /tmp.
func TestOwnedByUser(t *testing.T) {
	dir := t.TempDir()
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !ownedByUser(info) {
		t.Error("a directory of this user is not its own")
	}
	info.Sys().(*syscall.Stat_t).Uid++
	if ownedByUser(info) {
		t.Error("a directory of another user is that of this one")
	}
}
