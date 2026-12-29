// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/artifacts"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/windowsdir"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// windowsClientPlan is a plan with a Windows client that gets a file into
// each of its directories.
const windowsClientPlan = `
metadata: {name: prod, region: eu}
` + officialRelease + `
inventory:
  masters:
    - host: 10.0.0.1
      hostname: s1
  clients:
    - host: 10.0.0.9
      hostname: w1
      platform: windows
      client_settings:
        native_app_volumes: {enable_defaults: true}
        custom_host_volumes:
          - {name: pg, path: 'C:\ProgramData\norca\data\volumes\pg'}
`

// windowsClient is the Windows client of a plan on a simulated node.
func windowsClient(t *testing.T, text string) (*Runner, *target, *equivHost) {
	t.Helper()
	plan := loadPlan(t, text)
	equivArtifacts(t, plan)
	r := NewRunner(plan, nil)
	r.artifacts = artifacts.NewResolver(plan, t.TempDir())
	h := &equivHost{files: map[string][]byte{}, modes: map[string]os.FileMode{}, fresh: true, windows: true}
	r.connect = func(*config.NodeConfig) (connector.Connector, error) { return h, nil }
	return r, r.targets(plan.Inventory.Clients, false)[0], h
}

// norcaCommands are the commands for the directories of windowsClientPlan.
func norcaCommands(t *testing.T, service string) []string {
	t.Helper()
	const root = `C:\ProgramData\norca`
	cmds, err := windowsdir.NorcaCommands(windowsdir.NorcaDirs{
		Config: root + `\config`, TLS: root + `\config\tls`, Data: root + `\data`, Log: root + `\logs`, Service: service,
		Jobs: []string{`C:\norca\apps`, `C:\ProgramData\norca\data\volumes\pg`},
	})
	if err != nil {
		t.Fatal(err)
	}
	return cmds
}

// The rights come before the first file in config_dir or tls_dir, and the
// connector makes only the directories that have no rule.
func TestPrepareWindowsDirs_BeforeSecrets(t *testing.T) {
	r, tg, h := windowsClient(t, windowsClientPlan)
	if err := r.prepareNode(tg); err != nil {
		t.Fatal(err)
	}
	last := -1
	for _, cmd := range norcaCommands(t, "") {
		i := slices.Index(h.events, "$ "+strings.ReplaceAll(cmd, "\n", "\n  "))
		if i <= last {
			t.Fatalf("the command is at %d after %d: %s", i, last, cmd)
		}
		last = i
	}
	written := 0
	for i, e := range h.events {
		if strings.HasPrefix(e, `> write C:\ProgramData\norca\`) {
			written++
			if i < last {
				t.Errorf("%q comes before the rights", e)
			}
		}
		if d, ok := strings.CutPrefix(e, "> mkdir "); ok {
			d = strings.Fields(d)[0]
			if strings.HasPrefix(d, `C:\ProgramData\norca\`) && !strings.HasPrefix(d, `C:\ProgramData\norca\cni`) && !strings.HasSuffix(d, `\pg`) {
				t.Errorf("%s is made without its rights", d)
			}
		}
	}
	if written == 0 {
		t.Error("the test shows nothing: no file was written")
	}
	for _, want := range []string{`> mkdir C:\norca\apps\bin 0755`, `> mkdir C:\ProgramData\norca\cni\config 0755`} {
		if !slices.Contains(h.events, want) {
			t.Errorf("no %q", want)
		}
	}
}

// The files that the deployer uploads belong to its login. After the last one
// they go to the Administrators.
func TestPrepareNode_WindowsUploads(t *testing.T) {
	r, tg, h := windowsClient(t, windowsClientPlan)
	if err := r.prepareNode(tg); err != nil {
		t.Fatal(err)
	}
	last, owned := -1, -1
	for i, e := range h.events {
		if strings.Contains(e, `C:\ProgramData\norca\config`) && strings.HasPrefix(e, "> write ") {
			last = i
		}
		if strings.Contains(e, "\n  own_uploads 'C:\\ProgramData\\norca\\config' ") && strings.Contains(e, "\n  own_uploads 'C:\\ProgramData\\norca\\config\\tls' ") {
			owned = i
		}
	}
	if last < 0 || owned < last {
		t.Errorf("the last upload is event %d, the new owner %d: %q", last, owned, h.events)
	}
	h.fail = "\nown_uploads "
	if err := r.prepareNode(tg); err == nil || !strings.Contains(err.Error(), "directories") {
		t.Errorf("err %v", err)
	}
}

// The node says which account the service runs with.
func TestPrepareWindowsDirs_Service(t *testing.T) {
	const sid = "S-1-5-21-1-2-3-1001"
	for _, tt := range []struct {
		name, answer string
		err          error
		service      string
		want         string // in the error
	}{
		{name: "no service, or SYSTEM", answer: "service SYSTEM\r\n"},
		{name: "an account", answer: "service " + sid + "\r\n", service: sid},
		{name: "an unknown account", answer: `error the account .\norca of the service norca is not known` + "\r\n", err: errors.New("exit status 1"), want: `.\norca`},
		{name: "no answer", answer: "\r\n", want: "no answer"},
		{name: "no account", answer: "service '; evil\r\n", want: "no answer"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, tg, _ := windowsClient(t, windowsClientPlan)
			conn := connector.NewFakeConnector()
			conn.Handler = func(cmd string) (string, error, bool) {
				if strings.Contains(cmd, "\nservice_account ") {
					return tt.answer, tt.err, true
				}
				return "", nil, false
			}
			tg.conn = conn
			r := NewRunner(loadPlan(t, windowsClientPlan), nil)
			err := r.prepareWindowsDirs(tg)
			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) || len(conn.Commands) != 1 {
					t.Errorf("err %v, %d commands", err, len(conn.Commands))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if want := norcaCommands(t, tt.service); !slices.Equal(conn.Commands[1:], want) {
				t.Errorf("commands %q", conn.Commands[1:])
			}
		})
	}
}

// Other rights are a change, but need no restart of the agent.
func TestPrepareWindowsDirs_NoRestart(t *testing.T) {
	for output, wrote := range map[string]bool{
		"": false,
		"changed C:\\ProgramData\\norca\\config\r\nwarn X loses its access to C:\\ProgramData\\norca\\logs\r\n": true,
	} {
		r, tg, h := windowsClient(t, windowsClientPlan)
		tg.conn, h.norcaDirs = h, output
		if err := r.prepareWindowsDirs(tg); err != nil {
			t.Fatal(err)
		}
		if tg.changed || tg.wrote != wrote {
			t.Errorf("output %q: restart %v, wrote %v", output, tg.changed, tg.wrote)
		}
	}
}

// The error says what helps, and nothing is written after it.
func TestPrepareWindowsDirs_Refused(t *testing.T) {
	for answer, help := range map[string]string{
		`C:\ProgramData\norca\data\plugins\x.exe belongs to W1\bob`:      "takeown /a /f <path>",
		`C:\ProgramData\norca\config\norca.hcl can be changed by W1\bob`: "compare them with their source, or replace them: data_dir\\plugins, bin_dir and the configuration. Then take the right away: icacls",
		`C:\ProgramData\norca\data is no directory`:                      "no link",
	} {
		r, tg, h := windowsClient(t, windowsClientPlan)
		h.norcaDirs, h.norcaDirsErr = "error "+answer+"\r\n", errors.New("exit status 1")
		err := r.prepareNode(tg)
		if err == nil || !strings.Contains(err.Error(), answer) || !strings.Contains(err.Error(), help) {
			t.Errorf("err %v, want %q", err, help)
		}
		if len(h.files) != 0 {
			t.Errorf("files %v", h.files)
		}
	}
}

// A Linux node is prepared as before: the directories with their modes.
func TestPrepareWindowsDirs_Linux(t *testing.T) {
	plan := loadPlan(t, windowsClientPlan)
	plan.Inventory.Clients[0].Platform = "linux"
	plan.Inventory.Clients[0].ClientSettings.CustomHostVolumes[0].Path = "/srv/pg"
	equivArtifacts(t, plan)
	r := NewRunner(plan, nil)
	r.artifacts = artifacts.NewResolver(plan, t.TempDir())
	h := &equivHost{files: map[string][]byte{}, modes: map[string]os.FileMode{}, fresh: true, probe: debianProbe}
	r.connect = func(*config.NodeConfig) (connector.Connector, error) { return h, nil }
	if err := r.prepareNode(r.targets(plan.Inventory.Clients, false)[0]); err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, e := range h.events {
		if d, ok := strings.CutPrefix(e, "> mkdir "); ok {
			dirs = append(dirs, d)
		}
		if strings.Contains(e, "SetAccessControl") || strings.Contains(e, "Win32_Service") {
			t.Errorf("a command of Windows: %s", e)
		}
	}
	want := []string{
		"/usr/local/bin 0755", "/etc/norca.d 0750", "/var/lib/norca 0750", "/var/log/norca 0750", "/etc/norca.d/tls 0700",
		"/opt/cni/bin 0755", "/opt/cni/config 0755", "/opt/norca/apps/bin 0755", "/opt/norca/apps/work 0770",
		"/opt/norca/apps/config 0750", "/opt/norca/apps/data 0750", "/srv/pg 0000",
	}
	if i := slices.Index(dirs, want[0]); i < 0 || len(dirs) < i+len(want) || !slices.Equal(dirs[i:i+len(want)], want) {
		t.Errorf("directories %q, want %q", dirs, want)
	}
}
