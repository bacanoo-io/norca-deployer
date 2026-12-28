// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build windows && pwshlocal

package windowsdir_test

// The rights of the directories of Norca, with the PowerShell of this machine
// and below a directory that has the rights of C:\ProgramData:
//
//	go test -tags pwshlocal -run TestLocalNorca -v ./internal/platform/windowsdir/

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/windowsdir"
	"github.com/bacanoo-io/norca-deployer/internal/platform/windowsdir/windowsdirtest"
)

const (
	users = "S-1-5-32-545"
	// other is an account that every Windows has: LOCAL SERVICE.
	other = "S-1-5-19"
)

// node is a node with the default paths below a temporary directory.
type node struct {
	windowsdir.NorcaDirs
	me, root string
	conn     windowsdirtest.Conn
	// change, when set, changes each command before it runs.
	change func(cmd string) string
}

func newNode(t *testing.T) *node {
	t.Helper()
	me, data := windowsdirtest.ProgramData(t)
	root := data + `\it's $x`
	n := &node{me: me, root: root, conn: windowsdirtest.Conn{Connector: connector.NewLocalConnector(t.Context()), ProgramData: data}}
	n.Config, n.TLS, n.Data, n.Log = root+`\config`, root+`\config\tls`, root+`\data`, root+`\logs`
	return n
}

// existing puts the files of a node of an earlier version there.
func (n *node) existing(t *testing.T) *node {
	t.Helper()
	for _, f := range []string{
		`config\norca.hcl`, `config\tls\server-key.pem`, `data\server\raft\raft.db`, `data\client\state.db`, `data\deployer\cli.body`,
		`data\alloc\a1\task\local\out.txt`, `data\alloc\a1\alloc\logs\x.stdout.0`, `logs\norca.log`,
	} {
		windowsdirtest.MakeDir(t, filepath.Dir(n.root+`\`+f))
		windowsdirtest.WriteFile(t, n.root+`\`+f, "x")
	}
	return n
}

// swap changes a text in the commands that have it. The text must be in the
// commands with the function, or the test would show nothing.
func swap(function, old, text string) func(string) string {
	return func(cmd string) string {
		if strings.Contains(cmd, "\nfunction "+function+"(") && !strings.Contains(cmd, old) {
			panic(function + " has no " + old)
		}
		return strings.Replace(cmd, old, text, 1)
	}
}

// ownerOf gives what the condition names another owner. The real one cannot be
// set without administrator rights.
func ownerOf(condition, owner string) func(string) string {
	const read = "$o=$a.GetOwner($sid).Value"
	return swap("unsafe", read, read+"; if ("+condition+") { $o = '"+owner+"' }")
}

// commands are the commands for the directories of the node.
func (n *node) commands(t *testing.T) []string {
	t.Helper()
	cmds, err := windowsdir.NorcaCommands(n.NorcaDirs)
	if err != nil {
		t.Fatal(err)
	}
	return cmds
}

// run runs the commands until one fails.
func (n *node) run(cmds []string) (string, error) {
	var out strings.Builder
	conn := n.conn
	conn.Longer = n.change != nil
	for _, cmd := range cmds {
		if n.change != nil {
			cmd = n.change(cmd)
		}
		o, err := conn.ExecuteCommand(cmd)
		out.WriteString(o)
		if err != nil {
			return out.String(), err
		}
	}
	return out.String(), nil
}

func (n *node) apply(t *testing.T) string {
	t.Helper()
	out, err := n.run(n.commands(t))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// tree are the rights of dir and of all in it, by their paths from there.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	var paths []string
	if err := filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		paths = append(paths, p)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	res := map[string]string{}
	for p, s := range windowsdirtest.SDDL(t, paths...) {
		res[strings.TrimPrefix(p, dir)] = s
	}
	return res
}

var entryRe = regexp.MustCompile(`\(A;([A-Z]*);([^;]*);;;([^)]*)\)`)

// rights are the entries of an access list by their accounts, in the form
// "flags rights", without the flag of an entry from above.
func rights(sddl string) map[string][]string {
	res := map[string][]string{}
	for _, m := range entryRe.FindAllStringSubmatch(sddl, -1) {
		account := m[3]
		switch account {
		case "BU":
			account = users
		case "LS":
			account = other
		}
		res[account] = append(res[account], strings.ReplaceAll(m[1], "ID", "")+" "+m[2])
	}
	for _, entries := range res {
		slices.Sort(entries) // Windows gives them in another order after a change
	}
	return res
}

// check compares the rights of the directories with the table of
// doc/windows.md. service is the account of the service, or empty.
func (n *node) check(t *testing.T, service string) {
	t.Helper()
	const full, read, readHere = "OICI FA", "OICI 0x1200a9", " 0x1200a9"
	want := func(svc, usr string) map[string][]string {
		res := map[string][]string{n.me: {full}, "SY": {full}}
		if service != "" && svc != "" {
			res[service] = []string{svc}
		}
		if usr != "" {
			res[users] = []string{usr}
		}
		return res
	}
	for dir, w := range map[string]map[string][]string{
		n.Config: want(read, ""), n.TLS: want(read, ""), n.Data: want(full, readHere), n.Log: want(full, ""),
		n.Data + `\server`: want(full, ""), n.Data + `\client`: want(full, ""), n.Data + `\plugins`: want(full, ""),
	} {
		s := windowsdirtest.SDDL(t, dir)[dir]
		got := rights(s)
		same := len(got) == len(w) && strings.Contains(s, "D:P")
		for account, r := range w {
			same = same && slices.Equal(got[account], r)
		}
		if !same {
			t.Errorf("%s has the rights %s, want %v", dir, s, w)
		}
		if dir == n.Data {
			continue
		}
		for p, s := range tree(t, dir) {
			for account := range rights(s) {
				if account != n.me && account != "SY" && account != service {
					t.Errorf("%s in %s has the rights %s", p, dir, s)
				}
			}
			if service != "" && len(rights(s)[service]) == 0 {
				t.Errorf("the service cannot read %s in %s: %s", p, dir, s)
			}
		}
	}
}

func TestLocalNorca_NewNode(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.Jobs = []string{n.Data + `\volumes\pg`}
	out := n.apply(t)
	n.check(t, "")
	for _, d := range []string{n.root, n.Config, n.TLS, n.Data, n.Data + `\alloc`, n.Data + `\plugins`, n.Log} {
		if strings.Count(out, "changed "+d+"\r\n") != 1 {
			t.Errorf("%q does not say once that %s changed", out, d)
		}
	}
	// The users read the parent and make nothing there.
	if s := windowsdirtest.SDDL(t, n.root)[n.root]; !slices.Equal(rights(s)[users], []string{"OICI 0x1200a9"}) {
		t.Errorf("%s has the rights %s", n.root, s)
	}
	// data\alloc and the volume have the entries of C:\ProgramData.
	pd := rights(windowsdirtest.SDDL(t, n.conn.ProgramData)[n.conn.ProgramData])
	for _, d := range []string{n.Data + `\alloc`, n.Data + `\volumes\pg`} {
		s := windowsdirtest.SDDL(t, d)[d]
		got := rights(s)
		for account, r := range pd {
			if len(got) != len(pd) || !slices.Equal(got[account], r) {
				t.Errorf("%s has the rights %s, want %v", d, s, pd)
			}
		}
	}

	// What the deployer writes later has the rights of its directory.
	for _, p := range []string{n.Config + `\norca.hcl`, n.TLS + `\server-key.pem`} {
		for _, content := range []string{"first", "second"} {
			if _, err := connector.SyncFile(n.conn, p, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	n.check(t, "")
}

func TestLocalNorca_ExistingNode(t *testing.T) {
	t.Parallel()
	n := newNode(t).existing(t)
	// Files of the agent and of tasks that came another way.
	windowsdirtest.Icacls(t, n.Data+`\alloc\a1\task\local\out.txt`, "/grant", "*"+other+":(M)")
	windowsdirtest.Icacls(t, n.Data+`\alloc\a1\alloc`, "/inheritance:d")
	windowsdirtest.Icacls(t, n.TLS+`\server-key.pem`, "/inheritance:d")
	before := tree(t, n.Data+`\alloc`)
	if s := tree(t, n.TLS)[`\server-key.pem`]; len(rights(s)[users]) == 0 {
		t.Fatalf("the test shows nothing: %s", s)
	}
	out := n.apply(t)
	n.check(t, "")
	// The entries of data\alloc itself are its own now, and Windows writes two
	// of one account as one. Those in it are the same to the letter.
	after := tree(t, n.Data+`\alloc`)
	if len(before) != len(after) || len(before) < 8 {
		t.Fatalf("%d paths before and %d after", len(before), len(after))
	}
	for p, s := range before {
		got, want := rights(after[p]), rights(s)
		if p == "" {
			want[n.me] = []string{"OICI FA"}
		}
		for account, r := range want {
			slices.Sort(r)
			slices.Sort(got[account])
			if len(got) != len(want) || !slices.Equal(got[account], r) {
				t.Errorf("alloc%s had the rights %s and has %s", p, s, after[p])
			}
		}
	}
	// A new task gets what it got before.
	windowsdirtest.MakeDir(t, n.Data+`\alloc\a2`)
	was, is := rights(before[`\a1`]), rights(tree(t, n.Data+`\alloc`)[`\a2`])
	for account, r := range was {
		slices.Sort(r)
		slices.Sort(is[account])
		if len(was) != len(is) || !slices.Equal(is[account], r) {
			t.Errorf("a new directory has the rights %v, want %v", is, was)
		}
	}
	// The directory of the CLI is no open one either.
	if s := tree(t, n.Data+`\deployer`)[`\cli.body`]; len(rights(s)[users]) != 0 {
		t.Errorf("cli.body has the rights %s", s)
	}
	if strings.Contains(out, "warn SYSTEM") || strings.Contains(out, "CREATOR") {
		t.Errorf("output %q", out)
	}
}

func TestLocalNorca_SecondRun(t *testing.T) {
	t.Parallel()
	for name, n := range map[string]*node{"new": newNode(t), "existing": newNode(t).existing(t)} {
		for _, service := range []string{"", other} {
			n.Service = service
			n.apply(t)
			if out := n.apply(t); out != "" {
				t.Errorf("%s, service %q: the second run says %q", name, service, out)
			}
			n.check(t, service)
		}
	}
}

// A run that stops after each of the commands, and then one that does not.
func TestLocalNorca_Interrupted(t *testing.T) {
	t.Parallel()
	for name, start := range map[string]func(*testing.T) *node{
		"new":      newNode,
		"existing": func(t *testing.T) *node { t.Helper(); return newNode(t).existing(t) },
	} {
		t.Run(name, func(t *testing.T) {
			var want map[string]string
			count := len(start(t).commands(t))
			for stop := range count {
				n := start(t)
				cmds := n.commands(t)
				var alloc map[string][]string
				if name == "existing" {
					alloc = rights(tree(t, n.Data+`\alloc`)[`\a1`])
				}
				if _, err := n.run(cmds[:stop]); err != nil {
					t.Fatal(err)
				}
				if name == "existing" {
					if got := rights(tree(t, n.Data+`\alloc`)[`\a1`]); len(got) != len(alloc) {
						t.Errorf("after %d commands an allocation has the rights %v, and had %v", stop, got, alloc)
					}
				}
				n.apply(t)
				n.check(t, "")
				got := tree(t, n.root)
				if want == nil {
					want = got // that of a whole run
				}
				for p, s := range got {
					if len(got) != len(want) || want[p] != s {
						t.Errorf("after a stop at %d %s has the rights %s, want %s", stop, p, s, want[p])
					}
				}
			}
		})
	}
}

// A file that somebody else owns or can change stops the node, and the error
// names it. The files of the tasks are not searched.
func TestLocalNorca_ForeignFile(t *testing.T) {
	t.Parallel()
	owned := ownerOf("$i.Name -like '*stranger*'", users)
	for _, tt := range []struct {
		name, path, want string
		change           func(string) string
	}{
		{"owner in plugins", `data\plugins\stranger.exe`, "stranger.exe belongs to ", owned},
		{"owner in tls", `config\tls\stranger.pem`, "stranger.pem belongs to ", owned},
		{"owner in logs", `logs\deep\stranger.log`, "stranger.log belongs to ", owned},
		{"rights in plugins", `data\plugins\own.exe`, "own.exe can be changed by ", nil},
		{"rights in tls", `config\tls\own.pem`, "own.pem can be changed by ", nil},
		{"a file of a task", `data\alloc\a1\stranger.exe`, "", owned},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(t).existing(t)
			n.change = tt.change
			p := n.root + `\` + tt.path
			windowsdirtest.MakeDir(t, filepath.Dir(p))
			windowsdirtest.WriteFile(t, p, "x")
			if tt.change == nil || tt.want == "" {
				windowsdirtest.Icacls(t, p, "/grant", "*"+users+":(M)")
			}
			before := windowsdirtest.SDDL(t, n.Config)[n.Config]
			// Twice: the first run must not hide it from the second.
			for range 2 {
				_, err := n.run(n.commands(t))
				if tt.want == "" {
					if err != nil {
						t.Errorf("err %v", err)
					}
					continue
				}
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("err %v, want %q", err, tt.want)
				}
				if after := windowsdirtest.SDDL(t, n.Config)[n.Config]; after != before {
					t.Errorf("the rights changed from %s to %s", before, after)
				}
			}
		})
	}
	// A file that comes while the directories are locked.
	t.Run("between the test and the lock", func(t *testing.T) {
		n := newNode(t).existing(t)
		n.change = func(cmd string) string {
			if strings.Contains(cmd, "\nlock_dir ") {
				windowsdirtest.WriteFile(t, n.TLS+`\stranger.pem`, "x")
			}
			return owned(cmd)
		}
		if _, err := n.run(n.commands(t)); err == nil || !strings.Contains(err.Error(), "stranger.pem belongs to ") {
			t.Errorf("err %v", err)
		}
	})
}

// A parent in which others can swap a directory, or a directory of somebody
// else, stops the node before anything is changed.
func TestLocalNorca_UnsafeDirectory(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, want string
		set        func(t *testing.T, n *node)
	}{
		{"a parent whose content others can delete", `$x can be changed by `, func(t *testing.T, n *node) {
			t.Helper()
			windowsdirtest.Icacls(t, n.root, "/grant", "*"+users+":(DC)")
		}},
		{"a parent above it", `ProgramData can be changed by `, func(t *testing.T, n *node) {
			t.Helper()
			windowsdirtest.Icacls(t, n.conn.ProgramData, "/grant", "*"+users+":(DC)")
		}},
		{"plugins of somebody else", `plugins belongs to `, func(t *testing.T, n *node) {
			t.Helper()
			windowsdirtest.MakeDir(t, n.Data+`\plugins`)
			n.change = ownerOf("$i.Name -eq 'plugins'", users)
		}},
		{"a file", `client is no directory`, func(t *testing.T, n *node) {
			t.Helper()
			windowsdirtest.MakeDir(t, n.Data)
			windowsdirtest.WriteFile(t, n.Data+`\client`, "x")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(t)
			windowsdirtest.MakeDir(t, n.Config)
			tt.set(t, n)
			before := windowsdirtest.SDDL(t, n.Config)[n.Config]
			if _, err := n.run(n.commands(t)); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err %v, want %q", err, tt.want)
			}
			if after := windowsdirtest.SDDL(t, n.Config)[n.Config]; after != before {
				t.Errorf("the rights changed from %s to %s", before, after)
			}
		})
	}
}

// On another drive than C:, a directory that was made without rights of its own
// can be changed by every user. The commands of the error help, and what is in
// the directory needs no commands of its own.
func TestLocalNorca_Advice(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	windowsdirtest.Icacls(t, n.conn.ProgramData, "/grant", "*S-1-5-11:(OI)(CI)(IO)(M)")
	n.existing(t)
	cmds := n.commands(t)
	_, err := n.run(cmds)
	if err == nil || !strings.Contains(err.Error(), "$x can be changed by ") {
		t.Fatalf("err %v", err)
	}
	advice := windowsdir.AdviseNorca(err).Error()
	for _, args := range [][]string{{"/inheritance:d"}, {"/remove:g", "*S-1-5-11"}} {
		if !strings.Contains(advice, "icacls <path> "+args[0]) {
			t.Errorf("%q does not name %s", advice, args[0])
		}
		windowsdirtest.Icacls(t, n.root, args...)
	}
	n.apply(t)
	n.check(t, "")
}

// The service can have an account of its own, which owns what the agent wrote.
// Somebody gave it rights by hand, on the parent as the shortest way.
func TestLocalNorca_ServiceAccount(t *testing.T) {
	t.Parallel()
	n := newNode(t).existing(t)
	windowsdirtest.Icacls(t, n.root, "/grant", "*"+other+":(OI)(CI)(M)")
	windowsdirtest.Icacls(t, n.Config+`\norca.hcl`, "/grant", "*"+other+":(M)")
	n.Service = other
	n.change = ownerOf("'raft.db', 'state.db', 'norca.log', 'client', 'alloc' -contains $i.Name", other)
	out := n.apply(t)
	n.check(t, other)
	for p, s := range tree(t, n.Config) {
		for _, r := range rights(s)[other] {
			if !strings.HasSuffix(r, " 0x1200a9") {
				t.Errorf("the service can change %s: %s", p, s)
			}
		}
	}
	for _, dir := range []string{`\server`, `\client`} {
		for p, s := range tree(t, n.Data+dir) {
			if !strings.HasSuffix(rights(s)[other][0], " FA") {
				t.Errorf("the service cannot change %s in %s: %s", p, dir, s)
			}
		}
	}
	if strings.Contains(out, "warn ") {
		t.Errorf("output %q", out)
	}

	// What the service owns in config_dir is an error: the owner of a file can
	// always change it.
	n.change = ownerOf("$i.Name -eq 'norca.hcl'", other)
	if _, err := n.run(n.commands(t)); err == nil || !strings.Contains(err.Error(), "norca.hcl belongs to ") {
		t.Errorf("err %v", err)
	}
}

// The account of the service, with a function in the place of the cmdlet that
// reads it: the test makes no service.
func TestLocalNorca_ServiceAccount_Lookup(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.conn.Longer = true
	for _, tt := range []struct{ service, want, err string }{
		{"", "", ""},
		{"[pscustomobject]@{StartName = ''}", "", ""},
		{"[pscustomobject]@{StartName = 'LocalSystem'}", "", ""},
		{`[pscustomobject]@{StartName = 'NT AUTHORITY\SYSTEM'}`, "", ""},
		{`[pscustomobject]@{StartName = 'NT AUTHORITY\LocalService'}`, other, ""},
		{`[pscustomobject]@{StartName = ".\$env:USERNAME"}`, n.me, ""},
		{`[pscustomobject]@{StartName = '.\no-such-account-9f3'}`, "", `.\no-such-account-9f3`},
		{"throw 'no answer from the node'", "", "no answer from the node"},
	} {
		conn := replacing{n.conn, "function Get-CimInstance($c, $Filter) { if ($Filter -eq \"Name='norca'\") { " + tt.service + " } else { throw $Filter } }\n"}
		got, err := windowsdir.ServiceAccount(conn, "norca")
		if got != tt.want || (err != nil) != (tt.err != "") || err != nil && !strings.Contains(err.Error(), tt.err) {
			t.Errorf("%s: got %q, %v", tt.service, got, err)
		}
	}
	// The cmdlet of this machine, which has no service with this name.
	if got, err := windowsdir.ServiceAccount(n.conn, "no-such-service-9f3"); got != "" || err != nil {
		t.Errorf("got %q, %v", got, err)
	}
}

// replacing puts a function before each command.
type replacing struct {
	windowsdirtest.Conn
	function string
}

func (r replacing) ExecuteCommand(cmd string) (string, error) {
	return r.Conn.ExecuteCommand(r.function + cmd)
}

// Everything can be in config_dir, where the service only reads. It keeps its
// rights in the other directories at every moment.
func TestLocalNorca_ServiceNested(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	n.Config, n.TLS = n.root, n.root+`\tls`
	for _, f := range []string{`\norca.hcl`, `\tls\server-key.pem`, `\data\server\raft.db`, `\data\alloc\a1\out.txt`, `\logs\norca.log`} {
		windowsdirtest.MakeDir(t, filepath.Dir(n.root+f))
		windowsdirtest.WriteFile(t, n.root+f, "x")
	}
	windowsdirtest.Icacls(t, n.root, "/grant", "*"+other+":(OI)(CI)(F)")
	n.Service = other
	alloc := rights(tree(t, n.Data+`\alloc`)[`\a1\out.txt`])
	// Each call in a command of its own: which ones share a command depends on
	// the length of the paths.
	var calls []string
	for _, cmd := range n.commands(t) {
		i := strings.Index(cmd, "\n$svc=")
		lines := strings.Split(cmd[i+1:], "\n")
		for _, call := range lines[1:] {
			calls = append(calls, cmd[:i+1]+lines[0]+"\n"+call)
		}
	}
	for _, cmd := range calls {
		if _, err := n.conn.ExecuteCommand(cmd); err != nil {
			t.Fatal(err)
		}
		for p, s := range windowsdirtest.SDDL(t, n.Data+`\server\raft.db`, n.Log+`\norca.log`) {
			if r := rights(s)[other]; len(r) != 1 || r[0] != " FA" {
				t.Errorf("the service lost its right to write %s: %s", p, s)
			}
		}
	}
	if got := rights(tree(t, n.Data+`\alloc`)[`\a1\out.txt`]); len(got) != len(alloc) || len(got[users]) != 1 {
		t.Errorf("a file of a task has the rights %v, and had %v", got, alloc)
	}
	if out := n.apply(t); out != "" {
		t.Errorf("the second run says %q", out)
	}
	for _, p := range []string{n.Config + `\norca.hcl`, n.TLS + `\server-key.pem`} {
		if r := rights(windowsdirtest.SDDL(t, p)[p]); len(r[users]) != 0 || !slices.Equal(r[other], []string{" 0x1200a9"}) {
			t.Errorf("%s has the rights %v", p, r)
		}
	}
}

// A right that somebody gave by hand is taken away, and the output names the
// account.
func TestLocalNorca_HandGrant(t *testing.T) {
	t.Parallel()
	n := newNode(t).existing(t)
	n.apply(t)
	windowsdirtest.Icacls(t, n.Log, "/grant", "*"+other+":(OI)(CI)(RX)")
	windowsdirtest.Icacls(t, n.TLS+`\server-key.pem`, "/grant", "*"+other+":(R)", "/grant", "*"+users+":(R)")
	windowsdirtest.Icacls(t, n.Config+`\norca.hcl`, "/inheritance:d")
	out := n.apply(t)
	n.check(t, "")
	for _, want := range []string{" loses its access to " + n.Log + "\r\n", " loses its access to " + n.TLS + `\server-key.pem` + "\r\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q has no %q", out, want)
		}
	}
	if got := strings.Count(out, "warn "); got != 3 {
		t.Errorf("%d warnings in %q, want 3", got, out)
	}
	if out := n.apply(t); out != "" {
		t.Errorf("the second run says %q", out)
	}
}

// The agent works on in its directories: a file or a directory that is deleted
// in the middle of a test is no error.
func TestLocalNorca_FileGone(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ gone, function, before, remove string }{
		{`data\server\raft`, "items", "$l=try{Get-ChildItem", "if ($d -eq %s) { Remove-Item -Recurse -Force -LiteralPath $d }; "},
		{`data\client\state.db`, "check_item", "$bad=unsafe $i", "if ($i.FullName -eq %s) { Remove-Item -LiteralPath $i.FullName }; "},
		{`logs\norca.log`, "close_dir", "$a=$i.GetAccessControl(2);$f=", "if ($i.FullName -eq %s) { Remove-Item -LiteralPath $i.FullName }; "},
	} {
		t.Run(tt.gone, func(t *testing.T) {
			n := newNode(t).existing(t)
			p := n.root + `\` + tt.gone
			n.change = swap(tt.function, tt.before, fmt.Sprintf(tt.remove, connector.PSQuote(p))+tt.before)
			n.apply(t)
			if _, err := os.Stat(p); err == nil {
				t.Error("the test shows nothing: the file is there")
			}
		})
	}
}

// Two runs of the deployer use the directory of the CLI at once: a private file
// that the other one removes in the middle of the test is no error.
func TestLocalSecure_FileGone(t *testing.T) {
	_, data := windowsdirtest.ProgramData(t)
	dir := data + `\deployer`
	if err := windowsdir.Secure(windowsdirtest.Conn{}, "", dir); err != nil {
		t.Fatal(err)
	}
	p := dir + `\cli-0123456789abcdef.body`
	windowsdirtest.WriteFile(t, p, "x")
	const before = "$bad=unsafe $i $mask"
	change := swap("check_files", before, "Remove-Item -LiteralPath $i.FullName; "+before)
	for _, cmd := range windowsdir.SecureCommands("", dir) {
		if out, err := (windowsdirtest.Conn{Longer: true}).ExecuteCommand(change(cmd)); err != nil {
			t.Errorf("%v: %s", err, out)
		}
	}
	if _, err := os.Stat(p); err == nil {
		t.Error("the test shows nothing: the file is there")
	}
}

// An alias of PowerShell comes before a function, so no function can have the
// name of one.
func TestLocalNorca_NoAlias(t *testing.T) {
	t.Parallel()
	names := map[string]bool{}
	n := &node{Config: `C:\n\c`, Data: `C:\n\d`, Service: other}
	for _, cmd := range n.commands(t) {
		for _, m := range regexp.MustCompile(`(?m)^function (\w+)`).FindAllStringSubmatch(cmd, -1) {
			names[m[1]] = true
		}
	}
	if len(names) < 15 {
		t.Fatalf("only %d functions", len(names))
	}
	out, err := windowsdirtest.Conn{}.ExecuteCommand("(Get-Alias).Name")
	if err != nil {
		t.Fatal(err)
	}
	for alias := range strings.FieldsSeq(out) {
		if names[strings.ToLower(alias)] {
			t.Errorf("the function %s has the name of an alias", alias)
		}
	}
}

// Where the agent writes nothing, a file that comes while the directory is
// closed is refused, whoever owns it: the new rights hide those that it had.
func TestLocalNorca_FileInBetween(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, came string
		refused    bool
	}{
		{"plugins", `data\plugins\new.exe`, true},
		{"config", `config\new.hcl`, true},
		{"a directory in tls", `config\tls\sub\new.pem`, true},
		{"logs, where the agent writes", `logs\new.log`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(t).existing(t)
			windowsdirtest.MakeDir(t, n.Data+`\plugins`)
			windowsdirtest.WriteFile(t, n.Data+`\plugins\old.exe`, "x")
			dir, name := n.root+`\`+filepath.Dir(tt.came), filepath.Base(tt.came)
			if name == "new.pem" {
				dir, name = filepath.Dir(dir), "sub"
			}
			came := dir + `\` + name
			// The last moment: the rights are read, and then set.
			make := "if ($d -eq " + connector.PSQuote(dir) + ") { [void][IO.Directory]::CreateDirectory(" + connector.PSQuote(n.root+`\`+filepath.Dir(tt.came)) +
				"); [IO.File]::WriteAllText(" + connector.PSQuote(n.root+`\`+tt.came) + ", 'x') }; "
			const set = "$i.SetAccessControl($a)"
			lock, shut := swap("lock_dir", set, make+set), swap("shut_dir", set, make+set)
			n.change = func(cmd string) string {
				if strings.Contains(cmd, "\nfunction shut_dir(") {
					return shut(cmd)
				}
				return lock(cmd)
			}
			_, err := n.run(n.commands(t))
			if !tt.refused {
				if err != nil {
					t.Error(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), came) || !strings.Contains(windowsdir.AdviseNorca(err).Error(), ".refused") {
				t.Fatalf("err %v", err)
			}
			if _, err := os.Stat(came); err == nil {
				t.Errorf("%s has its name still, and the next run would take it", came)
			}
			if moved, _ := filepath.Glob(came + ".*.refused"); len(moved) != 1 {
				t.Errorf("moved: %q", moved)
			}
			n.change = nil
			n.apply(t)
			n.check(t, "")
		})
	}
}

// A directory that is swapped after its first test, for another owner or a
// link, is found when it gets its rights.
func TestLocalNorca_SwappedDirectory(t *testing.T) {
	t.Parallel()
	t.Run("another owner", func(t *testing.T) {
		n := newNode(t).existing(t)
		n.change = func(cmd string) string {
			if strings.Contains(cmd, "\nlock_dir ") {
				return ownerOf("$i.FullName -eq "+connector.PSQuote(n.Log), users)(cmd)
			}
			return cmd
		}
		if _, err := n.run(n.commands(t)); err == nil || !strings.Contains(err.Error(), `\logs belongs to `) {
			t.Errorf("err %v", err)
		}
	})
	t.Run("a link", func(t *testing.T) {
		n := newNode(t)
		windowsdirtest.MakeDir(t, n.Log)
		windowsdirtest.MakeDir(t, n.root+`\elsewhere`)
		q := connector.PSQuote
		const set = "$i.SetAccessControl($a)"
		n.change = swap("lock_dir", set, set+"; if ($d -eq "+q(n.Log)+") { [IO.Directory]::Delete($d); cmd /c mklink /J $d "+q(n.root+`\elsewhere`)+" | Out-Null }")
		if _, err := n.run(n.commands(t)); err == nil || !strings.Contains(err.Error(), `\logs is no directory`) {
			t.Errorf("err %v", err)
		}
	})
}

// The service got an account after the first run. data\alloc has rights of its
// own then, and gets the entry beside the others.
func TestLocalNorca_ServiceAccountLater(t *testing.T) {
	t.Parallel()
	n := newNode(t).existing(t)
	n.apply(t)
	before := rights(windowsdirtest.SDDL(t, n.Data+`\alloc`)[n.Data+`\alloc`])
	n.Service = other
	if out := n.apply(t); strings.Count(out, "changed "+n.Data+`\alloc`+"\r\n") != 1 {
		t.Errorf("output %q", out)
	}
	n.check(t, other)
	for p, s := range tree(t, n.Data+`\alloc`) {
		if r := rights(s)[other]; len(r) == 0 || !strings.HasSuffix(r[0], " FA") {
			t.Errorf("the service cannot write alloc%s: %s", p, s)
		}
	}
	after := rights(windowsdirtest.SDDL(t, n.Data+`\alloc`)[n.Data+`\alloc`])
	delete(after, other)
	if !maps.EqualFunc(before, after, slices.Equal) {
		t.Errorf("the other entries were %v and are %v", before, after)
	}
	if out := n.apply(t); out != "" {
		t.Errorf("the second run says %q", out)
	}
}

// data\alloc can be a link to a directory on a larger drive. The link and the
// directory are tested, and the directory keeps its rights as its own.
func TestLocalNorca_AllocLink(t *testing.T) {
	t.Parallel()
	link := func(t *testing.T) (*node, string) {
		t.Helper()
		n := newNode(t)
		windowsdirtest.MakeDir(t, n.Data)
		target := n.conn.ProgramData + `\big\alloc`
		windowsdirtest.MakeDir(t, target+`\a1`)
		windowsdirtest.WriteFile(t, target+`\a1\out.txt`, "x")
		if out, err := exec.CommandContext(t.Context(), "cmd.exe", "/c", "mklink", "/J", n.Data+`\alloc`, target).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return n, target
	}
	t.Run("accepted", func(t *testing.T) {
		n, target := link(t)
		n.Service = other
		before := tree(t, target)
		n.apply(t)
		after := tree(t, target)
		if !strings.Contains(after[""], "D:P") {
			t.Errorf("the target has the rights %s", after[""])
		}
		for p, s := range before {
			got := rights(after[p])
			if len(got[other]) == 0 || len(got[users]) != len(rights(s)[users]) {
				t.Errorf("%s had the rights %s and has %s", p, s, after[p])
			}
		}
		if out := n.apply(t); out != "" {
			t.Errorf("the second run says %q", out)
		}
	})
	for _, tt := range []struct{ name, owned, want string }{
		{"a link of somebody else", "$i.LinkType", `\alloc belongs to `},
		{"a target of somebody else", `$i.FullName -like '*\big\alloc'`, `\big\alloc belongs to `},
		{"above the target", `$i.FullName -like '*\big'`, `\big belongs to `},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n, _ := link(t)
			n.change = ownerOf(tt.owned, users)
			if _, err := n.run(n.commands(t)); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err %v", err)
			}
		})
	}
	// This machine has no volume that is mounted into a directory, so the
	// target is given as Windows PowerShell names one.
	t.Run("a volume", func(t *testing.T) {
		n, target := link(t)
		const read = "$t=[string]@($i.Target)[0]"
		n.change = swap("alloc_of", read, `$t='Volume{0123}\'`)
		before := tree(t, target)
		if out, err := n.run(n.commands(t)); err != nil || strings.Contains(out, "warn ") {
			t.Errorf("output %q, err %v", out, err)
		}
		n.Service = other
		if out, err := n.run(n.commands(t)); err != nil || !strings.Contains(out, "warn "+n.Data+`\alloc is a volume`) {
			t.Errorf("output %q, err %v", out, err)
		}
		if after := tree(t, target); !maps.Equal(before, after) {
			t.Errorf("the rights were %v and are %v", before, after)
		}
	})
}

// An account that had access through an entry from above is named too, but not
// the users, for whom the directory is closed on purpose.
func TestLocalNorca_InheritedGrant(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	windowsdirtest.Icacls(t, n.conn.ProgramData, "/grant", "*"+other+":(OI)(CI)(R)", "/grant", "*S-1-5-11:(OI)(CI)(R)", "/grant", "*S-1-1-0:(OI)(CI)(R)")
	n.existing(t)
	out := n.apply(t)
	for _, d := range []string{n.Config, n.Data, n.Log} {
		if !strings.Contains(out, " loses its access to "+d+"\r\n") {
			t.Errorf("%q does not name %s", out, d)
		}
	}
	if got := strings.Count(out, "warn "); got != 3 {
		t.Errorf("%d warnings in %q, want 3", got, out)
	}
}

// A file whose rights cannot be read is an error with its name.
func TestLocalNorca_Unreadable(t *testing.T) {
	t.Parallel()
	// OWNER RIGHTS takes from the owner what it has without an entry.
	closed := func(t *testing.T, p string) {
		t.Helper()
		windowsdirtest.Icacls(t, p, "/inheritance:r", "/grant", "*S-1-3-4:(RA)")
	}
	for _, name := range []string{`config\tls\server-key.pem`, `data\client`} {
		t.Run(name, func(t *testing.T) {
			n := newNode(t)
			windowsdirtest.MakeDir(t, n.TLS)
			windowsdirtest.MakeDir(t, n.Data)
			p := n.root + `\` + name
			if name == `data\client` {
				windowsdirtest.MakeDir(t, p)
			} else {
				windowsdirtest.WriteFile(t, p, "x")
			}
			closed(t, p)
			_, err := n.run(n.commands(t))
			if err == nil || !strings.Contains(err.Error(), p+" cannot be read") || strings.Contains(err.Error(), "CLIXML") {
				t.Fatalf("err %v", err)
			}
			if !strings.Contains(windowsdir.AdviseNorca(err).Error(), "takeown /a /f <path>") {
				t.Errorf("no advice: %v", windowsdir.AdviseNorca(err))
			}
		})
	}
}

// A volume or the applications of jobs can be beside the directories, below a
// parent that this run makes. They get the rights that they had without it.
func TestLocalNorca_JobsBeside(t *testing.T) {
	t.Parallel()
	n := newNode(t)
	pg, apps := n.root+`\volumes\pg`, n.root+`\apps`
	n.Jobs = []string{pg, apps}
	n.apply(t)
	pd := rights(windowsdirtest.SDDL(t, n.conn.ProgramData)[n.conn.ProgramData])
	for _, d := range n.Jobs {
		if got := rights(windowsdirtest.SDDL(t, d)[d]); !maps.EqualFunc(got, pd, slices.Equal) {
			t.Errorf("%s has the rights %v, want %v", d, got, pd)
		}
	}
	if out := n.apply(t); out != "" {
		t.Errorf("the second run says %q", out)
	}

	// Below a parent that was there, the connector makes them as before.
	e := newNode(t).existing(t)
	e.Jobs = []string{e.root + `\volumes\pg`}
	e.apply(t)
	if _, err := os.Stat(e.Jobs[0]); err == nil {
		t.Error("the volume is made below an existing parent")
	}
}

// What the login of the deployer uploaded belongs to the Administrators and
// has only the rights of its directory. The login and the Administrators are
// one account in this test, so the rights show which files were changed.
func TestLocalNorca_OwnUploads(t *testing.T) {
	t.Parallel()
	n := newNode(t).existing(t)
	n.apply(t)
	mine, sub, foreign := n.Config+`\norca.hcl`, n.TLS+`\server-key.pem`, n.Config+`\stranger.hcl`
	windowsdirtest.WriteFile(t, foreign, "x")
	job := n.Data + `\alloc\a1\task\local\out.txt`
	for _, p := range []string{mine, sub, foreign, job} {
		windowsdirtest.Icacls(t, p, "/grant", "*"+other+":(R)")
	}
	cmds, err := windowsdir.OwnUploads(n.NorcaDirs)
	if err != nil {
		t.Fatal(err)
	}
	const read = "$o=$_.GetAccessControl(4).GetOwner($sid).Value"
	n.change = swap("own_uploads", read, read+"; if ($_.Name -like 'stranger*') { $o = '"+users+"' }")
	if out, err := n.run(cmds); err != nil || out != "" {
		t.Fatalf("output %q, err %v", out, err)
	}
	for p, left := range map[string]bool{mine: false, sub: false, foreign: true, job: true} {
		if _, has := rights(windowsdirtest.SDDL(t, p)[p])[other]; has != left {
			t.Errorf("%s: its own entry is left: %v, want %v", p, has, left)
		}
	}
}
