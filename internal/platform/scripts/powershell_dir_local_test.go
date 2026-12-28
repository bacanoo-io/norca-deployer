// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build windows && pwshlocal

package scripts

// The directory of the scripts, with the PowerShell of this machine
// (powershell_local_test.go). Every directory of these tests is below a
// temporary one, and the current user stands for the Administrators.

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/windowsdir"
)

// localConn sends the commands as startLikeSSH does.
type localConn struct {
	connector.Connector
	t *testing.T
}

func (c localConn) ExecuteCommand(cmd string) (string, error) {
	if l := len("cmd.exe /c " + connector.PowerShellCommand(cmd)); l > 8191 {
		return "", fmt.Errorf("the command has %d characters", l)
	}
	res := runLikeSSH(c.t, cmd)
	if res.code != 0 {
		return res.stdout + res.stderr, fmt.Errorf("exit status %d", res.code)
	}
	return res.stdout, nil
}

// programData is a temporary directory with the rights of C:\ProgramData,
// where the users can make files and directories.
func programData(t *testing.T) (me, dir string) {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	me, dir = u.Uid, filepath.Join(t.TempDir(), "ProgramData")
	trusted, owner, admins := windowsdir.Trusted, windowsdir.Owner, windowsdir.Administrators
	windowsdir.Trusted, windowsdir.Owner, windowsdir.Administrators = append([]string{me}, trusted...), me, me
	t.Cleanup(func() { windowsdir.Trusted, windowsdir.Owner, windowsdir.Administrators = trusted, owner, admins })
	makeDir(t, dir)
	grant(t, dir, "/inheritance:r", "/grant", "*"+me+":(OI)(CI)(F)", "/grant", "*S-1-5-18:(OI)(CI)(F)",
		"/grant", "*S-1-3-0:(OI)(CI)(IO)(F)", "/grant", "*S-1-5-32-545:(OI)(CI)(RX)", "/grant", "*S-1-5-32-545:(CI)(WD,AD,WEA,WA)")
	return me, dir
}

func makeDir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o700); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func grant(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := exec.Command("icacls.exe", append([]string{dir}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

func sddl(t *testing.T, p string) string {
	t.Helper()
	res := runLikeSSH(t, "(Get-Item -Force -LiteralPath "+connector.PSQuote(p)+").GetAccessControl('Owner, Access').Sddl")
	if res.code != 0 {
		t.Fatal(res.stderr)
	}
	return strings.TrimSpace(res.stdout)
}

// olderDirCommand is what the deployer sent before it tested the directory,
// with the account that stands for the Administrators.
func olderDirCommand(dir, me string) string {
	return "$dir = " + connector.PSQuote(dir) + `
New-Item -ItemType Directory -Force -Path $dir | Out-Null
$acl = New-Object System.Security.AccessControl.DirectorySecurity
$acl.SetAccessRuleProtection($true, $false)
foreach ($sid in '` + me + `', 'S-1-5-18') {
  $id = New-Object System.Security.Principal.SecurityIdentifier $sid
  $acl.AddAccessRule((New-Object System.Security.AccessControl.FileSystemAccessRule $id, 'FullControl', 'ContainerInherit, ObjectInherit', 'None', 'Allow'))
}
(Get-Item -LiteralPath $dir).SetAccessControl($acl)`
}

// A node that an older deployer set up keeps working: its directories, files
// and markers are taken as they are.
func TestLocalStateDirOfAnOlderDeployer(t *testing.T) {
	older := func(t *testing.T, me, dir string) {
		t.Helper()
		if res := runLikeSSH(t, olderDirCommand(dir, me)); res.code != 0 {
			t.Fatal(res.stderr)
		}
		writeFile(t, dir+`\prep.ps1`, "exit 0")
		writeFile(t, dir+`\prep.sha256`, "digest")
	}
	for _, tt := range []struct {
		name string
		set  func(t *testing.T, me, base, dir string)
	}{
		{"scripts ran", func(t *testing.T, me, _, dir string) { older(t, me, dir) }},
		{"scripts ran, with the restart marker", func(t *testing.T, me, base, dir string) {
			older(t, me, dir)
			writeFile(t, base+`\restart-pending`, "x")
		}},
		{"only the restart marker", func(t *testing.T, _, base, _ string) {
			makeDir(t, base)
			writeFile(t, base+`\restart-pending`, "x")
		}},
		{"cut before the access list", func(t *testing.T, _, _, dir string) { makeDir(t, dir) }},
		{"nothing", func(*testing.T, string, string, string) {}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			me, data := programData(t)
			base := data + `\norca-deployer`
			dir := base + `\scripts`
			tt.set(t, me, base, dir)
			files := map[string]string{}
			for _, f := range []string{dir + `\prep.ps1`, dir + `\prep.sha256`, base + `\restart-pending`} {
				if content, err := os.ReadFile(f); err == nil {
					files[f] = string(content)
				}
			}
			for range 2 {
				if err := windowsdir.Secure(localConn{t: t}, base, dir); err != nil {
					t.Fatal(err)
				}
			}
			for f, want := range files {
				if got, err := os.ReadFile(f); err != nil || string(got) != want {
					t.Errorf("%s: %q, %v", f, got, err)
				}
			}
			s := sddl(t, dir)
			if strings.Count(s, "(") != 2 || !strings.Contains(s, "D:P") || !strings.Contains(s, "(A;OICI;FA;;;SY)") || !strings.Contains(s, "(A;OICI;FA;;;"+me+")") {
				t.Errorf("the rights are %s", s)
			}
		})
	}
}

// A directory that somebody else can swap, or that is none, is not used.
func TestLocalStateDirRefused(t *testing.T) {
	for _, tt := range []struct {
		name, want string
		set        func(t *testing.T, base, dir string)
	}{
		{"a parent that others can rename", `norca-deployer can be changed by`, func(t *testing.T, base, _ string) {
			grant(t, base, "/grant", "*S-1-5-32-545:(D)")
		}},
		{"a parent whose content others can delete", `norca-deployer can be changed by`, func(t *testing.T, base, _ string) {
			grant(t, base, "/grant", "*S-1-5-32-545:(DC)")
		}},
		{"a link", `is no directory`, func(t *testing.T, base, dir string) {
			makeDir(t, base+`\other`)
			if out, err := exec.Command("cmd.exe", "/c", "mklink", "/J", dir, base+`\other`).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
		}},
		{"a file", `is no directory`, func(t *testing.T, _, dir string) { writeFile(t, dir, "x") }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, data := programData(t)
			base := data + `\norca-deployer`
			makeDir(t, base)
			tt.set(t, base, base+`\scripts`)
			err := windowsdir.Secure(localConn{t: t}, base, base+`\scripts`)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want an error with %q", err, tt.want)
			}
		})
	}
}

// A directory of an account that is not trusted is refused, and its rights
// stay. The current user is that account here: trust_login does nothing.
func TestLocalStateDirOfAnotherOwner(t *testing.T) {
	_, data := programData(t)
	dir := data + `\norca-deployer`
	makeDir(t, dir)
	before := sddl(t, dir)
	windowsdir.Trusted = windowsdir.Trusted[1:]
	for _, call := range []string{"base_dir ", "secure_dir "} {
		res := runLikeSSH(t, windowsdir.Script([]string{"function trust_login { }", call + connector.PSQuote(dir)}))
		if res.code == 0 || !strings.Contains(res.stdout, "norca-deployer belongs to") {
			t.Errorf("%s: exit %d, %q", call, res.code, res.stdout)
		}
	}
	if after := sddl(t, dir); after != before {
		t.Errorf("the rights changed from %s to %s", before, after)
	}
}

// The directory of the token of the CLI, below a data directory whose drive
// gives the users rights: an older deployer made it with those rights. It is
// taken, and closed.
func TestLocalSecureWithoutTheParent(t *testing.T) {
	me, data := programData(t)
	grant(t, data, "/grant", "*S-1-5-32-545:(OI)(CI)(M)")
	dir := data + `\deployer`
	makeDir(t, dir)
	writeFile(t, dir+`\cli.body`, "x")
	for range 2 {
		if err := windowsdir.Secure(localConn{t: t}, "", dir); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{dir, dir + `\cli.body`} {
		if s := sddl(t, p); strings.Count(s, "(") != 2 || strings.Contains(s, ";BU)") || !strings.Contains(s, me+")") {
			t.Errorf("%s has the rights %s", p, s)
		}
	}
}
