// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package engine

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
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

// A run of root leaves the directories of other users alone.
func TestRemoveOldReadDirs_OfAnotherUser(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("only root can give a directory to another user")
	}
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	ended := exec.CommandContext(t.Context(), "true")
	if err := ended.Run(); err != nil {
		t.Fatal(err)
	}
	then := time.Now().Add(-48 * time.Hour)
	dirs := map[int]string{}
	for uid := range 2 {
		dirs[uid] = filepath.Join(temp, fmt.Sprintf("%s%d-%d", readDirPrefix, ended.Process.Pid, uid))
		if err := errors.Join(os.Mkdir(dirs[uid], 0o700), os.Chown(dirs[uid], uid, 0), os.Chtimes(dirs[uid], then, then)); err != nil {
			t.Fatal(err)
		}
	}
	removeOldReadDirs()
	for uid, dir := range dirs {
		if _, err := os.Lstat(dir); (err == nil) != (uid != 0) {
			t.Errorf("the directory of the user %d: %v", uid, err)
		}
	}
}
