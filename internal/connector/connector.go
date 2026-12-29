// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"io"
	"os"
)

// Connector defines a unified interface for local and remote command execution and file transfer.
type Connector interface {
	// ExecuteCommand runs a command on the target host and returns its output.
	// Query and Change say what the command does, which a PreviewConn needs.
	ExecuteCommand(cmd string) (string, error)

	// CopyFile streams data from a reader to a destination path on the target host.
	CopyFile(srcReader io.Reader, destPath string, mode os.FileMode) error

	// ReadFile reads the full contents of a file on the target host.
	ReadFile(remotePath string) ([]byte, error)

	// FileExists checks whether a file exists on the target host.
	FileExists(path string) (bool, error)

	// MkdirAll creates a directory including any necessary parent
	// directories, and sets the mode of the directory whether it was created
	// or not (not on Windows); mode 0 creates it and leaves the mode alone.
	MkdirAll(dirPath string, mode os.FileMode) error

	// Close releases any open connections and resources.
	Close() error
}

// StdoutRunner is a connector that runs a command and returns its standard
// output alone. What the node's login or sudo writes to standard error on
// every command ("sudo: unable to resolve host x") is then no part of an
// answer that is parsed. A failed command's error carries both.
type StdoutRunner interface {
	ExecuteStdout(cmd string) (string, error)
}

// ExecuteStdout runs cmd and returns its standard output; a connector that
// cannot tell the two apart returns both, as ExecuteCommand does.
func ExecuteStdout(conn Connector, cmd string) (string, error) {
	if r, ok := conn.(StdoutRunner); ok {
		return r.ExecuteStdout(cmd)
	}
	return conn.ExecuteCommand(cmd)
}

// Chmoder is a connector that reads and sets the permission bits of a file
// of the node. SyncFile uses it to correct the mode of a file whose content
// is right already. A node without POSIX modes (Windows) answers
// errors.ErrUnsupported.
type Chmoder interface {
	// FileMode returns the permission bits of a file or a directory, with the
	// setuid, setgid and sticky bits as the flags of os.FileMode.
	FileMode(path string) (os.FileMode, error)
	// Chmod sets the permission bits of a file.
	Chmod(path string, mode os.FileMode) error
}
