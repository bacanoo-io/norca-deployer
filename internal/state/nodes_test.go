// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"os"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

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
	if key, found := again.Lookup("10.0.0.5"); key != "w5" || found == nil {
		t.Fatal("lookup by host failed")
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
