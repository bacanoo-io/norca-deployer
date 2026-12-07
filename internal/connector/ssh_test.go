// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// With become, FileExists answers "no" only when the file is missing; a
// failure of sudo (it asks for a password) is an error, not "no".
func TestFileExistsWithBecome(t *testing.T) {
	t.Run("sudo fails", func(t *testing.T) {
		srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, func(string, []byte) (string, string, uint32) {
			return "", "sudo: a password is required\n", 1
		})
		conn := srv.connect(t, true, nil)
		ok, err := conn.FileExists("/etc/norca.d/norca.hcl")
		if err == nil || !strings.Contains(err.Error(), "a password is required") {
			t.Fatalf("FileExists = %t, %v; want the error of sudo", ok, err)
		}
	})

	t.Run("present and missing", func(t *testing.T) {
		srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, shellExec(t))
		conn := srv.connect(t, true, nil)
		dir := t.TempDir()
		present := filepath.Join(dir, "present")
		if err := os.WriteFile(present, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if ok, err := conn.FileExists(present); err != nil || !ok {
			t.Fatalf("present: %t, %v", ok, err)
		}
		if ok, err := conn.FileExists(filepath.Join(dir, "missing")); err != nil || ok {
			t.Fatalf("missing: %t, %v", ok, err)
		}
	})
}

// With become the mode of a symbolic link is that of its target, as over
// SFTP and locally: the link itself is always 777, and a file reached by a
// link would get its mode set on every apply (review of
// fix/review-2026-12-01, B9).
func TestFileModeWithBecomeFollowsALink(t *testing.T) {
	srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, shellExec(t))
	conn := srv.connect(t, true, nil)
	dir := t.TempDir()
	target := filepath.Join(dir, "norca.hcl")
	if err := os.WriteFile(target, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o640); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.hcl")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if m, err := conn.FileMode(link); err != nil || m != 0o640 {
		t.Fatalf("FileMode(link) = %o, %v; want 640", m, err)
	}
}

// With become a mode with the sticky bit keeps it, whether given with the
// flags of os.FileMode or in its octal places (review of
// fix/review-2026-12-01, B4).
func TestMkdirAllWithBecomeKeepsTheSpecialBits(t *testing.T) {
	srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, shellExec(t))
	conn := srv.connect(t, true, nil)
	for i, mode := range []os.FileMode{os.FileMode(0o1755), os.ModeSticky | 0o755} {
		dir := filepath.Join(t.TempDir(), "shared")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := conn.MkdirAll(dir, mode); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode()&os.ModeSticky == 0 || fi.Mode().Perm() != 0o755 {
			t.Fatalf("case %d: mode %v, want the sticky bit and 755", i, fi.Mode())
		}
	}
}

// With become a directory gets its mode on every apply; mode 0 only creates
// it (a volume without mode whose directory the workload restricted).
func TestMkdirAllWithBecome(t *testing.T) {
	srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, shellExec(t))
	conn := srv.connect(t, true, nil)
	dir := filepath.Join(t.TempDir(), "volume")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := conn.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if m := modeOf(t, dir); m != 0o700 {
		t.Fatalf("mode %o, want 700", m)
	}
	if err := os.Chmod(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := conn.MkdirAll(dir, 0); err != nil {
		t.Fatal(err)
	}
	if m := modeOf(t, dir); m != 0o750 {
		t.Fatalf("mode 0 changed the mode to %o", m)
	}
}

// With become, ReadFile of a missing file is os.ErrNotExist, as over SFTP
// and on the local connector; a failure of sudo is not (doc/errors.md 6.1).
func TestReadFileWithBecome(t *testing.T) {
	t.Run("missing and present", func(t *testing.T) {
		srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, shellExec(t))
		conn := srv.connect(t, true, nil)
		dir := t.TempDir()
		if _, err := conn.ReadFile(filepath.Join(dir, "missing")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing: %v, want os.ErrNotExist", err)
		}
		present := filepath.Join(dir, "present")
		if err := os.WriteFile(present, []byte("LIBVIRTD_ARGS=\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if data, err := conn.ReadFile(present); err != nil || string(data) != "LIBVIRTD_ARGS=\n" {
			t.Fatalf("present: %q, %v", data, err)
		}
	})

	t.Run("sudo fails", func(t *testing.T) {
		srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, func(string, []byte) (string, string, uint32) {
			return "", "sudo: a password is required\n", 1
		})
		conn := srv.connect(t, true, nil)
		_, err := conn.ReadFile("/etc/default/libvirtd")
		if err == nil || errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "a password is required") {
			t.Fatalf("ReadFile = %v; want the error of sudo", err)
		}
	})
}

// What sudo or the login writes to standard error ("sudo: unable to
// resolve host x") is no part of an answer that is parsed: ExecuteStdout
// returns standard output alone, and a failure still says what standard
// error said (doc/errors.md 1.6).
func TestExecuteStdoutLeavesStandardErrorOut(t *testing.T) {
	srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, func(cmd string, _ []byte) (string, string, uint32) {
		if strings.Contains(cmd, "fail") {
			return "", "sudo: unable to resolve host n1\nboom\n", 1
		}
		return "active\n", "sudo: unable to resolve host n1\n", 0
	})
	conn := srv.connect(t, true, nil)
	if out, err := ExecuteStdout(conn, "systemctl is-active norca"); err != nil || out != "active\n" {
		t.Fatalf("ExecuteStdout = %q, %v", out, err)
	}
	if out, err := conn.ExecuteCommand("systemctl is-active norca"); err != nil || !strings.Contains(out, "unable to resolve") {
		t.Fatalf("ExecuteCommand = %q, %v; want standard error with it", out, err)
	}
	if _, err := ExecuteStdout(conn, "fail"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("a failure: %v, want the standard error in it", err)
	}
}
