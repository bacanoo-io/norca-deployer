// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// MoveFile gives a file another name, also over a file that is there, and returns when the disk
// has the new name. os.Rename does not wait for that, so a power failure can take back a rename
// that a run went on from.
func MoveFile(from, to string) error {
	err := whileShared(to, func() error { return moveFile(from, to) })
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

// RemoveFile removes a file, also while another process reads it.
func RemoveFile(path string) error {
	return whileShared(path, func() error { return os.Remove(path) })
}

// ReadFile reads a file, also while another process replaces it.
func ReadFile(path string) (data []byte, err error) {
	err = whileShared(path, func() error {
		data, err = os.ReadFile(path)
		return err
	})
	return data, err
}

// sharedWait is how long a change of a file waits for the end of those who read it, and a reader
// for the end of a change.
const sharedWait = 2 * time.Second

// whileShared reads or changes a file, and tries it again while another process has the file open.
// Windows refuses a change then, and it refuses to open a file that is replaced now. The other one
// can be another run of the deployer, or a program that looks at each new file. The error is that
// of a file without the rights, so it can also stay.
func whileShared(path string, do func() error) error {
	for end := time.Now().Add(sharedWait); ; time.Sleep(10 * time.Millisecond) {
		err := do()
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) || !time.Now().Before(end) {
			return err
		}
		if info, statErr := os.Stat(path); statErr == nil && info.IsDir() {
			return err
		}
	}
}
