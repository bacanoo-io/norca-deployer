// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build windows && pwshlocal

package engine

// These tests run the PowerShell of a Windows machine on this one (powershell_local_test.go).

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
	m := remoteFiles{conn: localWindows{connector.NewLocalConnector(t.Context())}, windows: true}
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
	if err := errors.Join(m.keep(path), m.replace(f, []byte("new"), f.mark())); err != nil {
		t.Fatal(err)
	}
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
	m := remoteFiles{conn: localWindows{connector.NewLocalConnector(t.Context())}, windows: true}
	if f, err := m.look(path); err != nil || !slices.Equal(f.left, []string{path + keptSuffix + "-" + id, path + ".norca-" + id, path + young}) {
		t.Errorf("the look found %q, %v", f.left, err)
	}
	left, err := m.clean(filepath.Join(dir, "none"), path)
	if err != nil || !slices.Equal(left, []string{path + young}) {
		t.Errorf("there is still %q, %v", left, err)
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
	m := remoteFiles{conn: localWindows{connector.NewLocalConnector(t.Context())}, windows: true}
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

// The key has only the rights of the owner of the CA file, the administrators and the system, also
// when everybody could read the old one.
func TestLocalSwapPair(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "it's a [dir]")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	conn := localWindows{connector.NewLocalConnector(t.Context())}
	files := remoteFiles{conn: conn, windows: true}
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
	send := func(whole bool, upCert string) error {
		t.Helper()
		if err := files.pairPlaces(ca, cert+".up", key+".up"); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(conn.CopyFile(strings.NewReader("new key"), key+".up", 0o600), conn.CopyFile(strings.NewReader("new cert"), cert+".up", 0o600)); err != nil {
			t.Fatal(err)
		}
		p := &pairCopy{cert: remoteFile{path: cert}, key: remoteFile{path: key}, whole: whole}
		return files.swapPair(p, upCert, key+".up", "")
	}
	done := map[string]string{ca: "ca", cert: "new cert", key: "new key"}
	if err := send(false, cert+".up"); err != nil {
		t.Fatal(err)
	}
	want(done)
	out, err := exec.Command("icacls", key).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if text := string(out); strings.Contains(text, "(I)") || strings.Count(text, ":(") != 3 || strings.Count(text, ":(F)") != 3 {
		t.Errorf("the key has other rights than those of three accounts: %s", out)
	}

	write(cert, "old cert")
	write(key, "old key")
	write(key+keptSuffix, "older")
	if err := send(true, cert+".up"); err != nil {
		t.Fatal(err)
	}
	want(done)

	// A certificate that cannot be moved brings the old pair back.
	write(cert, "old cert")
	write(key, "old key")
	if err := send(true, cert+".lost"); err == nil {
		t.Error("an upload that is not there is no error")
	}
	want(map[string]string{ca: "ca", cert: "old cert", key: "old key", cert + ".up": "new cert"})
	if err := os.Remove(cert + ".up"); err != nil {
		t.Fatal(err)
	}

	// A run before this one stopped after it had taken the names away.
	if err := errors.Join(os.Rename(cert, cert+keptSuffix), os.Rename(key, key+keptSuffix)); err != nil {
		t.Fatal(err)
	}
	if err := send(false, cert+".up"); err != nil {
		t.Fatal(err)
	}
	want(done)
}
