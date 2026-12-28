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
	"slices"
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

// The owner of a directory of an earlier login. The current user is that
// account here: it is taken out of the trusted ones, and trust_login does
// nothing. An administrator is taken. One that is no administrator any more is
// refused, and so is everybody when the members cannot be read. Then the rights
// stay.
func TestLocalStateDirOfAnotherOwner(t *testing.T) {
	for _, tt := range []struct {
		name, members string
		ok            bool
	}{
		{"a member", "function members { 'S-1-5-21-1-2-3-500'; '%s' }", true},
		{"no member", "function members { 'S-1-5-21-1-2-3-500' }", false},
		{"no members at all", "function members { }", false},
		{"members that cannot be read", "function members { throw 'no' }", false},
		{"a list that breaks off", "function members { '%s'; throw 'no' }", false},
		// $adm is a user here and no group, so the real function fails.
		{"the real function fails", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			me, data := programData(t)
			dir := data + `\norca-deployer`
			makeDir(t, dir)
			before := sddl(t, dir)
			windowsdir.Trusted = windowsdir.Trusted[1:]
			for _, call := range []string{"base_dir ", "secure_dir "} {
				calls := []string{"function trust_login { }", strings.ReplaceAll(tt.members, "%s", me), call + connector.PSQuote(dir)}
				res := runLikeSSH(t, windowsdir.Script(calls))
				if tt.ok {
					if res.code != 0 {
						t.Errorf("%s: exit %d, %q, %q", call, res.code, res.stdout, res.stderr)
					}
					continue
				}
				if res.code == 0 || !strings.Contains(res.stdout, "norca-deployer belongs to") {
					t.Errorf("%s: exit %d, %q", call, res.code, res.stdout)
				}
			}
			if after := sddl(t, dir); !tt.ok && after != before {
				t.Errorf("the rights changed from %s to %s", before, after)
			}
		})
	}
}

// The members of the real group of the Administrators of this machine.
func TestLocalMembers(t *testing.T) {
	res := runLikeSSH(t, windowsdir.Script([]string{"members"}))
	if res.code != 0 {
		t.Fatal(res.stderr)
	}
	got := strings.Fields(res.stdout)
	res = runLikeSSH(t, "(Get-LocalGroupMember -SID 'S-1-5-32-544').SID.Value")
	if res.code != 0 {
		t.Skipf("nothing to compare with: %s", res.stderr)
	}
	want := strings.Fields(res.stdout)
	slices.Sort(got)
	slices.Sort(want)
	if len(got) == 0 || !slices.Equal(got, want) {
		t.Errorf("%d members, want the %d of Get-LocalGroupMember", len(got), len(want))
	}
	// Here nothing stands in for the Administrators.
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	for account, member := range map[string]bool{u.Uid: slices.Contains(want, u.Uid), "S-1-5-32-545": slices.Contains(want, "S-1-5-32-545")} {
		res = runLikeSSH(t, windowsdir.Script([]string{"[bool](trusted '" + account + "')"}))
		if got := strings.TrimSpace(res.stdout); got != map[bool]string{true: "True", false: "False"}[member] {
			t.Errorf("trusted is %q for a member %t: %s", got, member, res.stderr)
		}
	}
}

// What the deployer uploads gets the owner and the rights of the directory.
func TestLocalOwnFiles(t *testing.T) {
	_, data := programData(t)
	dir := data + `\norca-deployer`
	if err := windowsdir.Secure(localConn{t: t}, "", dir); err != nil {
		t.Fatal(err)
	}
	files := []string{dir + `\it's.ps1`, dir + `\prep.env.ps1`}
	for _, f := range files {
		writeFile(t, f, "x")
		grant(t, f, "/grant", "*S-1-5-32-545:(M)")
	}
	if err := windowsdir.OwnFiles(localConn{t: t}, files...); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if s := sddl(t, f); strings.Count(s, "(") != 2 || strings.Contains(s, ";BU)") {
			t.Errorf("%s has the rights %s", f, s)
		}
	}
	if err := windowsdir.OwnFiles(localConn{t: t}, dir+`\none`); err == nil {
		t.Error("a file that is not there is no error")
	}

	// In a directory that was not tested only the owner changes: the rights of
	// the directory can be those of somebody else.
	grant(t, files[0], "/grant", "*S-1-5-32-545:(R)")
	before := sddl(t, files[0])
	if err := windowsdir.SetOwner(localConn{t: t}, files[0]); err != nil {
		t.Fatal(err)
	}
	if after := sddl(t, files[0]); after != before {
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
