// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

func TestRecordImported(t *testing.T) {
	inst := &Installed{Region: "eu", Nodes: map[string]*InstalledNode{}}
	facts := &host.Facts{Platform: "linux", OSID: "debian"}
	inst.RecordImported(&config.NodeConfig{Host: "10.0.0.1", Hostname: "s1"}, config.RoleMaster, "v0.2.0", facts, "s-1", "c-1")
	e := inst.Nodes["s1"]
	if e == nil || !e.Installed() || e.Role != config.RoleMaster || e.Release != "v0.2.0" || e.Facts != facts || e.ServerID != "s-1" || e.ClientID != "c-1" || e.InstalledAt.IsZero() {
		t.Errorf("%+v", e)
	}
}

func TestInstalledRoundTripEncrypted(t *testing.T) {
	_, key, err := crypto.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	vault, err := crypto.NewVault(key)
	if err != nil {
		t.Fatal(err)
	}
	s := &Store{Dir: t.TempDir(), vault: vault}

	inst, err := s.LoadInstalled("eu")
	if err != nil || len(inst.Nodes) != 0 {
		t.Fatalf("new list: %v %v", inst, err)
	}
	node := config.NodeConfig{Host: "10.0.0.5", Hostname: "w5", Connection: config.ConnectionConfig{SSHUser: "root", SSHPassword: "secret"}}
	facts := &host.Facts{Platform: "linux", OSID: "debian", OSVersion: "12", Family: host.FamilyDebian, Arch: "amd64",
		Init: host.InitSystemd, PackageManager: "apt", Escalation: host.EscalationNone}
	inst.Record(&node, config.RoleClient, "v0.2.0", facts)
	first := inst.Nodes["w5"].InstalledAt
	if err := s.SaveInstalled(inst); err != nil {
		t.Fatal(err)
	}

	raw, _ := os.ReadFile(s.Path("nodes-eu.json"))
	if strings.Contains(string(raw), "secret") || !strings.HasPrefix(string(raw), crypto.EncryptedPrefix) {
		t.Fatalf("the list must be encrypted with a master key: %s", raw)
	}

	again, err := s.LoadInstalled("eu")
	if err != nil {
		t.Fatal(err)
	}
	if f := again.Nodes["w5"].Facts; f == nil || f.String() != facts.String() {
		t.Fatalf("facts after reload: %+v", f)
	}
	// An apply that did not probe the node keeps the facts it had.
	again.Record(&node, config.RoleClient, "v0.3.0", nil)
	e := again.Nodes["w5"]
	if e.Role != "client" || e.Release != "v0.3.0" || !e.InstalledAt.Equal(first) || e.Node.Connection.SSHPassword != "secret" || e.Facts == nil {
		t.Fatalf("entry after reload: %+v", e)
	}
	if keys := again.KeysOf(entryOf("", "10.0.0.5")); !slices.Equal(keys, []string{"w5"}) {
		t.Fatalf("by the host: %q", keys)
	}
	if other, _ := s.LoadInstalled("us"); len(other.Nodes) != 0 {
		t.Fatal("regions must not share the list")
	}
}

// A node is in the list from the first change of Norca on it (installing)
// until it is decommissioned; a healthy agent makes it installed. An entry
// that is installed already stays so while a new release is written.
func TestInstalledStates(t *testing.T) {
	s := &Store{Dir: t.TempDir()}
	inst, err := s.LoadInstalled("eu")
	if err != nil {
		t.Fatal(err)
	}
	node := config.NodeConfig{Host: "10.0.0.5", Hostname: "w5"}
	if !inst.RecordInstalling(&node, config.RoleClient, "v0.2.0", nil) {
		t.Fatal("a new node was not recorded")
	}
	if e := inst.Nodes["w5"]; e.State != StateInstalling || e.Release != "v0.2.0" || e.Installed() {
		t.Fatalf("new node: %+v", e)
	}
	if inst.RecordInstalling(&node, config.RoleClient, "v0.2.0", nil) {
		t.Fatal("a node in the list was recorded again")
	}
	inst.Record(&node, config.RoleClient, "v0.2.0", nil)
	if e := inst.Nodes["w5"]; e.State != StateInstalled || !e.Installed() {
		t.Fatalf("healthy node: %+v", e)
	}
	if inst.RecordInstalling(&node, config.RoleClient, "v0.3.0", nil) {
		t.Fatal("an installed node went back to installing")
	}
	if e := inst.Nodes["w5"]; e.State != StateInstalled || e.Release != "v0.2.0" {
		t.Fatalf("installed node after a new release was written: %+v", e)
	}
	if err := s.SaveInstalled(inst); err != nil {
		t.Fatal(err)
	}
	again, err := s.LoadInstalled("eu")
	if err != nil {
		t.Fatal(err)
	}
	if e := again.Nodes["w5"]; e.State != StateInstalled {
		t.Fatalf("after reload: %+v", e)
	}
}

func entryOf(hostname, host string) *config.NodeConfig {
	return &config.NodeConfig{Hostname: hostname, Host: host}
}

// A node that was decommissioned leaves the list of the installed nodes and is remembered in one
// write, with what a later apply has to know of it.
func TestRemovedRoundTrip(t *testing.T) {
	_, key, err := crypto.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	vault, err := crypto.NewVault(key)
	if err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]*Store{"plain": {}, "encrypted": {vault: vault}} {
		t.Run(name, func(t *testing.T) {
			s.Dir = t.TempDir()
			inst, err := s.LoadInstalled("eu")
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range []string{"w4", "w5"} {
				inst.Record(entryOf(n, "10.0.0."+n[1:]), config.RoleClient, "v0.2.0", nil)
			}
			before := time.Now()
			inst.RecordRemoved(&inst.Nodes["w5"].Node, config.RoleClient, []string{"/var/lib/norca", "/var/log/norca"})
			inst.RecordRemoved(entryOf("s9", ""), "", nil)
			if err := s.SaveInstalled(inst); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(s.Path("nodes-eu.json"))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.HasPrefix(string(raw), crypto.EncryptedPrefix); got != (name == "encrypted") {
				t.Errorf("the file:\n%s", raw)
			}

			again, err := s.LoadInstalled("eu")
			if err != nil {
				t.Fatal(err)
			}
			if got := again.Keys(); !slices.Equal(got, []string{"w4"}) {
				t.Errorf("installed: %q", got)
			}
			w5 := again.RemovedAs(entryOf("w5", ""))
			if w5 == nil || w5.Name != "w5" || w5.Host != "10.0.0.5" || w5.Role != config.RoleClient || w5.RemovedAt.Before(before.Truncate(time.Second)) ||
				!slices.Equal(w5.DataLeft, []string{"/var/lib/norca", "/var/log/norca"}) {
				t.Errorf("w5: %+v", w5)
			}
			if s9 := again.RemovedAs(entryOf("s9", "")); s9 == nil || s9.Role != "" || s9.DataLeft != nil {
				t.Errorf("s9: %+v", s9)
			}
		})
	}
}

// The name says which node an entry is about, as the cluster knows the nodes by it. The address
// counts only for an entry without a name: another machine can have it by now.
func TestRemovedAs(t *testing.T) {
	inst := &Installed{Nodes: map[string]*InstalledNode{}}
	inst.RecordRemoved(entryOf("w5", "10.0.0.5"), config.RoleClient, nil)
	inst.RecordRemoved(entryOf("w6", ""), config.RoleClient, nil)
	inst.RecordRemoved(entryOf("w1", "10.0.0.8"), config.RoleClient, nil)
	inst.RecordRemoved(entryOf("w2", "10.0.0.8"), config.RoleClient, nil)
	for _, tt := range []struct{ hostname, host, want string }{
		{"w5", "", "w5"},
		{"w5", "10.0.0.5", "w5"},
		{"w5", "10.0.0.9", "w5"},
		{"", "10.0.0.5", "w5"},
		{"", "w5", "w5"}, // the list of installed nodes finds it so too
		{"w7", "10.0.0.5", ""},
		{"10.0.0.5", "", ""},
		{"", "10.0.0.9", ""},
		{"w6", "", "w6"},
		{"", "10.0.0.8", "w2"},
		{"", "", ""},
	} {
		got := ""
		if n := inst.RemovedAs(entryOf(tt.hostname, tt.host)); n != nil {
			got = n.Name
		}
		if got != tt.want {
			t.Errorf("hostname %q, host %q: got %q, want %q", tt.hostname, tt.host, got, tt.want)
		}
	}
}

// The name decides here too: the address of an entry with a name can be that of another node by now.
func TestKeysOf(t *testing.T) {
	inst := &Installed{Nodes: map[string]*InstalledNode{}}
	for _, n := range []*config.NodeConfig{entryOf("w5", "10.0.0.5"), entryOf("w6", "fd00::6"), entryOf("w7", "10.0.0.8"), entryOf("w8", "10.0.0.8"), entryOf("w9", "w9.example")} {
		inst.Record(n, config.RoleClient, "v0.3.0", nil)
	}
	for _, tt := range []struct{ hostname, host, want string }{
		{"w5", "", "w5"},
		{"w5", "10.0.0.6", "w5"},
		{"w5", "fd00::6", "w5"},
		{"old", "10.0.0.5", ""},
		{"10.0.0.5", "", ""},
		{"", "10.0.0.5", "w5"},
		{"", "w5", "w5"},
		{"", "FD00:0::6", "w6"},
		{"", "W9.example", "w9"},
		{"", "10.0.0.8", "w7 w8"},
		{"", "10.0.0.7", ""},
		{"", "", ""},
	} {
		if got := strings.Join(inst.KeysOf(entryOf(tt.hostname, tt.host)), " "); got != tt.want {
			t.Errorf("hostname %q, host %q: got %q, want %q", tt.hostname, tt.host, got, tt.want)
		}
	}
}

// A node has one record, which is about its last removal, and none when it is installed again.
func TestRemovedNodeComesBack(t *testing.T) {
	for name, install := range map[string]func(*Installed){
		"begun": func(inst *Installed) {
			inst.RecordInstalling(entryOf("w5", "10.0.0.9"), config.RoleClient, "v0.3.0", nil)
		},
		"healthy": func(inst *Installed) { inst.Record(entryOf("w5", "10.0.0.9"), config.RoleClient, "v0.3.0", nil) },
	} {
		inst := &Installed{Nodes: map[string]*InstalledNode{}}
		inst.RecordRemoved(entryOf("w5", "10.0.0.5"), config.RoleClient, []string{"/var/lib/norca"})
		inst.RecordRemoved(entryOf("w6", "10.0.0.6"), config.RoleClient, nil)
		install(inst)
		if inst.RemovedAs(entryOf("w5", "")) != nil || inst.RemovedAs(entryOf("w6", "")) == nil {
			t.Errorf("%s: %+v", name, inst.Removed)
		}
		inst.RecordRemoved(entryOf("w5", "10.0.0.9"), config.RoleClient, nil)
		inst.RecordRemoved(entryOf("w5", "10.0.0.9"), config.RoleClient, nil)
		if w5 := inst.RemovedAs(entryOf("w5", "")); len(inst.Removed) != 2 || w5 == nil || w5.Host != "10.0.0.9" || w5.DataLeft != nil {
			t.Errorf("%s, removed again: %+v", name, inst.Removed)
		}
	}
}

// Only what an entry of the plan still names is of use.
func TestKeepRemoved(t *testing.T) {
	inst := &Installed{Nodes: map[string]*InstalledNode{}}
	for _, n := range []string{"w5", "w6", "w7", "w8"} {
		inst.RecordRemoved(entryOf(n, "10.0.0."+n[1:]), config.RoleClient, nil)
	}
	entries := []config.DecommissionNode{{Hostname: "w5"}, {Host: "10.0.0.6"}, {Hostname: "w9", Host: "10.0.0.7"}}
	if !inst.KeepRemoved(entries) {
		t.Error("nothing went")
	}
	var names []string
	for _, n := range inst.Removed {
		names = append(names, n.Name)
	}
	if !slices.Equal(names, []string{"w5", "w6"}) {
		t.Errorf("left: %q", names)
	}
	if inst.KeepRemoved(entries) {
		t.Error("the list changed again")
	}
}

// The file of an older deployer has no such list, and one without removed nodes does not get it.
func TestInstalledWithoutRemoved(t *testing.T) {
	s := &Store{Dir: t.TempDir()}
	if err := os.WriteFile(s.Path("nodes-eu.json"), []byte(`{"region": "eu", "nodes": {"w5": {"role": "client"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	inst, err := s.LoadInstalled("eu")
	if err != nil {
		t.Fatal(err)
	}
	if inst.RemovedAs(entryOf("w6", "")) != nil || inst.KeepRemoved(nil) || inst.Nodes["w5"] == nil {
		t.Errorf("got %+v", inst)
	}
	if err := s.SaveInstalled(inst); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(s.Path("nodes-eu.json")); err != nil || strings.Contains(string(raw), "removed") {
		t.Errorf("%v, the file:\n%s", err, raw)
	}
}
