// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import "os"

// The setuid, setgid and sticky bits in their octal places, as chmod and a
// mode parsed from an octal string ("1777") have them. os.FileMode keeps
// them in flags of its own (os.ModeSticky), and its Perm drops both forms.
const (
	octalSetuid = 0o4000
	octalSetgid = 0o2000
	octalSticky = 0o1000
)

// ChmodBits returns the permission bits of a mode with its setuid, setgid
// and sticky bits, as chmod takes them (0o1777). The special bits may be
// given as the flags of os.FileMode or in their octal places.
func ChmodBits(mode os.FileMode) uint32 {
	bits := uint32(mode.Perm())
	if mode&os.ModeSetuid != 0 || mode&octalSetuid != 0 {
		bits |= octalSetuid
	}
	if mode&os.ModeSetgid != 0 || mode&octalSetgid != 0 {
		bits |= octalSetgid
	}
	if mode&os.ModeSticky != 0 || mode&octalSticky != 0 {
		bits |= octalSticky
	}
	return bits
}

// chmodMode returns the permission bits of a mode with its setuid, setgid
// and sticky bits as the flags of os.FileMode, as os.Chmod and the SFTP
// client take them.
func chmodMode(mode os.FileMode) os.FileMode {
	bits := ChmodBits(mode)
	m := os.FileMode(bits).Perm()
	if bits&octalSetuid != 0 {
		m |= os.ModeSetuid
	}
	if bits&octalSetgid != 0 {
		m |= os.ModeSetgid
	}
	if bits&octalSticky != 0 {
		m |= os.ModeSticky
	}
	return m
}
