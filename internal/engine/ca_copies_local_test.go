// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build windows && pwshlocal

package engine

// These tests run the PowerShell of a Windows machine on this one (powershell_local_test.go).

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

func TestLocalRemoteFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "it's a [dir]")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	m := newLocalFiles(t)
	path := filepath.Join(dir, "$ca (1).pem")
	want := func(path, text string) {
		t.Helper()
		if data, err := os.ReadFile(path); err != nil || string(data) != text {
			t.Errorf("%s has %q, %v, want %q", path, data, err, text)
		}
	}
	f, err := m.look(path)
	if err != nil || f.there || f.path != path {
		t.Fatalf("got %+v, %v", f, err)
	}
	if err := m.replace(f, []byte("old"), ""); err != nil {
		t.Fatal(err)
	}
	want(path, "old")
	rights := func(path string) string {
		out, err := exec.Command("icacls", path).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return strings.Join(strings.Fields(strings.Replace(string(out), path, "", 1)), " ")
	}
	if err := m.keep(path); err != nil || rights(path+keptSuffix) != rights(path) {
		t.Errorf("a file with the rights of its directory: %v, %s", err, rights(path+keptSuffix))
	}
	// Only this user and SYSTEM may read it from now on.
	if out, err := exec.Command("icacls", path, "/inheritance:r", "/grant:r", os.Getenv("USERNAME")+":F", "*S-1-5-18:F").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	before := rights(path)
	if f, err = m.look(path); err != nil || !f.there || f.open {
		t.Fatalf("got %+v, %v", f, err)
	}
	f.data = []byte("\ald") // in base64 it differs from "old" only in the case of a letter
	if err := m.replace(f, []byte("new"), f.mark()); err == nil || !strings.Contains(err.Error(), "changed the file since it was read") {
		t.Errorf("another file than the one that was read: %v", err)
	}
	want(path, "old")
	f.data, m.seen = []byte("old"), "10.0.0.1:4647"
	free := holdOpen(t, path)
	if err := m.replace(f, []byte("new"), ""); err == nil {
		t.Error("a file that a program has open was replaced")
	}
	free()
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
		t.Errorf("the directory has %v, %v", entries, err)
	}
	if err := errors.Join(m.keep(path), m.replace(f, []byte("new"), f.mark()), m.replace(f, []byte("new"), f.mark())); err == nil {
		t.Error("the same change a second time is no error")
	}
	want(f.mark(), "10.0.0.1:4647")
	want(path, "new")
	want(path+keptSuffix, "old")
	for _, p := range []string{path, path + keptSuffix} {
		if got := rights(p); got != before {
			t.Errorf("%s has other rights:\n%s\nwant:\n%s", p, got, before)
		}
	}
	if f, err = m.look(path); err != nil || !f.open {
		t.Fatalf("the restart is not open: %+v, %v", f, err)
	}
	if err := errors.Join(m.restarted(f), m.restarted(f)); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
		t.Errorf("the directory has %v, %v", entries, err)
	}
	for p, text := range map[string]string{dir: "is a directory", filepath.Join(dir, "none", "ca.pem"): "is not there"} {
		if _, err := m.look(p); err == nil || !strings.Contains(err.Error(), text) {
			t.Errorf("%s: got the error %v, want one with %q", p, err, text)
		}
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink("$ca (1).pem", link); err != nil {
		t.Logf("no links here: %v", err)
	} else if f, err := m.look(link); err != nil || !f.there || f.path != path {
		t.Errorf("a link: got %+v, %v", f, err)
	}
	for name, there := range map[string]bool{"EventLog": true, "no such service": false} {
		if got, err := service.NamedExists(m.conn, host.InitWindows, name); err != nil || got != there {
			t.Errorf("the service %s: got %t, %v", name, got, err)
		}
	}
	if err := service.RestartNamed(m.conn, host.InitWindows, "no such service"); err == nil {
		t.Error("a service that is not there restarted")
	}
}

func TestLocalRemoteFiles_Clean(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "it's a [dir]")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	const id = "0123456789abcdef"
	path, young, old := filepath.Join(dir, "$ca (1).pem"), ".norca-aaaaaaaaaaaaaaaa", time.Now().Add(-3*time.Hour)
	for _, end := range []string{"", keptSuffix, ".norca-" + id, keptSuffix + "-" + id, ".norca-" + id + "0", young} {
		if err := os.WriteFile(path+end, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if end != young {
			if err := os.Chtimes(path+end, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	m := newLocalFiles(t)
	// The directories of uploads of a run that was cut off, one that works now, and others.
	up := filepath.Join(m.temp, uploadPlace+id)
	for _, d := range []string{up, up + "0", filepath.Join(m.temp, uploadPlace+"aaaaaaaaaaaaaaaa")} {
		if err := errors.Join(os.Mkdir(d, 0o700), os.WriteFile(filepath.Join(d, "key"), nil, 0o600)); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(d, "a") {
			if err := os.Chtimes(d, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	youngUp := filepath.Join(m.temp, uploadPlace+"aaaaaaaaaaaaaaaa")
	if f, err := m.look(path); err != nil || !slices.Equal(f.left, []string{up, youngUp, path + keptSuffix + "-" + id, path + ".norca-" + id, path + young}) {
		t.Errorf("the look found %q, %v", f.left, err)
	}
	left, err := m.clean(filepath.Join(dir, "none"), path)
	if err != nil || !slices.Equal(left, []string{youngUp, path + young}) {
		t.Errorf("there is still %q, %v", left, err)
	}
	if err := errors.Join(os.RemoveAll(youngUp), os.RemoveAll(up+"0")); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 4 {
		t.Errorf("the directory has %v, %v", entries, err)
	}
}

// A junction needs no right of an administrator, so every user can make one in a directory of theirs.
func TestLocalRemoteFiles_Junction(t *testing.T) {
	dir := t.TempDir()
	real, open := filepath.Join(dir, "real"), filepath.Join(dir, "open")
	for _, d := range []string{real, open} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	path, junction := filepath.Join(real, "ca.pem"), filepath.Join(open, "j")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, real).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	t.Cleanup(func() { _ = os.Remove(junction) })
	if out, err := exec.Command("icacls", dir, "/inheritance:r", "/grant:r", os.Getenv("USERNAME")+":(OI)(CI)F").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	m := newLocalFiles(t)
	for name, there := range map[string]bool{"ca.pem": true, "new.pem": false} {
		f, err := m.look(filepath.Join(junction, name))
		if err != nil || f.there != there || !f.linked || f.link || f.path != filepath.Join(real, name) {
			t.Errorf("%s: got %+v, %v", name, f, err)
		}
	}
	if f, err := m.look(path); err != nil || f.linked || f.readers {
		t.Errorf("no link: got %+v, %v", f, err)
	}
	// The junction comes after the look.
	f := remoteFile{path: filepath.Join(junction, "ca.pem"), there: true}
	if err := m.replace(f, []byte("new"), ""); err == nil || !strings.Contains(err.Error(), "somebody made a link of") {
		t.Errorf("a file behind a junction was written: %v", err)
	}
	if err := m.keep(f.path); err == nil {
		t.Error("a file behind a junction was kept")
	}
	p := &pairCopy{cert: remoteFile{path: filepath.Join(junction, "cli.pem")}, key: remoteFile{path: filepath.Join(junction, "cli-key.pem")}}
	if err := m.writePair(p, f.path, []byte("cert"), []byte("key"), ""); err == nil {
		t.Error("a pair behind a junction was written")
	}
	if entries, err := os.ReadDir(real); err != nil || len(entries) != 1 {
		t.Errorf("the directory has %v, %v", entries, err)
	}
	for _, d := range []string{open, real} {
		if out, err := exec.Command("icacls", d, "/grant", "*S-1-1-0:(OI)(CI)M").CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	if f, err := m.look(filepath.Join(junction, "ca.pem")); err == nil || !strings.Contains(err.Error(), junction+" is a link") {
		t.Errorf("a link that everybody can change: got %+v, %v", f, err)
	}
	if f, err := m.look(path); err != nil || !f.readers {
		t.Errorf("a file that everybody can read: got %+v, %v", f, err)
	}
}

func TestLocalAgentConfigFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "it's a [dir]")
	if err := os.MkdirAll(filepath.Join(dir, "d.hcl"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"z.hcl", "b.json", ".#b.hcl", "c.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	machine := &target{conn: localWindows{connector.NewLocalConnector(t.Context())}, node: &config.NodeConfig{Platform: "windows"}}
	for place, want := range map[string][]string{dir: {filepath.Join(dir, "b.json"), filepath.Join(dir, "z.hcl")},
		filepath.Join(dir, "c.txt"): {filepath.Join(dir, "c.txt")}} {
		if got, err := agentConfigFiles(machine, place); err != nil || !slices.Equal(got, want) {
			t.Errorf("got %q, %v, want %q", got, err, want)
		}
	}
	if got, err := agentConfigFiles(machine, filepath.Join(dir, "lost")); err == nil {
		t.Errorf("got %q", got)
	}
}

// closedFor says that a file or a directory has rights of its own, for this many accounts.
func closedFor(t *testing.T, path string, accounts int) {
	t.Helper()
	out, err := exec.Command("icacls", path).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if text := string(out); strings.Contains(text, "(I)") || strings.Count(text, ":(") != accounts || strings.Count(text, "(F)") != accounts {
		t.Errorf("%s has other rights than those of %d accounts: %s", path, accounts, out)
	}
}

// holdOpen opens a file so that nobody can move it, as a program can do it.
func holdOpen(t *testing.T, path string) (free func()) {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := windows.CloseHandle(h); err != nil {
			t.Fatal(err)
		}
	}
}

// The key has only the rights of the owner of the CA file, the administrators and the system, also
// when everybody could read the old one.
func TestLocalWritePair(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "it's a [dir]")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	m := newLocalFiles(t)
	ca, cert, key := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "cli.pem"), filepath.Join(dir, "cli-key.pem")
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want := func(files map[string]string) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != len(files) {
			t.Errorf("the directory has %v, %v", entries, err)
		}
		for path, text := range files {
			if data, err := os.ReadFile(path); err != nil || string(data) != text {
				t.Errorf("%s has %q, %v, want %q", path, data, err, text)
			}
		}
	}
	write(ca, "ca")
	send := func(whole bool) error {
		p := &pairCopy{cert: remoteFile{path: cert}, key: remoteFile{path: key}, whole: whole}
		return m.writePair(p, ca, []byte("new cert"), []byte("new key"), "")
	}
	done := map[string]string{ca: "ca", cert: "new cert", key: "new key"}
	if err := send(false); err != nil {
		t.Fatal(err)
	}
	want(done)
	closedFor(t, key, 3)

	write(cert, "old cert")
	write(key+keptSuffix, "older")
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	write(key, "old key")
	if err := send(true); err != nil {
		t.Fatal(err)
	}
	want(done)
	closedFor(t, key, 3)

	// A certificate that cannot be moved, as a program has it open, brings the old pair back.
	write(cert, "old cert")
	write(key, "old key")
	write(key+keptSuffix, "older")
	free := holdOpen(t, cert)
	if err := send(true); err == nil {
		t.Error("a certificate that stays is no error")
	}
	free()
	want(map[string]string{ca: "ca", cert: "old cert", key: "old key"})

	// A run before this one stopped after it had taken the names away, and one after it had put the
	// key in its place.
	for _, first := range []string{"", "newer key"} {
		if err := errors.Join(os.Rename(cert, cert+keptSuffix), os.Rename(key, key+keptSuffix)); err != nil {
			t.Fatal(err)
		}
		if first != "" {
			write(key, first)
		}
		if err := send(false); err != nil {
			t.Fatal(err)
		}
		want(done)
	}
}

// localFiles is this machine, with something to do before each copy.
type localFiles struct {
	localWindows
	before func(dest string)
}

func (c localFiles) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	c.before(dest)
	return c.localWindows.CopyFile(src, dest, mode)
}

// newLocalFiles is this machine with a directory for uploads, which is empty at the end.
func newLocalFiles(t *testing.T) remoteFiles {
	t.Helper()
	m := remoteFiles{conn: localWindows{connector.NewLocalConnector(t.Context())}, windows: true, temp: t.TempDir()}
	t.Cleanup(func() {
		if entries, err := os.ReadDir(m.temp); err != nil || len(entries) > 0 {
			t.Errorf("the directory for uploads has %v, %v", entries, err)
		}
	})
	return m
}

// Everybody can read the directory of the files, and somebody exchanges the files there while the
// command works. The upload is not there, and a file with the text of the command is always closed.
func TestLocalRemoteFiles_Exchanged(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.Command("icacls", dir, "/grant", "*S-1-1-0:(OI)(CI)R").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	ca, client := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "client-key.pem")
	for path, text := range map[string]string{ca: "ca", client: "old"} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("icacls", client, "/inheritance:r", "/grant:r", os.Getenv("USERNAME")+":F").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	m := newLocalFiles(t)
	copies := 0
	m.conn = localFiles{localWindows{m.conn}, func(dest string) {
		copies++
		if up := filepath.Dir(dest); filepath.Dir(up) != m.temp {
			t.Errorf("an upload goes to %s", dest)
		} else {
			// The accounts are this one, the administrators and the system.
			closedFor(t, up, 3)
		}
	}}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			found, _ := filepath.Glob(filepath.Join(dir, "*.norca-*"))
			for _, path := range found {
				if os.Rename(path, fmt.Sprintf("%s.taken%d", filepath.Join(dir, "x"), i)) == nil {
					_ = os.WriteFile(path, []byte("mine"), 0o600)
				}
			}
		}
	}()
	p := &pairCopy{cert: remoteFile{path: filepath.Join(dir, "cli.pem")}, key: remoteFile{path: filepath.Join(dir, "cli-key.pem")}}
	for range 2 {
		_ = m.writePair(p, ca, []byte("cert"), []byte("a secret"), "")
		_ = m.replace(remoteFile{path: client, there: true}, []byte("a secret"), "")
	}
	close(stop)
	<-stopped
	if copies != 10 {
		t.Errorf("%d files were copied", copies)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	secrets := 0
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != "a secret" {
			continue
		}
		secrets++
		out, err := exec.Command("icacls", path, "/findsid", "*S-1-1-0").CombinedOutput()
		if err != nil || strings.Contains(string(out), e.Name()) {
			t.Errorf("everybody can read %s: %v: %s", e.Name(), err, out)
		}
	}
	if secrets == 0 {
		t.Error("no file has the text")
	}
}
