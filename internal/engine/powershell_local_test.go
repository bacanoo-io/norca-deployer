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
