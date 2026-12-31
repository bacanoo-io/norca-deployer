// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package shelltest runs the POSIX shell scripts of the steps in the shells
// that a node can have: dash (Debian, Ubuntu), bash in POSIX mode (RHEL) and
// busybox ash (Alpine).
package shelltest

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Shells returns the command lines of the shells of this machine, by name. In
// the test container NORCA_TEST_BUSYBOX names a static busybox. On Windows
// they are those of Git for Windows, when its sh is on the PATH. Without any
// shell the test is skipped.
func Shells(t testing.TB) map[string][]string {
	t.Helper()
	look := exec.LookPath
	if runtime.GOOS == "windows" {
		// Another bash.exe on the PATH starts a virtual machine.
		look = func(name string) (string, error) {
			sh, err := exec.LookPath("sh")
			if err != nil {
				return "", err
			}
			return exec.LookPath(filepath.Join(filepath.Dir(sh), name+".exe"))
		}
	}
	res := map[string][]string{}
	if p, err := look("dash"); err == nil {
		res["dash"] = []string{p}
	}
	if p, err := look("bash"); err == nil {
		res["bash"] = []string{p, "--posix"}
	}
	if bb := os.Getenv("NORCA_TEST_BUSYBOX"); bb != "" {
		res["busybox"] = []string{bb, "sh"}
	}
	if len(res) == 0 {
		t.Skip("neither dash, bash nor busybox is installed")
	}
	return res
}

// Each runs a test in every shell.
func Each(t *testing.T, test func(t *testing.T, shell []string)) {
	t.Helper()
	for name, shell := range Shells(t) {
		t.Run(name, func(t *testing.T) { test(t, shell) })
	}
}

// Path is a path of this machine as the shells name it: C:\x is /c/x.
func Path(p string) string {
	if runtime.GOOS != "windows" {
		return p
	}
	if vol := filepath.VolumeName(p); len(vol) == 2 {
		p = "/" + strings.ToLower(vol[:1]) + p[2:]
	}
	return filepath.ToSlash(p)
}

// Commands writes stubs of commands, each a body of sh by its name, and
// returns their directory for Run.
func Commands(t testing.TB, bodies map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range bodies {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil { //nolint:gosec // G306: a command
			t.Fatal(err)
		}
	}
	return dir
}

// Functions defines a shell function for each command of bin, to be put before a
// script. Some builds of busybox, such as the one of Debian, run a command of their
// own before one of the PATH, but a function comes before both. A name with a hyphen
// gets none, because dash does not take it. Another shell that the script starts does
// not know the functions.
func Functions(t testing.TB, bin string) string {
	t.Helper()
	entries, err := os.ReadDir(bin)
	if err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	for _, e := range entries {
		if !strings.Contains(e.Name(), "-") {
			sb.WriteString(e.Name() + "() { '" + Path(filepath.Join(bin, e.Name())) + "' \"$@\"; }\n")
		}
	}
	return sb.String()
}

// Run runs a script with the commands of bin, "" for none, before those of the
// machine, and returns its output with what it wrote to standard error.
func Run(t testing.TB, shell []string, bin, script string) (string, error) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "script")
	if bin != "" {
		script = "PATH='" + Path(bin) + "':$PATH\n" + script
	}
	if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(shell[0], append(shell[1:len(shell):len(shell)], Path(file))...).CombinedOutput() //nolint:noctx // a script of a test
	return string(out), err
}
