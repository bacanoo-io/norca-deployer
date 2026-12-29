// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build windows && pwshlocal

package programs

// These tests run the PowerShell of a Windows node on this machine, as the
// SSH connector sends it (cmd.exe, -EncodedCommand). They need Windows
// PowerShell 5.1 and no administrator rights: the current user stands for the
// Administrators, and everything is in a temporary directory.
//
//	go test -tags pwshlocal -run TestLocal -v ./internal/platform/programs/

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/windowsdir"
)

type localWindows struct{ connector.Connector }

func (localWindows) ExecuteCommand(cmd string) (string, error) {
	line := "cmd.exe /c " + connector.PowerShellCommand(cmd)
	if len(line) > 8191 {
		return "", fmt.Errorf("the command has %d characters", len(line))
	}
	c := exec.Command("cmd.exe")
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: line}
	var out bytes.Buffer
	c.Stdout, c.Stderr = &out, &out
	err := c.Run()
	if err != nil {
		err = fmt.Errorf("%w (output: %s)", err, &out)
	}
	return out.String(), err
}

// localNode is this machine as a node, with a temporary directory that has
// letters outside ASCII and characters that need quotes.
func localNode(t *testing.T) (*node, string) {
	t.Helper()
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	trusted, owner, admins := windowsdir.Trusted, windowsdir.Owner, windowsdir.Administrators
	windowsdir.Trusted, windowsdir.Owner, windowsdir.Administrators = append([]string{me.Uid}, trusted...), me.Uid, me.Uid
	t.Cleanup(func() { windowsdir.Trusted, windowsdir.Owner, windowsdir.Administrators = trusted, owner, admins })
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	base = filepath.Join(base, "it's $x é")
	n := &node{ctx: t.Context(), conn: localWindows{connector.NewLocalConnector(t.Context())}, windows: true, out: io.Discard}
	return n, base
}

func (n *node) must(t *testing.T, calls ...string) string {
	t.Helper()
	out, err := n.run("test", calls...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func realDir(t *testing.T, out, how string) string {
	t.Helper()
	got := answers(out, how)
	if len(got) != 1 {
		t.Fatalf("got %q", out)
	}
	b, err := base64.StdEncoding.DecodeString(got[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func sddl(t *testing.T, p string) string {
	t.Helper()
	out, err := localWindows{}.ExecuteCommand("(Get-Item -Force -LiteralPath " + connector.PSQuote(p) + ").GetAccessControl('Owner, Access').Sddl")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

func icacls(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.Command("icacls", args...).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

// PowerShell runs an alias (erase, clear) before a function of its name.
func TestLocalNoAlias(t *testing.T) {
	for _, f := range slices.Concat(windowsdir.Functions, windowsFunctions) {
		out, err := localWindows{}.ExecuteCommand("if (Get-Command -CommandType Alias -ErrorAction SilentlyContinue " + f.Name + ") { 'taken' }")
		if err != nil || strings.TrimSpace(out) != "" {
			t.Errorf("%s: %q, %v", f.Name, out, err)
		}
	}
}

// The directories that are made have the rights at once, and the test finds
// what others could change.
func TestLocalDirectories(t *testing.T) {
	n, base := localNode(t)
	dir := base + `\deep\programs`
	if got := realDir(t, n.must(t, n.call("real_dir", "checked", dir)), "checked"); got != dir {
		t.Fatalf("a new directory: %q", got)
	}
	n.must(t, n.call("make_dir", dir), n.call("real_dir", "checked", dir))
	for _, d := range []string{base, base + `\deep`, dir} {
		// The Administrators (here the user) and SYSTEM all, the users read
		// and run, nothing inherited.
		s := sddl(t, d)
		if strings.Count(s, "(") != 3 || !strings.Contains(s, "D:P") || !strings.Contains(s, "(A;OICI;FA;;;SY)") || !strings.Contains(s, "(A;OICI;0x1200a9;;;BU)") {
			t.Errorf("%s has the rights %s", d, s)
		}
	}
	icacls(t, base+`\deep`, "/grant", "*S-1-5-32-545:(WD)")
	if _, err := n.run("test", n.call("real_dir", "checked", dir)); err == nil || !strings.Contains(err.Error(), `\deep can be changed by`) {
		t.Errorf("a parent that users can write: %v", err)
	}
	icacls(t, base+`\deep`, "/remove", "*S-1-5-32-545", "/grant", "*S-1-5-32-545:(OI)(CI)(IO)(M)")
	n.must(t, n.call("real_dir", "checked", base+`\deep`))
	// A right that comes from above.
	if err := os.Mkdir(base+`\deep\open`, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := n.run("test", n.call("real_dir", "checked", base+`\deep\open`)); err == nil || !strings.Contains(err.Error(), "can be changed by") {
		t.Errorf("an inherited right: %v", err)
	}
	// An owner who is not trusted: without the user in the list.
	windowsdir.Trusted = windowsdir.Trusted[1:]
	if _, err := n.run("test", n.call("real_dir", "checked", base)); err == nil || !strings.Contains(err.Error(), "and not to the Administrators") && !strings.Contains(err.Error(), "can be changed by") {
		t.Errorf("a directory of a user: %v", err)
	}
}

// make_dir takes a directory that is there only when nobody else could change
// it or put something into it. Otherwise it changes nothing, also when the
// directory came after the first test.
func TestLocalDirectoryOfSomebodyElse(t *testing.T) {
	const users = "*S-1-5-32-545:(OI)(CI)(M)"
	for _, tt := range []struct {
		name string
		set  func(t *testing.T, n *node, dir string)
		want string // in the error; "" when it is accepted
	}{
		{"rights of others", func(t *testing.T, _ *node, dir string) {
			mkdir(t, dir)
			icacls(t, dir, "/grant", users)
			write(t, dir+`\version.dll`)
		}, `programs can be changed by`},
		{"a file of somebody else", func(t *testing.T, n *node, dir string) {
			n.must(t, n.call("make_dir", dir))
			write(t, dir+`\version.dll`)
			icacls(t, dir+`\version.dll`, "/grant", "*S-1-5-32-545:(M)")
		}, `version.dll can be changed by`},
		{"a file of somebody else further down", func(t *testing.T, n *node, dir string) {
			n.must(t, n.call("make_dir", dir))
			mkdir(t, dir+`\a\b`)
			write(t, dir+`\a\b\version.dll`)
			icacls(t, dir+`\a\b\version.dll`, "/grant", "*S-1-5-32-545:(M)")
		}, `a\b\version.dll can be changed by`},
		{"a parent of somebody else", func(t *testing.T, _ *node, dir string) {
			mkdir(t, filepath.Dir(dir))
			icacls(t, filepath.Dir(dir), "/grant", users)
		}, `deep can be changed by`},
		{"a link", func(t *testing.T, n *node, dir string) {
			n.must(t, n.call("make_dir", filepath.Dir(dir)+`\other`))
			junction(t, dir, filepath.Dir(dir)+`\other`)
		}, `is a link`},
		{"a safe directory", func(t *testing.T, n *node, dir string) {
			n.must(t, n.call("make_dir", dir))
			write(t, dir+`\mine.txt`)
		}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n, base := localNode(t)
			dir := base + `\deep\programs`
			tt.set(t, n, dir)
			before := tree(t, base)
			out, err := n.run("test", n.call("make_dir", dir))
			if tt.want == "" {
				if err != nil || len(answers(out, "dir")) != 0 {
					t.Errorf("got %q, %v", out, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want an error with %q", err, tt.want)
			}
			if after := tree(t, base); after != before {
				t.Errorf("changed from\n%s\nto\n%s", before, after)
			}
		})
	}

	// The look at the directory finds nothing, and then somebody makes it: a
	// user, or an administrator, whose directory is not the deployer's.
	for _, user := range []bool{true, false} {
		t.Run(fmt.Sprintf("made at the same moment, by a user %t", user), func(t *testing.T) {
			n, base := localNode(t)
			dir := base + `\deep\programs`
			n.must(t, n.call("make_dir", base+`\deep`))
			grant := ""
			if user {
				grant = "[void](icacls $p /grant '" + users + "'); [IO.File]::WriteAllText(\"$p\\version.dll\", 'x')"
			}
			race := "$dir = " + connector.PSQuote(dir) + `
function item($p) {
  $i = Get-Item -Force -ErrorAction SilentlyContinue -LiteralPath $p
  if (-not $i -and $p -eq $dir) { [void][IO.Directory]::CreateDirectory($p); ` + grant + ` }
  $i
}
`
			// From a file: the command line has no room for it.
			file := filepath.Join(t.TempDir(), "race")
			if err := os.WriteFile(file, []byte(race), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := n.run("test", "iex ([IO.File]::ReadAllText("+connector.PSQuote(file)+"))\nmake_dir $dir")
			if len(answers(out, "dir")) != 0 {
				t.Errorf("the deployer takes it for its own: %q", out)
			}
			if left, _ := os.ReadDir(filepath.Dir(dir)); len(left) != 1 {
				t.Errorf("left: %v", left)
			}
			if !user {
				if err != nil {
					t.Error(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "can be changed by") {
				t.Errorf("got %v", err)
			}
			if s := sddl(t, dir); !strings.Contains(s, ";BU)") || strings.Contains(s, "D:P") {
				t.Errorf("the rights were changed: %s", s)
			}
		})
	}

	t.Run("answers", func(t *testing.T) {
		n, base := localNode(t)
		dir := base + `\deep\programs`
		if got := answers(n.must(t, n.call("make_dir", dir)), "dir"); len(got) != 1 || got[0] != "made" {
			t.Errorf("a new directory: %q", got)
		}
		if got := answers(n.must(t, n.call("make_dir", dir)), "dir"); len(got) != 0 {
			t.Errorf("one that is there: %q", got)
		}
	})
}

// own gives a file of the deployer its rights back.
func TestLocalOwn(t *testing.T) {
	n, base := localNode(t)
	n.must(t, n.call("make_dir", base))
	write(t, base+`\tool.exe`)
	icacls(t, base+`\tool.exe`, "/grant", "*S-1-5-32-545:(M)")
	n.must(t, n.call("own", base, "tool"), n.call("make_dir", base))
	if got := n.must(t, n.call("file_state", base, "tool")); !strings.Contains(got, " ok -") {
		t.Errorf("got %q", got)
	}
}

func mkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o700); err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, p string) {
	t.Helper()
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func junction(t *testing.T, link, to string) {
	t.Helper()
	if out, err := (localWindows{}).ExecuteCommand("[void](New-Item -ItemType Junction -Path " + connector.PSQuote(link) + " -Value " + connector.PSQuote(to) + ")"); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

// tree is a directory with everything in it, and the rights.
func tree(t *testing.T, p string) string {
	t.Helper()
	out, err := localWindows{}.ExecuteCommand("Get-Item -LiteralPath " + connector.PSQuote(p) + " | ForEach-Object { $_; Get-ChildItem -Recurse -Force -LiteralPath $_.FullName } | ForEach-Object { $_.FullName + ' ' + $_.GetAccessControl('Owner, Access').Sddl }")
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The record of an earlier login, and a file that such a login can change. The
// account counts when it is an administrator, and only then. The current user
// is the owner here, without the trust that it has as the login.
func TestLocalOtherAdministrator(t *testing.T) {
	const other = "S-1-5-32-545" // the Users, in place of an account
	for _, tt := range []struct {
		name, members string
		ok            bool
	}{
		{"a member", "function members { '%s'; '" + other + "' }", true},
		{"no member", "function members { 'S-1-5-21-1-2-3-500' }", false},
		{"members that cannot be read", "function members { throw 'no' }", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n, base := localNode(t)
			me := windowsdir.Owner
			n.must(t, n.call("secure_dir", base))
			write(t, base+`\programs.json`)
			write(t, base+`\tool.exe`)
			icacls(t, base+`\tool.exe`, "/grant", "*"+other+":(M)")
			members := strings.ReplaceAll(tt.members, "%s", me)

			if got := n.must(t, members, n.call("file_state", base, "tool")); strings.Contains(got, " ok -") != tt.ok {
				t.Errorf("a file that the account can change: %q", got)
			}
			windowsdir.Trusted = windowsdir.Trusted[1:]
			_, err := n.run("test", "function trust_login { }", members, n.call("check_record", base))
			if tt.ok && err != nil || !tt.ok && (err == nil || !strings.Contains(err.Error(), " belongs to ")) {
				t.Errorf("the record: %v", err)
			}
		})
	}
}

func TestLocalLinks(t *testing.T) {
	n, base := localNode(t)
	real := base + `\real`
	n.must(t, n.call("make_dir", real+`\x`))
	junction(t, base+`\one`, real)
	junction(t, base+`\two`, base+`\one`)
	for _, how := range []string{"checked", "other"} {
		if got := realDir(t, n.must(t, n.call("real_dir", how, base+`\two\x\new`)), how); got != real+`\x\new` {
			t.Errorf("%s: %q", how, got)
		}
	}
	junction(t, base+`\win`, `C:\Windows\System32`)
	if got := realDir(t, n.must(t, n.call("real_dir", "checked", base+`\win`)), "checked"); !strings.EqualFold(got, `C:\Windows\System32`) {
		t.Errorf("a link to Windows: %q", got)
	}
	// A link that others can change.
	icacls(t, base+`\one`, "/L", "/grant", "*S-1-5-32-545:(D)")
	if _, err := n.run("test", n.call("real_dir", "checked", base+`\one`)); err == nil || !strings.Contains(err.Error(), `\one can be changed by`) {
		t.Errorf("a link that users can delete: %v", err)
	}
	if out := n.must(t, "system_dirs"); len(answers(out, "system")) < 5 {
		t.Errorf("the directories of the system: %q", out)
	}
}

func TestLocalPrograms(t *testing.T) {
	n, base := localNode(t)
	dir := base + `\programs`
	n.must(t, n.call("make_dir", dir))
	system := func(name string) string { return filepath.Join(os.Getenv("SystemRoot"), "System32", name) }
	upload := func(source string) string {
		t.Helper()
		content, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir+`\.tool.exe.norca-new`, content, 0o600); err != nil {
			t.Fatal(err)
		}
		return programFile(t, t.TempDir(), "x", string(content)).SHA256
	}
	state := func() string { return strings.TrimSpace(n.must(t, n.call("file_state", dir, "tool"))) }

	if got := state(); got != "file none - - -" {
		t.Fatal(got)
	}
	first := upload(system("PING.EXE"))
	if _, err := n.run("test", n.call("place", dir, "tool", strings.Repeat("0", 64))); err == nil || !strings.Contains(err.Error(), "did not arrive whole") {
		t.Errorf("another digest: %v", err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
	upload(system("PING.EXE"))
	n.must(t, n.call("place", dir, "tool", first))
	if got := state(); got != "file program "+first+" ok -" {
		t.Fatal(got)
	}

	start := func() *exec.Cmd {
		t.Helper()
		c := exec.Command(dir+`\tool.exe`, "-n", "60", "127.0.0.1")
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Process.Kill() })
		return c
	}
	stop := func(c *exec.Cmd) { _ = c.Process.Kill(); _ = c.Wait() }

	running := start()
	second := upload(system("where.exe"))
	n.must(t, n.call("place", dir, "tool", second))
	if got := state(); got != "file program "+second+" ok old" {
		t.Fatalf("after the replacement of a running program: %s", got)
	}
	n.must(t, n.call("clean", dir, "tool"))
	if got := state(); got != "file program "+second+" ok old" {
		t.Fatalf("the old file still runs: %s", got)
	}
	upload(system("PING.EXE"))
	if _, err := n.run("test", n.call("place", dir, "tool", first)); err == nil || !strings.Contains(err.Error(), "still runs") {
		t.Errorf("a replacement while the version before runs: %v", err)
	}
	if got := state(); got != "file program "+second+" ok old" {
		t.Errorf("after it: %s", got)
	}
	stop(running)
	n.must(t, n.call("clean", dir, "tool"))
	if got := state(); !strings.HasSuffix(got, " ok -") {
		t.Fatalf("the old file is left: %s", got)
	}

	// A running program that is to be deleted.
	upload(system("PING.EXE"))
	n.must(t, n.call("place", dir, "tool", first))
	running = start()
	if got := answers(n.must(t, n.call("remove", dir, "tool")), "remove"); len(got) != 1 || got[0] != "kept" {
		t.Errorf("deleted while it runs: %q", got)
	}
	if got := state(); got != "file none - - old" {
		t.Errorf("after the first try to delete: %s", got)
	}
	stop(running)
	if got := answers(n.must(t, n.call("remove", dir, "tool")), "remove"); len(got) != 1 || got[0] != "done" {
		t.Errorf("not deleted: %q", got)
	}

	// Rights of others on the file.
	upload(system("where.exe"))
	n.must(t, n.call("place", dir, "tool", second))
	icacls(t, dir+`\tool.exe`, "/grant", "*S-1-5-32-545:(W)")
	if got := state(); got != "file program "+second+" other -" {
		t.Errorf("a file that users can write: %s", got)
	}
	names := func(d string) string { return strings.ReplaceAll(n.must(t, n.call("dir_names", d)), "\r", "") }
	if got := names(dir); got != "dir there\nname tool.exe\n" {
		t.Errorf("the names of the directory: %q", got)
	}
	if got := names(dir + "none"); got != "" {
		t.Errorf("the names of no directory: %q", got)
	}
	n.must(t, n.call("remove", dir, "tool"), n.call("remove_dir", dir))
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the empty directory is left: %v", err)
	}
}

func TestLocalRecord(t *testing.T) {
	n, base := localNode(t)
	dir := base + `\norca-deployer`
	record := dir + `\programs.json`
	put := func(content string) {
		t.Helper()
		if err := os.WriteFile(record+uploadSuffix, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		n.must(t, n.call("move_record", record))
		if got, _ := os.ReadFile(record); string(got) != content {
			t.Fatalf("the record is %q", got)
		}
	}
	n.must(t, n.call("make_dir", base))
	// A record that others can write is found before the rights are changed.
	mkdir(t, dir)
	write(t, record)
	icacls(t, record, "/grant", "*S-1-5-32-545:(M)")
	before := tree(t, dir)
	if _, err := n.run("test", n.call("check_record", dir), n.call("secure_dir", dir)); err == nil || !strings.Contains(err.Error(), "programs.json can be changed by") {
		t.Errorf("a record of somebody else: %v", err)
	}
	if after := tree(t, dir); after != before {
		t.Errorf("changed from\n%s\nto\n%s", before, after)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	n.must(t, n.call("check_record", dir), n.call("secure_dir", dir))
	if s := sddl(t, dir); strings.Count(s, "(") != 2 || !strings.Contains(s, "D:P") || strings.Contains(s, "BU") {
		t.Errorf("the directory has the rights %s", s)
	}
	put("one")
	put("two")
	n.must(t, n.call("check_record", dir))
	icacls(t, record, "/grant", "*S-1-5-32-545:(W)")
	if _, err := n.run("test", n.call("check_record", dir)); err == nil || !strings.Contains(err.Error(), "programs.json can be changed by") {
		t.Errorf("a record that users can write: %v", err)
	}
	// A new record has the rights of the directory, not those of the old one.
	put("three")
	n.must(t, n.call("own_file", record), n.call("check_record", dir))
	if s := sddl(t, record); strings.Contains(s, ";BU)") {
		t.Errorf("the record has the rights %s", s)
	}
	n.must(t, n.call("remove_record", record), n.call("remove_record", record))
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Errorf("the record is left: %v", err)
	}
}
