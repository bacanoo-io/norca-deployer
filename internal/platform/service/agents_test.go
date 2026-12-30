// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
)

func TestAgents(t *testing.T) {
	for name, tt := range map[string]struct {
		windows bool
		out     string
		want    [][]string
	}{
		"none":           {out: "norca-end\n"},
		"one":            {out: "/usr/local/bin/norca agent -config=/etc/norca.d \nnorca-end\n", want: [][]string{{"/etc/norca.d"}}},
		"by its name":    {out: "norca agent -dev \nnorca-end\n", want: [][]string{nil}},
		"no arguments":   {out: "/opt/norca agent \nnorca-end\n", want: [][]string{nil}},
		"two files":      {out: "/a/norca agent -config /a/x -encrypt=k -config=/a/y \nnorca-end\n", want: [][]string{{"/a/x", "/a/y"}}},
		"tasks":          {out: "/a/norca executor {} \n/a/norca logmon \n\n/a/norca agent-info \nnorca-end\n"},
		"two agents":     {out: "/a/norca agent -config=/a \n/a/norca logmon \n/b/norca agent -config=/b \nnorca-end\n", want: [][]string{{"/a"}, {"/b"}}},
		"on Windows":     {windows: true, out: `"C:\Program Files\norca\bin\norca.exe" agent -config="C:\x y\norca.hcl"` + "\r\nnorca-end\r\n", want: [][]string{{`C:\x y\norca.hcl`}}},
		"Windows, tasks": {windows: true, out: `"C:\Program Files\norca\bin\norca.exe" executor {}` + "\r\nnorca-end\r\n"},
	} {
		conn := connector.NewFakeConnector()
		conn.Responses[map[bool]string{false: "for norca_proc in", true: "Get-CimInstance"}[tt.windows]] = tt.out
		if got, err := Agents(conn, tt.windows); err != nil || !slices.EqualFunc(got, tt.want, slices.Equal[[]string]) {
			t.Errorf("%s: %q, %v, want %q", name, got, err, tt.want)
		}
	}
	for _, out := range []string{"", "/usr/local/bin/norca agent \n"} {
		conn := connector.NewFakeConnector()
		conn.Responses["for norca_proc in"] = out
		if got, err := Agents(conn, false); err == nil {
			t.Errorf("an answer without an end: %q", got)
		}
	}
	conn := connector.NewFakeConnector()
	conn.Failures["for norca_proc in"] = errors.New("the connection broke")
	if got, err := Agents(conn, false); err == nil {
		t.Errorf("no answer: %q", got)
	}
}

// The paths of a service are those that its definition gives the agent.
func TestConfigs(t *testing.T) {
	paths := &storage.ResolvedPaths{BinDir: "/opt/norca", ConfigDir: "/srv/etc"}
	windows := &storage.ResolvedPaths{BinDir: `C:\Program Files\norca`, ConfigDir: `C:\x y`}
	for name, tt := range map[string]struct {
		m    Manager
		file string
		text string
		want []string
	}{
		"systemd":              {m: Systemd{}, file: UnitPath, text: LinuxUnit(paths, Unit{}), want: []string{"/srv/etc/norca.hcl"}},
		"OpenRC":               {m: OpenRC{}, file: InitScriptPath, text: OpenRCScript(paths, Unit{}), want: []string{"/srv/etc/norca.hcl"}},
		"Windows":              {m: Windows{}, text: WindowsImagePath(windows) + "\r\n", want: []string{`C:\x y\norca.hcl`}},
		"only in a comment":    {m: Systemd{}, file: UnitPath, text: " # norca agent -config=/a\n; norca agent -config=/b\n"},
		"two, and a comment":   {m: OpenRC{}, file: InitScriptPath, text: "# agent -config=/a\ncommand_args=\"agent -config=/b -config /c\"\n", want: []string{"/b", "/c"}},
		"no file":              {m: Systemd{}, file: "/other"},
		"no file, OpenRC":      {m: OpenRC{}, file: "/other"},
		"no answer of Windows": {m: Windows{}},
	} {
		conn := connector.NewFakeConnector()
		if tt.file != "" {
			conn.Files[tt.file] = []byte(tt.text)
		} else if tt.text != "" {
			conn.Responses["(Get-ItemProperty -LiteralPath 'HKLM:"] = tt.text
		} else {
			conn.Failures["(Get-ItemProperty -LiteralPath 'HKLM:"] = errors.New("the connection broke")
		}
		got, err := tt.m.Configs(conn)
		if fails := strings.HasPrefix(name, "no "); (err != nil) != fails || !slices.Equal(got, tt.want) {
			t.Errorf("%s: %q, %v, want %q", name, got, err, tt.want)
		}
	}
}

// The question in the shells of the nodes, over a directory that stands for /proc.
func TestAgents_InTheShell(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		proc := t.TempDir()
		for pid, p := range map[string][2]string{
			"1":    {"systemd\n", "/sbin/init\x00"},
			"20":   {"norca\n", "/srv/bin/norca\x00agent\x00-config=/srv/etc\x00"},
			"21":   {"norca\n", "/srv/bin/norca\x00executor\x00{}\x00"},
			"22":   {"norca\n", ""}, // it ended
			"30":   {"norca-other\n", "/srv/bin/norca-other\x00agent\x00"},
			"self": {"norca\n", "/x/norca\x00agent\x00"},
		} {
			if err := os.MkdirAll(filepath.Join(proc, pid), 0o750); err != nil {
				t.Fatal(err)
			}
			for i, name := range []string{"comm", "cmdline"} {
				if err := os.WriteFile(filepath.Join(proc, pid, name), []byte(p[i]), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := os.MkdirAll(filepath.Join(proc, "40"), 0o750); err != nil { // it went meanwhile
			t.Fatal(err)
		}
		out, err := shelltest.Run(t, shell, "", strings.ReplaceAll(askProcesses, "/proc/", shelltest.Path(proc)+"/"))
		if want := "/srv/bin/norca agent -config=/srv/etc \n/srv/bin/norca executor {} \n\nnorca-end\n"; err != nil || out != want {
			t.Errorf("%v, got %q, want %q", err, out, want)
		}
	})
}

// The configuration of an agent is what its command line says, whoever wrote it.
func TestLoadedCommand(t *testing.T) {
	systemd := func(line string) string {
		return "ExecStart={ path=/n/norca ; argv[]=" + line + " ; ignore_errors=no ; start_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }\n"
	}
	all := AgentCommand{Configs: []string{"/a", "/b"}, Region: "eu", DataDir: "/d", StateDir: "/s", Servers: "10.0.0.1:4647,s2", Server: true}
	for name, tt := range map[string]struct {
		init host.Init
		text string
		want AgentCommand
	}{
		"systemd":       {host.InitSystemd, systemd("/n/norca agent -config=/a -region eu -config /b --data-dir=/d -state-dir=/s -servers=10.0.0.1:4647,s2 -server -encrypt=k"), all},
		"no server":     {host.InitSystemd, systemd("/n/norca agent -config=/a -server=false -servers=x -region="), AgentCommand{Configs: []string{"/a"}, Servers: "x"}},
		"the last flag": {host.InitSystemd, systemd("/n/norca agent -config=/a -server"), AgentCommand{Configs: []string{"/a"}, Server: true}},
		"no config":     {host.InitSystemd, systemd("/n/norca agent -dev"), AgentCommand{}},
		"no service":    {host.InitSystemd, "", AgentCommand{}},
		"OpenRC": {host.InitOpenRC, "# agent -config=/x\ncommand_args=\"agent -config=/a -region=eu -config=/b -data-dir=/d -state-dir=/s -servers 10.0.0.1:4647,s2 -server\"\n",
			all},
		"Windows": {host.InitWindows, `"C:\n\norca.exe" agent -config="C:\x y\a.hcl" -data-dir="D:\a b" -region=eu` + "\r\n",
			AgentCommand{Configs: []string{`C:\x y\a.hcl`}, DataDir: `D:\a b`, Region: "eu"}},
	} {
		conn := connector.NewFakeConnector()
		conn.Responses["systemctl show --property=ExecStart -- norca.service"] = tt.text
		conn.Responses["(Get-ItemProperty -LiteralPath 'HKLM:"] = tt.text
		conn.Files[InitScriptPath] = []byte(tt.text)
		got, err := LoadedCommand(conn, tt.init)
		if (err != nil) != (tt.want.Configs == nil) || err == nil && !got.Equal(tt.want) {
			t.Errorf("%s: %+v, %v, want %+v", name, got, err, tt.want)
		}
	}
	conn := connector.NewFakeConnector()
	conn.Failures["systemctl show"] = errors.New("the connection broke")
	for _, init := range []host.Init{host.InitSystemd, host.InitOpenRC} {
		if got, err := LoadedCommand(conn, init); err == nil {
			t.Errorf("no answer: %+v", got)
		}
	}
}

func TestRunningCommands(t *testing.T) {
	conn := connector.NewFakeConnector()
	conn.Responses["for norca_proc in"] = "/n/norca agent -config=/a -region=eu \n/n/norca executor {} \n/n/norca agent -server \nnorca-end\n"
	got, err := RunningCommands(conn, false)
	if want := []AgentCommand{{Configs: []string{"/a"}, Region: "eu"}, {Server: true}}; err != nil || !slices.EqualFunc(got, want, AgentCommand.Equal) {
		t.Errorf("got %+v, %v", got, err)
	}
	conn.Responses["for norca_proc in"] = "/n/norca agent \n"
	if got, err := RunningCommands(conn, false); err == nil {
		t.Errorf("an answer without an end: %+v", got)
	}
	a := AgentCommand{Configs: []string{"/a"}, Region: "r", DataDir: "d", StateDir: "s", Servers: "v", Server: true}
	for _, b := range []AgentCommand{{}, {[]string{"/b"}, "r", "d", "s", "v", true}, {a.Configs, "x", "d", "s", "v", true}, {a.Configs, "r", "x", "s", "v", true},
		{a.Configs, "r", "d", "x", "v", true}, {a.Configs, "r", "d", "s", "x", true}, {a.Configs, "r", "d", "s", "v", false}} {
		if a.Equal(b) {
			t.Errorf("%+v is equal to %+v", a, b)
		}
	}
}
