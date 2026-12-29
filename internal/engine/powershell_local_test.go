// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build windows && pwshlocal

package engine

// This test runs the PowerShell of a Windows node on this machine, as the SSH
// connector sends it. It needs Windows PowerShell 5.1 and no administrator
// rights: the current user stands for the Administrators.
//
//	go test -tags pwshlocal -run TestLocal -v ./internal/engine/

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/scripts"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/platform/windowsdir"
)

type localWindows struct{ connector.Connector }

func (localWindows) ExecuteCommand(cmd string) (string, error) {
	c := exec.Command("cmd.exe")
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: "cmd.exe /c " + connector.PowerShellCommand(cmd)}
	out, err := c.CombinedOutput()
	return string(out), err
}

// A CLI command gets its token and its body, and both files are deleted, also
// when the command fails. findstr stands for the CLI: it prints the lines of
// the body that have the word. What a run left that was cut off is deleted once
// it is an hour old.
func TestLocalCLI(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	trusted, owner, admins := windowsdir.Trusted, windowsdir.Owner, windowsdir.Administrators
	windowsdir.Trusted, windowsdir.Owner, windowsdir.Administrators = append([]string{me.Uid}, trusted...), me.Uid, me.Uid
	t.Cleanup(func() { windowsdir.Trusted, windowsdir.Owner, windowsdir.Administrators = trusted, owner, admins })

	r, first, _ := bootstrapRunner(t, bootstrapPlan)
	first.node.Platform = "windows"
	first.paths = storage.ResolveNodePaths(first.node, r.plan)
	first.paths.DataDir, first.paths.BinDir = filepath.Join(t.TempDir(), "it's data"), t.TempDir()
	first.conn = localWindows{connector.NewLocalConnector(t.Context())}
	program, err := os.ReadFile(filepath.Join(os.Getenv("SystemRoot"), "System32", "findstr.exe"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(first.paths.BinDir, "norca.exe"), program, 0o600); err != nil {
		t.Fatal(err)
	}
	cli := first.cli(r, "s3cret")
	dir := filepath.Join(first.paths.DataDir, "deployer")
	for word, ok := range map[string]bool{"wanted": true, "missing": false} {
		if err := windowsdir.Secure(first.conn, "", dir); err != nil {
			t.Fatal(err)
		}
		for name, age := range map[string]time.Duration{
			"cli.token": 61 * time.Minute, "cli-0123456789abcdef.body": 61 * time.Minute,
			".cli-0123456789abcdef.body.norca-tmp-01": 61 * time.Minute,
			"cli-fedcba9876543210.token":              50 * time.Minute, "client.txt": 61 * time.Minute,
		} {
			p := filepath.Join(dir, name)
			if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(p, time.Time{}, time.Now().Add(-age)); err != nil {
				t.Fatal(err)
			}
		}
		out, err := cli.run(reads, []string{word}, []byte("other\r\nwanted line\r\n"))
		if ok && (err != nil || strings.TrimSpace(out) != "wanted line") || !ok && err == nil {
			t.Errorf("%s: %q, %v", word, out, err)
		}
		left, err := os.ReadDir(dir)
		if err != nil || len(left) != 2 || left[0].Name() != "cli-fedcba9876543210.token" || left[1].Name() != "client.txt" {
			t.Errorf("%s: left %v, %v", word, left, err)
		}
	}
}

// uninstallNode is a node below a temporary directory with the files and
// directories of names. run runs a script of the uninstall on it: the directory
// of the deployer is a fixed one, which must never be that of this machine.
func uninstallNode(t *testing.T, names ...string) (p *storage.ResolvedPaths, run func(script string) (string, error)) {
	t.Helper()
	root := t.TempDir()
	for _, name := range names {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(name, ".") {
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		} else if err := os.MkdirAll(path, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	at := func(name string) string { return filepath.Join(root, name) }
	p = &storage.ResolvedPaths{Platform: "windows", BinDir: at("bin"), ConfigDir: at("config"), TLSDir: at(`config\tls`), DataDir: at("data"), LogDir: at("log"), AppsDir: at("apps")}
	return p, func(script string) (string, error) {
		t.Helper()
		script = strings.ReplaceAll(script, scripts.WindowsDeployerDir, at("deployer"))
		if strings.Contains(strings.ToLower(script), "programdata") {
			t.Fatalf("the script has a path of this machine: %s", script)
		}
		return localWindows{}.ExecuteCommand(script)
	}
}

// The uninstall of a node ends well whatever of its directories is missing, and
// fails when the last one stays.
func TestLocalUninstall(t *testing.T) {
	all := []string{`bin\norca.exe`, `config\tls\ca.pem`, `config\tls\admission-a.pem`, `deployer\record.json`, `data\a.db`, `log\a.log`, `apps\a.txt`}
	for name, names := range map[string][]string{"nothing": nil, "everything": all, "all but the last directory": all[:len(all)-1]} {
		for _, purge := range []bool{false, true} {
			p, run := uninstallNode(t, names...)
			if out, err := run(windowsUninstallScript(p, purge)); err != nil || out != "" {
				t.Errorf("%s, purge %t: %v, output %q", name, purge, err, out)
			}
			for dir, gone := range map[string]bool{p.BinDir + `\norca.exe`: true, p.TLSDir + `\admission-a.pem`: true, p.DataDir: purge, p.LogDir: purge, p.AppsDir: purge} {
				if _, err := os.Stat(dir); gone && !os.IsNotExist(err) {
					t.Errorf("%s, purge %t: %s is still there (%v)", name, purge, dir, err)
				}
			}
		}
	}
	p, run := uninstallNode(t, all...)
	open, err := os.Open(filepath.Join(p.AppsDir, "a.txt")) // Windows does not remove an open file
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = open.Close() }()
	if out, err := run(windowsUninstallScript(p, true)); err == nil {
		t.Errorf("a directory that stays is no error, output %q", out)
	}
}
