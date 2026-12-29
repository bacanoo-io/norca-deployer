// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"
)

// SyncFile writes content to a remote file unless it already has exactly
// that content; a file with that content and another mode gets the mode
// (when the connector is a Chmoder). It reports whether the file changed.
func SyncFile(conn Connector, path string, content []byte, mode os.FileMode) (bool, error) {
	if current, err := conn.ReadFile(path); err == nil && bytes.Equal(current, content) {
		return syncMode(conn, path, mode)
	}
	if err := conn.CopyFile(bytes.NewReader(content), path, mode); err != nil {
		return false, fmt.Errorf("failed to write %s: %w", path, err)
	}
	return true, nil
}

// syncMode sets the mode of a file that has another one; it reports whether
// it did.
func syncMode(conn Connector, path string, mode os.FileMode) (bool, error) {
	c, ok := conn.(Chmoder)
	if !ok || mode == 0 {
		return false, nil
	}
	got, err := c.FileMode(path)
	if errors.Is(err, errors.ErrUnsupported) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to read the mode of %s: %w", path, err)
	}
	if got.Perm() == mode.Perm() {
		return false, nil
	}
	if err := c.Chmod(path, mode.Perm()); err != nil {
		return false, fmt.Errorf("failed to set the mode of %s: %w", path, err)
	}
	return true, nil
}

// RemoteSHA256 returns the digest of a remote file, or "" if it is missing.
// Over a PreviewConn a file that was written has the digest it gets.
func RemoteSHA256(conn Connector, path string, windows bool) string {
	if p, ok := conn.(*PreviewConn); ok {
		if sha, ok := p.writtenSHA256(path); ok {
			return sha
		}
	}
	var cmd string
	if windows {
		cmd = "if (Test-Path -LiteralPath " + PSQuote(path) + ") { (Get-FileHash -Algorithm SHA256 -LiteralPath " +
			PSQuote(path) + ").Hash.ToLower() }"
	} else {
		cmd = "sha256sum " + ShellQuote(path) + " 2>/dev/null"
	}
	out, err := Query(conn, cmd)
	if err != nil {
		return ""
	}
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return ""
	}
	return strings.ToLower(fields[0])
}

// PendingSuffix marks a Windows binary waiting for the service restart: a
// running .exe cannot be replaced.
const PendingSuffix = ".new"

// SyncLocalFile copies a local file to the node unless the remote file has
// the same digest. On Linux the file is replaced atomically by rename, so a
// running binary keeps working until the restart. On Windows a changed
// binary is staged as <path>.new and swapped in by the restart; a staged
// binary of an earlier run is removed when the node already has the wanted
// one, so that a later restart does not swap it in. A PreviewConn gets one
// change with the final name.
func SyncLocalFile(conn Connector, localPath, sha, remotePath string, mode os.FileMode, windows bool) (bool, error) {
	preview, _ := conn.(*PreviewConn)
	if RemoteSHA256(conn, remotePath, windows) == sha {
		if windows && preview != nil {
			staged, err := preview.FileExists(remotePath + PendingSuffix)
			if err == nil {
				_, err = preview.Remove(remotePath+PendingSuffix, staged)
			}
			return false, err
		}
		if windows {
			staged := PSQuote(remotePath + PendingSuffix)
			cmd := "if (Test-Path -LiteralPath " + staged + ") { Remove-Item -Force -LiteralPath " + staged + " }"
			if out, err := conn.ExecuteCommand(cmd); err != nil {
				return false, fmt.Errorf("failed to remove the staged %s: %w (output: %s)", remotePath+PendingSuffix, err, out)
			}
		}
		return false, nil
	}
	f, err := os.Open(localPath)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if preview != nil {
		return true, preview.writeDigest(remotePath, sha, mode)
	}

	staged := remotePath + PendingSuffix
	if err := conn.CopyFile(f, staged, mode); err != nil {
		return false, fmt.Errorf("failed to copy %s: %w", remotePath, err)
	}
	if windows {
		return true, nil
	}
	cmd := "mv -f " + ShellQuote(staged) + " " + ShellQuote(remotePath)
	if out, err := conn.ExecuteCommand(cmd); err != nil {
		return false, fmt.Errorf("failed to install %s: %w (output: %s)", remotePath, err, out)
	}
	return true, nil
}
