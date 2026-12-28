// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package windowsdir

import (
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

const testService = "S-1-5-21-1111111111-2222222222-3333333333-1001"

// defaultDirs are the directories of a node whose plan names none.
func defaultDirs() NorcaDirs {
	return NorcaDirs{
		Config: `C:\ProgramData\norca\config`, TLS: `C:\ProgramData\norca\config\tls`,
		Data: `C:\ProgramData\norca\data`, Log: `C:\ProgramData\norca\logs`,
	}
}

// norcaCalls are the calls of the commands in their order, without the
// functions and without what every command sets first.
func norcaCalls(t *testing.T, d NorcaDirs) []string {
	t.Helper()
	var calls []string
	cmds, err := NorcaCommands(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, cmd := range cmds {
		_, body, _ := strings.Cut(cmd, "\n$svc=")
		calls = append(calls, strings.Split(body, "\n")[1:]...)
	}
	return calls
}

// onlyCall is the place of the one call that starts with the text.
func onlyCall(t *testing.T, calls []string, start string) int {
	t.Helper()
	found := -1
	for i, c := range calls {
		if !strings.HasPrefix(c, start) {
			continue
		}
		if found >= 0 {
			t.Errorf("%q comes twice: %q", start, calls)
		}
		found = i
	}
	if found < 0 {
		t.Fatalf("no call %q in %q", start, calls)
	}
	return found
}

// cmd.exe takes 8191 characters, whatever the paths of the plan are.
func TestNorcaCommands_Length(t *testing.T) {
	long := func(name string) string {
		p := `D:\` + strings.Repeat(strings.Repeat("a", 24)+`\`, 7)
		return p + strings.Repeat("b", 200-len(p)-len(name)) + name
	}
	outer := long("n")[:150]
	for name, d := range map[string]NorcaDirs{
		"default": defaultDirs(),
		"long":    {Config: long("c"), TLS: long("t"), Data: long("d"), Log: long("l"), Service: testService},
		"long, everything in config_dir": {Config: outer, TLS: outer + `\` + strings.Repeat("t", 12), Data: outer + `\` + strings.Repeat("d", 12),
			Log: outer + `\` + strings.Repeat("l", 12), Service: testService, Jobs: []string{outer + `\` + strings.Repeat("d", 12) + `\apps`}},
	} {
		t.Run(name, func(t *testing.T) {
			cmds, err := NorcaCommands(d)
			if err != nil {
				t.Fatal(err)
			}
			for _, cmd := range cmds {
				if l := len("cmd.exe /c " + connector.PowerShellCommand(cmd)); l > 8191 {
					_, body, _ := strings.Cut(cmd, "\n$svc=")
					t.Errorf("%d characters: %s", l, body)
				}
			}
		})
	}
}

// A call that has no room in a command is an error, not a command that the node
// cuts.
func TestNorcaCommands_TooLong(t *testing.T) {
	long := `D:\` + strings.Repeat("x", 900)
	d := defaultDirs()
	d.Log = long
	cmds, err := NorcaCommands(d)
	if err == nil || !strings.Contains(err.Error(), long) || !strings.Contains(err.Error(), "too long") || cmds != nil {
		t.Errorf("%d commands, err %v", len(cmds), err)
	}
}

// The parents are tested before what is in them, and data\alloc has rights of
// its own before those of the data directory change. Each directory is locked
// once.
func TestNorcaCommands_Order(t *testing.T) {
	calls := norcaCalls(t, defaultDirs())
	at := func(start string) int { t.Helper(); return onlyCall(t, calls, start) }
	const root = `C:\ProgramData\norca`
	alloc, data := at(`keep_alloc '`+root+`\data\alloc'`), at(`lock_dir '`+root+`\data' `)
	// What is in a directory is tested before it is locked and after it.
	test := func(dir, mask string) int { t.Helper(); return at(`test_dir '` + dir + `' ` + mask) }
	for _, step := range [][2]int{
		{at(`base_dir 'C:\'`), at(`base_dir 'C:\ProgramData'`)},
		{at(`base_dir 'C:\ProgramData'`), at(`base_dir '` + root + `'`)},
		{at(`base_dir '` + root + `'`), at(`own_dir '` + root + `\config'`)},
		{at(`own_dir '` + root + `\config'`), at(`own_dir '` + root + `\config\tls'`)},
		{at(`own_dir '` + root + `\data'`), alloc},
		{alloc, at(`shut_dir '` + root + `\config' `)},
		{alloc, data},
		{at(`make_open '` + root + `\data\alloc'`), at(`test_alloc '` + root + `\data\alloc'`)},
		{at(`test_alloc '` + root + `\data\alloc'`), alloc},
		// The rights of an outer directory would hide those in an inner one.
		{at(`shut_dir '` + root + `\config\tls'`), at(`shut_dir '` + root + `\config' `)},
		{at(`lock_dir '` + root + `\data\server'`), data},
		{at(`lock_dir '` + root + `\data\client'`), data},
		{at(`shut_dir '` + root + `\data\plugins'`), data},
		{at(`tell_dir '` + root + `\config' `), at(`shut_dir '` + root + `\config\tls'`)},
		{test(root+`\config`, "0xD0040"), at(`shut_dir '` + root + `\config' `)},
		{at(`shut_dir '` + root + `\config' `), test(root+`\config`, "0xD0156")},
		{test(root+`\config`, "0xD0156"), at(`close_dir '` + root + `\config'`)},
		{test(root+`\data\plugins`, "0xD0040"), at(`shut_dir '` + root + `\data\plugins'`)},
		{at(`shut_dir '` + root + `\data\plugins'`), test(root+`\data\plugins`, "0xD0156")},
		{at(`lock_dir '` + root + `\logs'`), at(`close_dir '` + root + `\logs'`)},
	} {
		if step[0] >= step[1] {
			t.Errorf("%s comes after %s", calls[step[0]], calls[step[1]])
		}
	}
	for _, c := range calls {
		if strings.Contains(c, `\config\tls`) && strings.HasPrefix(c, "base_dir ") {
			t.Errorf("%s: this directory has a rule of its own", c)
		}
	}
}

// The directories can be in each other in every way that a plan allows.
func TestNorcaCommands_Nested(t *testing.T) {
	t.Run("everything in config_dir", func(t *testing.T) {
		calls := norcaCalls(t, NorcaDirs{Config: `D:\n`, TLS: `d:/N/tls/`, Data: `D:\n\data`, Log: `D:\n\logs`, Service: testService})
		lock := onlyCall(t, calls, `shut_dir 'D:\n' `)
		// The account of the service only reads config_dir. It must not lose the
		// right to write data and logs in between.
		for _, kept := range []string{`keep_alloc 'D:\n\data\alloc'`, `lock_dir 'D:\n\data' `, `lock_dir 'D:\n\logs'`} {
			if onlyCall(t, calls, kept) > lock {
				t.Errorf("%s comes after %s", kept, calls[lock])
			}
		}
		if c := calls[onlyCall(t, calls, `close_dir 'D:\n' `)]; !strings.HasSuffix(c, `@('tls', 'data', 'logs')`) {
			t.Errorf("%s searches a directory with another rule", c)
		}
		onlyCall(t, calls, `shut_dir 'd:\N\tls'`)
	})
	t.Run("the same directory twice", func(t *testing.T) {
		calls := norcaCalls(t, NorcaDirs{Config: `D:\n`, TLS: `D:\N`, Data: `D:\data`, Log: `D:\data`, Service: testService})
		if c := calls[onlyCall(t, calls, `shut_dir 'D:\n'`)]; !strings.Contains(c, "0x1200a9;;;$svc)") {
			t.Errorf("the service cannot read: %s", c)
		}
		// The rule of the logs is the narrower one: no user reads there.
		if c := calls[onlyCall(t, calls, `lock_dir 'D:\data'`)]; !strings.Contains(c, "FA;;;$svc)") || strings.Contains(c, ";;;BU") {
			t.Errorf("the rights are not those of both: %s", c)
		}
	})
	t.Run("logs in data_dir", func(t *testing.T) {
		d := defaultDirs()
		d.Log = d.Data + `\deep\logs`
		calls := norcaCalls(t, d)
		// The directory between the two has no rule, so it is tested.
		if onlyCall(t, calls, `base_dir '`+d.Data+`\deep'`) > onlyCall(t, calls, `own_dir '`+d.Log+`'`) {
			t.Errorf("the parent comes last: %q", calls)
		}
	})
	t.Run("a volume of jobs in data_dir", func(t *testing.T) {
		d := defaultDirs()
		d.Jobs = []string{d.Data + `\volumes\pg`, `C:\norca\apps`, d.Data, d.Data + `\server\x`}
		calls := norcaCalls(t, d)
		if onlyCall(t, calls, `keep_dir '`+d.Data+`' 'volumes\pg'`) > onlyCall(t, calls, `lock_dir '`+d.Data+`' `) {
			t.Errorf("the volume loses its rights: %q", calls)
		}
		if n := len(slices.DeleteFunc(calls, func(c string) bool { return !strings.HasPrefix(c, "keep_dir ") })); n != 1 {
			t.Errorf("%d directories are kept, want the volume", n)
		}
	})
	t.Run("a node without logs", func(t *testing.T) {
		d := defaultDirs()
		d.Log = ""
		for _, c := range norcaCalls(t, d) {
			if strings.Contains(c, "_dir ''") {
				t.Errorf("a call without a directory: %s", c)
			}
		}
	})
}

// A path is a literal in every command.
func TestNorcaCommands_Quoting(t *testing.T) {
	const base = `D:\it's $env:TEMP`
	d := NorcaDirs{Config: base + `\config`, TLS: base + `\tls`, Data: base + `\data`, Log: base + `\logs`}
	for _, c := range norcaCalls(t, d) {
		if strings.Contains(strings.ReplaceAll(c, `it''s`, ""), "it's") {
			t.Errorf("the path is not quoted: %s", c)
		}
	}
	onlyCall(t, norcaCalls(t, d), `own_dir 'D:\it''s $env:TEMP\config'`)
}
