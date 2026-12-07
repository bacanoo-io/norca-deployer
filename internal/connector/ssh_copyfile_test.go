// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// recorder logs what the SFTP server sees, in order.
type recorder struct {
	mu     sync.Mutex
	events []string
}

func (r *recorder) add(e string) {
	r.mu.Lock()
	r.events = append(r.events, e)
	r.mu.Unlock()
}

func (r *recorder) index(e string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, v := range r.events {
		if v == e {
			return i
		}
	}
	return -1
}

type recWriter struct {
	io.WriterAt
	rec *recorder
}

func (w recWriter) WriteAt(p []byte, off int64) (int, error) {
	w.rec.add("write")
	return w.WriterAt.WriteAt(p, off)
}

type putFunc func(*sftp.Request) (io.WriterAt, error)

func (f putFunc) Filewrite(r *sftp.Request) (io.WriterAt, error) { return f(r) }

type cmdFunc func(*sftp.Request) error

func (f cmdFunc) Filecmd(r *sftp.Request) error { return f(r) }

// renameCmd adds the posix-rename extension to a cmdFunc.
type renameCmd struct {
	cmdFunc
	rename func(*sftp.Request) error
}

func (c renameCmd) PosixRename(r *sftp.Request) error { return c.rename(r) }

// newSFTPConnector returns a connector whose SFTP client talks to an in-memory
// server that records the order of the operations. failSetstat makes every
// chmod fail.
func newSFTPConnector(t *testing.T, windows, failSetstat bool) (*SSHConnector, *recorder) {
	t.Helper()
	rec := &recorder{}
	h := sftp.InMemHandler()
	put, cmd := h.FilePut, h.FileCmd
	h.FilePut = putFunc(func(r *sftp.Request) (io.WriterAt, error) {
		w, err := put.Filewrite(r)
		rec.add("open")
		rec.add("open " + r.Filepath)
		return recWriter{w, rec}, err
	})
	renamer := cmd.(sftp.PosixRenameFileCmder)
	h.FileCmd = renameCmd{rename: func(r *sftp.Request) error {
		rec.add("rename " + r.Filepath + " " + r.Target)
		return renamer.PosixRename(r)
	}, cmdFunc: func(r *sftp.Request) error {
		if r.Method == "Setstat" {
			rec.add("chmod")
			if r.AttrFlags().Permissions {
				rec.add(fmt.Sprintf("chmod %s %o", r.Filepath, r.Attributes().FileMode().Perm()))
				// With the setuid, setgid and sticky bits.
				rec.add(fmt.Sprintf("mode %s %04o", r.Filepath, r.Attributes().Mode&0o7777))
			}
			if failSetstat {
				return errors.New("operation not permitted")
			}
			// The in-memory server keeps no modes, and its Setstat
			// cannot open a directory: a change of the mode only is
			// recorded.
			if !r.AttrFlags().Size {
				return nil
			}
		}
		return cmd.Filecmd(r)
	}}

	clientRead, serverWrite := io.Pipe()
	serverRead, clientWrite := io.Pipe()
	srv := sftp.NewRequestServer(struct {
		io.Reader
		io.WriteCloser
	}{serverRead, serverWrite}, h)
	// Serve returns when the client closes its side; closing the server then
	// ends the other pipe, which lets the client's Close return.
	go func() {
		_ = srv.Serve()
		_ = srv.Close()
	}()

	client, err := sftp.NewClientPipe(clientRead, clientWrite)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return &SSHConnector{sftpClient: client, windows: windows}, rec
}

// failingReader returns some data, then an error: a broken transfer.
type failingReader struct{ sent bool }

func (r *failingReader) Read(p []byte) (int, error) {
	if r.sent {
		return 0, errors.New("connection reset")
	}
	r.sent = true
	return copy(p, "partial"), nil
}

// As root the file is written to a temporary file next to it and renamed
// into place: a broken transfer leaves the old file whole.
func TestCopyFileReplacesTheFileByRename(t *testing.T) {
	conn, rec := newSFTPConnector(t, false, false)
	const dest = "/etc/norca.d/norca.hcl"
	if err := conn.CopyFile(strings.NewReader("old\n"), dest, 0o640); err != nil {
		t.Fatal(err)
	}
	if rec.index("open "+dest) >= 0 {
		t.Fatalf("the destination was opened for writing: %v", rec.events)
	}
	renamed := false
	for _, e := range rec.events {
		if strings.HasPrefix(e, "rename ") && strings.HasSuffix(e, " "+dest) {
			renamed = true
		}
	}
	if !renamed {
		t.Fatalf("no rename into place: %v", rec.events)
	}

	if err := conn.CopyFile(&failingReader{}, dest, 0o640); err == nil {
		t.Fatal("a broken transfer succeeded")
	}
	f, err := conn.sftpClient.Open(dest)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(f)
	_ = f.Close()
	if string(data) != "old\n" {
		t.Fatalf("after a broken transfer the file is %q", data)
	}
	entries, err := conn.sftpClient.ReadDir("/etc/norca.d")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("files left behind: %v", names)
	}
}

// A private key must never be written into a file with the default mode: the
// mode is set first.
func TestCopyFileSetsTheModeBeforeWriting(t *testing.T) {
	conn, rec := newSFTPConnector(t, false, false)
	if err := conn.CopyFile(strings.NewReader("-----BEGIN EC PRIVATE KEY-----"), "/key.pem", 0600); err != nil {
		t.Fatal(err)
	}
	chmod, write := rec.index("chmod"), rec.index("write")
	if chmod < 0 || write < 0 {
		t.Fatalf("events = %v, want a chmod and a write", rec.events)
	}
	if chmod > write {
		t.Fatalf("the content was written before the chmod: %v", rec.events)
	}
}

// When the mode cannot be set, nothing is written (fail closed).
func TestCopyFileFailsClosedWhenTheModeCannotBeSet(t *testing.T) {
	conn, rec := newSFTPConnector(t, false, true)
	err := conn.CopyFile(strings.NewReader("secret"), "/key.pem", 0600)
	if err == nil || !strings.Contains(err.Error(), "mode") {
		t.Fatalf("err = %v, want the failed chmod", err)
	}
	if rec.index("write") >= 0 {
		t.Fatalf("content was written although the chmod failed: %v", rec.events)
	}
}

// Windows SFTP servers do not map POSIX modes: there a failed chmod is not
// an error.
func TestCopyFileToleratesAFailedModeOnWindows(t *testing.T) {
	conn, rec := newSFTPConnector(t, true, true)
	if err := conn.CopyFile(strings.NewReader("data"), "/file.txt", 0644); err != nil {
		t.Fatal(err)
	}
	if rec.index("write") < 0 {
		t.Fatalf("nothing was written: %v", rec.events)
	}
}

func TestNewSSHConnectorRequiresAHostKeyCheck(t *testing.T) {
	_, err := NewSSHConnector(SSHOptions{Host: "127.0.0.1", Port: 1, User: "root", Password: "x"})
	if err == nil || !strings.Contains(err.Error(), "host key") {
		t.Fatalf("err = %v, want a refusal without a host key check", err)
	}
}

// As root (no become) a directory gets its mode on every apply, as with
// become and in the install script; mode 0 only creates it.
func TestMkdirAllSetsTheModeOverSFTP(t *testing.T) {
	conn, rec := newSFTPConnector(t, false, false)
	if err := conn.MkdirAll("/etc/norca.d/tls", 0o700); err != nil {
		t.Fatal(err)
	}
	if rec.index("chmod /etc/norca.d/tls 700") < 0 {
		t.Fatalf("the mode was not set: %v", rec.events)
	}
	if err := conn.MkdirAll("/srv/volume", 0); err != nil {
		t.Fatal(err)
	}
	for _, e := range rec.events {
		if strings.HasPrefix(e, "chmod /srv/volume") {
			t.Fatalf("mode 0 changed the mode: %v", rec.events)
		}
	}
}

// A mode with the sticky, setgid or setuid bit keeps it, whether it is
// given with the flags of os.FileMode or in its octal places, as a mode
// parsed from "1777" is (review of fix/review-2026-12-01, B4).
func TestMkdirAllKeepsTheSpecialBitsOverSFTP(t *testing.T) {
	conn, rec := newSFTPConnector(t, false, false)
	for _, tc := range []struct {
		mode os.FileMode
		want string
	}{
		{os.FileMode(0o1777), "mode /tmp/shared 1777"},
		{os.ModeSticky | 0o777, "mode /tmp/shared 1777"},
		{os.FileMode(0o2775), "mode /srv/team 2775"},
		{os.ModeSetgid | 0o775, "mode /srv/team 2775"},
	} {
		dir := strings.Fields(tc.want)[1]
		if err := conn.MkdirAll(dir, tc.mode); err != nil {
			t.Fatal(err)
		}
		if rec.index(tc.want) < 0 {
			t.Fatalf("mode %v: no %q in %v", tc.mode, tc.want, rec.events)
		}
	}
}

// A Windows SFTP server does not map modes: a failed chmod is no error.
func TestMkdirAllToleratesAFailedModeOnWindows(t *testing.T) {
	conn, _ := newSFTPConnector(t, true, true)
	if err := conn.MkdirAll(`C:\norca\apps`, 0o755); err != nil {
		t.Fatal(err)
	}
}

// A copy with sudo whose install fails (sudo asks for a password, the
// command is refused) removes its temporary file: the content may be a
// secret (doc/errors.md 5.2).
func TestCopyFileBecomeRemovesTheTemporaryFileWhenTheInstallFails(t *testing.T) {
	srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, func(string, []byte) (string, string, uint32) {
		return "", "sudo: a password is required", 1
	})
	conn := srv.connect(t, true, nil)
	_ = conn.sftpClient.MkdirAll("/tmp")

	err := conn.CopyFile(strings.NewReader("the secret"), "/etc/norca.d/key.pem", 0o600)
	if err == nil || !strings.Contains(err.Error(), "password is required") {
		t.Fatalf("CopyFile = %v, want the failure of sudo", err)
	}
	left, err := conn.sftpClient.ReadDir("/tmp")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range left {
		t.Errorf("left in /tmp: %s", f.Name())
	}
}
