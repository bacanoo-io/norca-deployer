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
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/backupstore"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/scripts"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/platform/tuning"
	"github.com/bacanoo-io/norca-deployer/internal/platform/windowsdir"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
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
	// A preview makes no directory for the private files.
	planned := first.cli(r, "s3cret")
	planned.conn = connector.Preview(first.conn)
	if _, err := planned.run(reads, []string{"wanted"}, []byte("wanted line\r\n")); !errors.Is(err, connector.ErrNotCompared) {
		t.Errorf("a preview without the directory: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the preview made the directory: %v", err)
	}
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
		if ok {
			planned := first.cli(r, "s3cret")
			planned.conn = connector.Preview(first.conn)
			if out, err := planned.run(reads, []string{word}, []byte("wanted line\r\n")); err != nil || strings.TrimSpace(out) != "wanted line" {
				t.Errorf("a preview: %q, %v", out, err)
			}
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

// The uninstall of a node ends well whatever of its directories is missing.
func TestLocalUninstall(t *testing.T) {
	all := []string{`config\norca.hcl`, `bin\norca.exe`, `config\tls\ca.pem`, `config\tls\admission-a.pem`, `deployer\record.json`, `data\a.db`, `log\a.log`, `apps\a.txt`}
	for name, names := range map[string][]string{"nothing": nil, "everything": all, "all but the last directory": all[:len(all)-1]} {
		for _, purge := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, purge %t", name, purge), func(t *testing.T) {
				t.Parallel()
				p, run := uninstallNode(t, names...)
				if out, err := run(windowsUninstallScript(p, purge)); err != nil || out != "" {
					t.Errorf("%v, output %q", err, out)
				}
				for dir, gone := range map[string]bool{p.BinDir + `\norca.exe`: true, p.ConfigDir + `\norca.hcl`: true, p.TLSDir + `\admission-a.pem`: true, p.DataDir: purge, p.LogDir: purge, p.AppsDir: purge} {
					if _, err := os.Stat(dir); gone && !os.IsNotExist(err) {
						t.Errorf("%s is still there (%v)", dir, err)
					}
				}
			})
		}
	}
}

// The uninstall fails when a file or a directory stays, and names each of them.
func TestLocalUninstall_WhatStays(t *testing.T) {
	all := []string{`config\norca.hcl`, `bin\norca.exe`, `config\tls\ca.pem`, `config\tls\admission-a.pem`, `deployer\record.json`, `data\a.db`, `log\a.log`, `apps\a.txt`}
	for _, tt := range []struct{ open, want []string }{
		{[]string{`apps\a.txt`}, []string{`apps`}},
		{[]string{`bin\norca.exe`, `deployer\record.json`}, []string{`bin\norca.exe`, `deployer`}},
		{[]string{`data\a.db`, `log\a.log`, `config\tls\admission-a.pem`}, []string{`data`, `log`, `config\tls\admission-a.pem`}},
		{[]string{`config\norca.hcl`}, []string{`config\norca.hcl`}},
	} {
		t.Run(tt.want[0], func(t *testing.T) {
			t.Parallel()
			p, run := uninstallNode(t, all...)
			root := filepath.Dir(p.BinDir)
			var open []*os.File
			for _, name := range tt.open {
				f, err := os.Open(filepath.Join(root, name)) // Windows does not remove an open file
				if err != nil {
					t.Fatal(err)
				}
				open = append(open, f)
			}
			out, err := run(windowsUninstallScript(p, true))
			if want := "still there: " + root + `\` + strings.Join(tt.want, ", "+root+`\`); err == nil || strings.TrimSpace(out) != want {
				t.Errorf("%v, output %q, want %q", err, out, want)
			}
			// The next apply finds by it that there is still something to remove.
			if _, err := os.Stat(p.ConfigDir + `\norca.hcl`); err != nil {
				t.Errorf("the configuration does not stay: %v", err)
			}
			for _, f := range open {
				if err := f.Close(); err != nil {
					t.Error(err)
				}
			}
			if out, err := run(windowsUninstallScript(p, true)); err != nil || out != "" {
				t.Errorf("the next run: %v, output %q", err, out)
			}
			if _, err := os.Stat(p.ConfigDir + `\norca.hcl`); !os.IsNotExist(err) {
				t.Errorf("the next run leaves the configuration (%v)", err)
			}
		})
	}
}

// The preview of the uninstall says what the script then removes, and ends well
// on a node without its directories.
func TestLocalUninstall_Preview(t *testing.T) {
	all := []string{`config\norca.hcl`, `bin\norca.exe`, `config\tls\ca.pem`, `config\tls\admission-a.pem`, `deployer\record.json`, `data\a.db`, `apps\a.txt`}
	for name, tt := range map[string]struct{ has, want []string }{
		"nothing":            {},
		"an empty directory": {has: []string{`config\tls`}},
		"everything":         {has: all, want: []string{`bin\norca.exe`, `deployer`, `data`, `apps`, `config\tls\ca.pem`, `config\norca.hcl`, `config\tls\admission-a.pem`}},
	} {
		p, run := uninstallNode(t, tt.has...)
		preview := func() (removed []string) {
			t.Helper()
			out, err := run(windowsUninstallPreview(p, true))
			if err != nil {
				t.Errorf("%s: %v, output %q", name, err, out)
			}
			for line := range strings.Lines(out) {
				path, err := filepath.Rel(filepath.Dir(p.BinDir), strings.TrimPrefix(strings.TrimSpace(line), "removed "))
				if err != nil {
					t.Fatal(err)
				}
				removed = append(removed, path)
			}
			return removed
		}
		if got := preview(); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %q, want %q", name, got, tt.want)
		}
		if out, err := run(windowsUninstallScript(p, true)); err != nil {
			t.Errorf("%s: %v, output %q", name, err, out)
		}
		if got := preview(); len(got) != 0 {
			t.Errorf("%s, after the uninstall: %q", name, got)
		}
	}
}

// Each other preview of a Windows node ends well on this machine, which has no
// agent. They only read.
func TestLocalPreviews(t *testing.T) {
	p, _ := uninstallNode(t)
	for name, steps := range map[string][]step.Step{"service": service.Windows{}.InstallSteps(p, service.Unit{}),
		"service removed": service.Windows{}.RemoveSteps(p), "tuning": tuning.Windows{}.Steps()} {
		for _, s := range steps {
			if s.Preview == "" || strings.Contains(s.Preview, "Set-") || strings.Contains(s.Preview, "Remove-") || strings.Contains(s.Preview, "New-Service") {
				t.Fatalf("%s: no preview, or one that changes this machine: %s", name, s.Preview)
			}
			if out, err := (localWindows{}).ExecuteCommand(s.Preview); err != nil {
				t.Errorf("%s: %v, output %q", name, err, out)
			}
		}
	}
}

// A node with PowerShell answers the question whether it is still there. It is one
// that a POSIX shell understands too; Holds is not.
func TestLocalAnswers(t *testing.T) {
	conn := connector.Preview(localWindows{connector.NewLocalConnector(t.Context())})
	if err := connector.Answers(conn); err != nil {
		t.Error(err)
	}
	if _, err := connector.Holds(conn, ":"); err == nil {
		t.Error("PowerShell understands a condition of the POSIX shell")
	}
}

// The question about the path of a directory destination. The user of the test is no SYSTEM, so
// the answer about the rights is that of the list of the directory.
func TestLocalWindowsDirectoryQuestion(t *testing.T) {
	conn := localWindows{connector.NewLocalConnector(t.Context())}
	node := &config.NodeConfig{Host: "10.0.0.1", Platform: "windows"}
	server := &target{node: node, conn: conn, paths: storage.ResolveNodePaths(node, &config.DeploymentPlan{})}
	dir := filepath.Join(t.TempDir(), "it's [a] disk")
	closed := filepath.Join(dir, "closed")
	if err := os.MkdirAll(closed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), "icacls", dir, "/grant", "*S-1-5-18:(OI)(CI)F").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if out, err := exec.CommandContext(t.Context(), "icacls", closed, "/deny", "*S-1-5-18:(WD)").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, tc := range []struct{ path, warning, remark string }{
		{dir, "", ""},
		{filepath.Join(dir, "a", "b"), "", "is not there yet"},
		{filepath.Join(dir, "file", "b"), "is no directory", ""},
		{filepath.Join(closed, "b"), "the agent cannot write in " + closed, ""},
		{`Q:\not\there`, "the drive of", ""},
	} {
		warning, remark := checkDirectory(server, tc.path)
		if (warning == "") != (tc.warning == "") || !strings.Contains(warning, tc.warning) || (remark == "") != (tc.remark == "") || !strings.Contains(remark, tc.remark) {
			t.Errorf("%s: warning %q, remark %q", tc.path, warning, remark)
		}
	}
	// A share that does not answer ends the question.
	hangs := strings.NewReplacer("while (", "Start-Sleep 60; while (", "WaitOne(10000)", "WaitOne(500)").Replace(windowsDirectoryQuestion(dir))
	start := time.Now()
	if _, err := askDirectory(conn, hangs); !errors.Is(err, errLateDirectory) || time.Since(start) > directoryPatience {
		t.Errorf("a share that hangs: %v after %s", err, time.Since(start))
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
		t.Errorf("the question changed the directory: %v, %v", entries, err)
	}
}

// The files for the backup stores are found by their first line. The question of the configuration
// gives the files that an agent reads.
func TestLocalWindowsBackupFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "it's tls")
	if err := os.MkdirAll(filepath.Join(dir, "backup-dir-ca.pem"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"backup-credentials": string(backupstore.CredentialsFile(nil)), "backup-a-ca.pem": backupCAHead + "x",
		"backup-user-ca.pem": "x\n" + backupCAHead, "backup-empty-ca.pem": "", "ca.pem": backupCAHead, "backup-credentials.before-deployer": backupCAHead, "backup-a-ca.pem.before-deployer.1": backupCAHead, "norca.hcl": "", "more.json": "",
	} {
		writeTestFile(t, filepath.Join(dir, name), text)
	}
	conn := localWindows{connector.NewLocalConnector(t.Context())}
	paths := &storage.ResolvedPaths{Platform: "windows", TLSDir: dir, ConfigDir: dir}
	got, err := writtenBackupFiles(conn, paths)
	slices.Sort(got)
	if want := []string{"backup-a-ca.pem", "backup-credentials"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("got %q, %v, want %q", got, err, want)
	}
	if got, err := writtenBackupFiles(conn, &storage.ResolvedPaths{Platform: "windows", TLSDir: dir + "x"}); err != nil || len(got) != 0 {
		t.Errorf("without the directory: %q, %v", got, err)
	}
	files := configFiles(&target{node: &config.NodeConfig{Platform: "windows"}, conn: conn, paths: paths})
	slices.Sort(files)
	if want := []string{filepath.Join(dir, "more.json"), filepath.Join(dir, "norca.hcl")}; !slices.Equal(files, want) {
		t.Errorf("the configuration %q, want %q", files, want)
	}
}

// The file goes to another name with its owner and its rights, and a copy stays in its place.
func TestLocalWindowsPutAside(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "it's tls")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	from, to := filepath.Join(dir, "a"), filepath.Join(dir, "a.before-deployer")
	conn := localWindows{connector.NewLocalConnector(t.Context())}
	for _, text := range []string{"the first", "the second"} {
		writeTestFile(t, from, text)
		if out, err := conn.ExecuteCommand(putAsideWindows(from, to)); err != nil || strings.TrimSpace(out) != "" {
			t.Fatalf("%v: %s", err, out)
		}
		for path, want := range map[string]string{from: text, to: "the first"} {
			if got, err := os.ReadFile(path); err != nil || string(got) != want {
				t.Errorf("%s: %q, %v, want %q", path, got, err, want)
			}
		}
	}
	if out, err := conn.ExecuteCommand(putAsideWindows(filepath.Join(dir, "gone"), filepath.Join(dir, "x"))); err == nil {
		t.Errorf("a file that is gone is no error: %s", out)
	}
}
