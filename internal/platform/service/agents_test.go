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
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
)

func TestAgents(t *testing.T) {
	const at = "a running agent with the configuration "
	for name, tt := range map[string]struct {
		windows bool
		out     string
		want    []string
	}{
		"none":           {out: "norca-end\n"},
		"one":            {out: "/usr/local/bin/norca agent -config=/etc/norca.d \nnorca-end\n", want: []string{at + "/etc/norca.d"}},
		"by its name":    {out: "norca agent -dev \nnorca-end\n", want: []string{"a running agent"}},
		"no arguments":   {out: "/opt/norca agent \nnorca-end\n", want: []string{"a running agent"}},
		"two files":      {out: "/a/norca agent -config /a/x -encrypt=k -config=/a/y \nnorca-end\n", want: []string{at + "/a/x, /a/y"}},
		"tasks":          {out: "/a/norca executor {} \n/a/norca logmon \n\n/a/norca agent-info \nnorca-end\n"},
		"two agents":     {out: "/a/norca agent -config=/a \n/a/norca logmon \n/b/norca agent -config=/b \nnorca-end\n", want: []string{at + "/a", at + "/b"}},
		"on Windows":     {windows: true, out: `"C:\Program Files\norca\bin\norca.exe" agent -config="C:\x y\norca.hcl"` + "\r\nnorca-end\r\n", want: []string{at + `C:\x y\norca.hcl`}},
		"Windows, tasks": {windows: true, out: `"C:\Program Files\norca\bin\norca.exe" executor {}` + "\r\nnorca-end\r\n"},
	} {
		conn := connector.NewFakeConnector()
		conn.Responses[map[bool]string{false: "for norca_proc in", true: "Get-CimInstance"}[tt.windows]] = tt.out
		if got, err := Agents(conn, tt.windows); err != nil || !slices.Equal(got, tt.want) {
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
