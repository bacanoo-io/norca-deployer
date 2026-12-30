// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package state

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// MoveFile gives a file another name, also over a file that is there, and returns when the disk
// has the new name. After an error of the disk the file can have the new name all the same.
func MoveFile(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	if err := SyncDir(filepath.Dir(to)); err != nil || filepath.Dir(from) == filepath.Dir(to) {
		return err
	}
	return SyncDir(filepath.Dir(from))
}

// SyncDir waits until the disk has the names in a directory. It is no error when the file system
// cannot do that, or when the user may not read the directory.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if errors.Is(err, os.ErrPermission) {
		return nil
	}
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, errors.ErrUnsupported) {
		return err
	}
	return nil
}

// RemoveFile removes a file, also while another process reads it.
func RemoveFile(path string) error { return os.Remove(path) }

// ReadFile reads a file, also while another process replaces it.
func ReadFile(path string) ([]byte, error) { return os.ReadFile(path) }
