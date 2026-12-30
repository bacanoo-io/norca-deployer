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
	for _, end := range []string{"", keptSuffix, ".norca-" + id, ".norca-" + id + "-new", keptSuffix + "-" + id, ".norca-" + id + "0", young} {
		if err := os.WriteFile(path+end, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if end != young {
			if err := os.Chtimes(path+end, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	remoteFiles{conn: localWindows{connector.NewLocalConnector(t.Context())}, windows: true}.clean(filepath.Join(dir, "none"), path)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 4 {
		t.Errorf("the directory has %v, %v", entries, err)
	}
}

func TestLocalConfigFiles(t *testing.T) {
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
		if got, err := configFiles(machine, place); err != nil || !slices.Equal(got, want) {
			t.Errorf("got %q, %v, want %q", got, err, want)
		}
	}
	if got, err := configFiles(machine, filepath.Join(dir, "lost")); err == nil {
		t.Errorf("got %q", got)
	}
}
