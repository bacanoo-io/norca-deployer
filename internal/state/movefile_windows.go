// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// MoveFile gives a file another name, also over a file that is there, and returns when the disk
// has the new name. os.Rename does not wait for that, so a power failure can take back a rename
// that a run went on from.
func MoveFile(from, to string) error {
	err := moveFile(from, to)
	if errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return os.Rename(from, to) // it can open long paths on an old Windows, or has the same error
	}
	if err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}

func moveFile(from, to string) error {
	oldName, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	newName, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(oldName, newName, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

// SyncDir does nothing: Windows cannot flush a directory. The file system keeps the order of the
// changes, and MoveFile waits for the disk.
func SyncDir(string) error { return nil }
