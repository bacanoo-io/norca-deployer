// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package engine

import (
	"os"
	"syscall"
)

// ownedByUser says whether a file or a directory belongs to the user of this process. In
// /tmp others can have one with the same name.
func ownedByUser(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}

// mayAdd is the error of a user who may not make a file or a directory in dir. It asks
// for the right and makes nothing. TestLocalWriters does not see it, as it is not of os.
func mayAdd(dir string, _ bool) error {
	const writeAndSearch = 0x2 | 0x1 // W_OK and X_OK of unistd.h
	return syscall.Access(dir, writeAndSearch)
}
