// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"os"
	"syscall"
)

// ownedByUser is true: each user of Windows has a temporary directory of its own.
func ownedByUser(os.FileInfo) bool { return true }

// mayAdd is the error of a user who may not make a file (or a directory) in dir. It asks
// for the right and makes nothing. TestLocalWriters does not see it, as it is not of os.
func mayAdd(dir string, aDirectory bool) error {
	const addFile, addSubdirectory, shareDelete = 0x2, 0x4, 0x4 // winnt.h
	access := uint32(addFile)
	if aDirectory {
		access = addSubdirectory
	}
	name, err := syscall.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	h, err := syscall.CreateFile(name, access, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|shareDelete, nil,
		syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	return syscall.CloseHandle(h)
}
