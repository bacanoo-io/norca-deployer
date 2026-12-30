// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// libvirtPlan is a valid plan with one master, two Linux clients and one
// Windows client, without a libvirt block.
func libvirtPlan() *DeploymentPlan {
	p := &DeploymentPlan{
		Inventory: InventoryConfig{
			Masters: []NodeConfig{{Host: "10.0.0.1", Hostname: "m-01"}},
			Clients: []NodeConfig{
				{Host: "10.0.0.11", Hostname: "vm-01"},
				{Host: "10.0.0.12", Hostname: "vm-02"},
				{Host: "10.0.0.20", Hostname: "win-01", Platform: "windows"},
			},
		},
	}
	p.SetDefaults()
	return p
}

// libvirtNodeNames returns the keys of the nodes the block selects.
func libvirtNodeNames(p *DeploymentPlan) []string {
	var res []string
	for _, n := range p.LibvirtNodes() {
		res = append(res, NodeKey(n.Node))
	}
	return res
}

func TestLibvirtDefaults(t *testing.T) {
	p := libvirtPlan()
	p.Libvirt = &LibvirtConfig{}
	if err := p.Validate(); err != nil {
		t.Fatalf("an empty libvirt block rejected: %v", err)
	}
	if got, want := libvirtNodeNames(p), []string{"vm-01", "vm-02"}; !slices.Equal(got, want) {
		t.Errorf("selected %v, want only the Linux clients %v", got, want)
	}
	c := p.Libvirt
	if !c.DaemonOn() {
		t.Error("DaemonOn() = false, want true")
	}
	if !c.GuestsOff() {
		t.Error("GuestsOff() = false, want true")
	}
	if c.MigrationOn() {
		t.Error("MigrationOn() = true without a migration block")
	}
	if lo, hi := c.MigrationPorts(); lo != 49152 || hi != 49215 {
		t.Errorf("MigrationPorts() = %d, %d, want 49152, 49215", lo, hi)
	}
	if DefaultLibvirtMigrationPortMin != 49152 || DefaultLibvirtMigrationPortMax != 49215 || LibvirtTLSPort != 16514 {
		t.Error("the port constants changed")
	}

	c = &LibvirtConfig{Daemon: new(false), DisableGuestsService: new(false),
		Migration: &LibvirtMigration{Enabled: true, PortMin: 50000, PortMax: 50010}}
	if c.DaemonOn() || c.GuestsOff() || !c.MigrationOn() {
		t.Errorf("explicit values ignored: daemon %v, guests off %v, migration %v", c.DaemonOn(), c.GuestsOff(), c.MigrationOn())
	}
	if lo, hi := c.MigrationPorts(); lo != 50000 || hi != 50010 {
		t.Errorf("MigrationPorts() = %d, %d, want 50000, 50010", lo, hi)
	}
	var nilConfig *LibvirtConfig
	if nilConfig.MigrationOn() {
		t.Error("MigrationOn() of no block is true")
	}
}

func TestLibvirtSelection(t *testing.T) {
	tests := []struct {
		name   string
		block  *LibvirtConfig
		mutate func(p *DeploymentPlan)
		want   []string
	}{
		{name: "no block", block: nil, want: nil},
		{name: "master role", block: &LibvirtConfig{Roles: []string{"master"}}, want: []string{"m-01"}},
		{name: "both roles", block: &LibvirtConfig{Roles: []string{"master", "client"}},
			mutate: func(p *DeploymentPlan) { p.Inventory.Masters[0].ClientSettings = &ClientSettings{} },
			want:   []string{"m-01", "vm-01", "vm-02"}},
		{name: "hostname", block: &LibvirtConfig{Hosts: []string{"vm-01"}}, want: []string{"vm-01"}},
		{name: "host address", block: &LibvirtConfig{Hosts: []string{"10.0.0.12"}}, want: []string{"vm-02"}},
		{name: "master running a client", block: &LibvirtConfig{Roles: []string{"client"}},
			mutate: func(p *DeploymentPlan) { p.Inventory.Masters[0].ClientSettings = &ClientSettings{} },
			want:   []string{"m-01", "vm-01", "vm-02"}},
		{name: "master without a client", block: &LibvirtConfig{Roles: []string{"client"}}, want: []string{"vm-01", "vm-02"}},
		{name: "windows client in roles", block: &LibvirtConfig{Roles: []string{"client"}, Hosts: []string{"win-01", "vm-02"}},
			want: []string{"vm-02"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := libvirtPlan()
			if tt.mutate != nil {
				tt.mutate(p)
			}
			p.Libvirt = tt.block
			got := libvirtNodeNames(p)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("selected %v, want %v", got, tt.want)
			}
			for _, n := range p.LibvirtNodes() {
				isMaster := n.Node == &p.Inventory.Masters[0]
				if n.IsMaster != isMaster {
					t.Errorf("%s: IsMaster = %v, want %v", NodeKey(n.Node), n.IsMaster, isMaster)
				}
			}
		})
	}

	p := libvirtPlan()
	p.Libvirt = &LibvirtConfig{}
	if p.LibvirtSelects(&p.Inventory.Clients[2], false) {
		t.Error("a Windows client is selected")
	}
	if p.LibvirtSelects(&p.Inventory.Masters[0], true) {
		t.Error("a master without client_settings is selected by the default roles")
	}
}

func TestValidateLibvirt(t *testing.T) {
	enabled := func(m LibvirtMigration) *LibvirtConfig {
		m.Enabled = true
		return &LibvirtConfig{Migration: &m}
	}
	tests := []struct {
		name   string
		block  *LibvirtConfig
		mutate func(p *DeploymentPlan)
		err    string
	}{
		{name: "unknown host", block: &LibvirtConfig{Hosts: []string{"nope"}},
			err: "libvirt.hosts: nope is not a host or hostname of the inventory"},
		{name: "unknown role", block: &LibvirtConfig{Roles: []string{"worker"}},
			err: "libvirt.roles: worker must be master or client"},
		{name: "windows host", block: &LibvirtConfig{Hosts: []string{"win-01"}}, err: "is a Windows node"},
		{name: "rbd without daemon", block: &LibvirtConfig{RBD: true, Daemon: new(false)},
			err: "libvirt.rbd needs libvirt.daemon"},
		{name: "migration without daemon", block: func() *LibvirtConfig { c := enabled(LibvirtMigration{}); c.Daemon = new(false); return c }(),
			err: "libvirt.migration needs libvirt.daemon"},
		{name: "crb without development", block: &LibvirtConfig{EnableCRB: true},
			err: "libvirt.enable_crb needs libvirt.development"},
		{name: "port_min low", block: enabled(LibvirtMigration{PortMin: 1000}), err: "between 1024 and 65535"},
		{name: "port_max high", block: enabled(LibvirtMigration{PortMin: 60000, PortMax: 70000}), err: "between 1024 and 65535"},
		{name: "ports inverted", block: enabled(LibvirtMigration{PortMin: 50000, PortMax: 49999}),
			err: "port_min must not be above port_max"},
		{name: "dynamic ports", block: enabled(LibvirtMigration{PortMin: 20000}),
			err: "overlaps the dynamic ports 20000-32000"},
		{name: "rpc port", block: enabled(LibvirtMigration{PortMin: 4600, PortMax: 4700}), err: "overlaps the Norca port"},
		{name: "bus leafnode port", block: enabled(LibvirtMigration{PortMin: 50000, PortMax: 50100}),
			mutate: func(p *DeploymentPlan) {
				p.Bus = &BusConfig{LeafNodes: true}
				p.Network.Ports.BusLeafNode = 50050
			},
			err: "overlaps the Norca port 50050 (network.ports.bus_leafnode)"},
		{name: "default bus leafnode port", block: enabled(LibvirtMigration{PortMin: 4652, PortMax: 4660}),
			mutate: func(p *DeploymentPlan) { p.Bus = &BusConfig{LeafNodes: true} },
			err:    "overlaps the Norca port 4652 (network.ports.bus_leafnode)"},
		{name: "bad cidr", block: enabled(LibvirtMigration{CIDRs: []string{"x"}}), err: "not a CIDR or address"},
		{name: "bad interface", block: enabled(LibvirtMigration{Interface: "a b"}), err: "not an interface name"},
		{name: "long interface", block: enabled(LibvirtMigration{Interface: "abcdefghijklmnop"}), err: "not an interface name"},
		{name: "cert without key", block: enabled(LibvirtMigration{CACertPath: "ca.pem"}),
			err: "ca_cert_path and ca_key_path go together"},
		{name: "key without cert", block: enabled(LibvirtMigration{CAKeyPath: "ca-key.pem"}),
			err: "ca_cert_path and ca_key_path go together"},
		{name: "text of the cert", block: enabled(LibvirtMigration{CACertPath: testKeyText, CAKeyPath: "ca-key.pem"}),
			err: "libvirt.migration.ca_cert_path takes the path of a file, not its content"},
		{name: "text of the key", block: enabled(LibvirtMigration{CACertPath: "ca.pem", CAKeyPath: testKeyText}),
			err: "libvirt.migration.ca_key_path takes the path of a file, not its content"},
		{name: "glob in the plan name", block: enabled(LibvirtMigration{}),
			mutate: func(p *DeploymentPlan) { p.Metadata.Name = "*" }, err: "metadata.name"},
		{name: "DN separator in the plan name", block: enabled(LibvirtMigration{}),
			mutate: func(p *DeploymentPlan) { p.Metadata.Name = "prod,O=x" }, err: "metadata.name"},
		{name: "trailing space in the plan name", block: enabled(LibvirtMigration{}),
			mutate: func(p *DeploymentPlan) { p.Metadata.Name = "prod " }, err: "metadata.name"},
		{name: "plan name of 65 characters", block: enabled(LibvirtMigration{}),
			mutate: func(p *DeploymentPlan) { p.Metadata.Name = strings.Repeat("a", 65) }, err: "metadata.name"},
		{name: "settings on an unselected node", block: &LibvirtConfig{Hosts: []string{"vm-01"}},
			mutate: func(p *DeploymentPlan) {
				p.Inventory.Clients[1].Libvirt = &NodeLibvirt{MigrationInterface: "ens6"}
			},
			err: "has libvirt settings but libvirt does not select it"},
		{name: "settings without a block", block: nil,
			mutate: func(p *DeploymentPlan) {
				p.Inventory.Clients[0].Libvirt = &NodeLibvirt{MigrationInterface: "ens6"}
			},
			err: "has libvirt settings but libvirt does not select it"},
		{name: "both overrides", block: &LibvirtConfig{},
			mutate: func(p *DeploymentPlan) {
				p.Inventory.Clients[0].Libvirt = &NodeLibvirt{MigrationInterface: "ens6", MigrationAddress: "10.30.0.1"}
			},
			err: "migration_interface or migration_address, not both"},
		{name: "bad override address", block: &LibvirtConfig{},
			mutate: func(p *DeploymentPlan) { p.Inventory.Clients[0].Libvirt = &NodeLibvirt{MigrationAddress: "x"} },
			err:    "not an IP address"},
		{name: "bad override interface", block: &LibvirtConfig{},
			mutate: func(p *DeploymentPlan) { p.Inventory.Clients[0].Libvirt = &NodeLibvirt{MigrationInterface: "a b"} },
			err:    "not an interface name"},
		{name: "same override address", block: &LibvirtConfig{},
			mutate: func(p *DeploymentPlan) {
				p.Inventory.Clients[0].Libvirt = &NodeLibvirt{MigrationAddress: "10.30.0.1"}
				p.Inventory.Clients[1].Libvirt = &NodeLibvirt{MigrationAddress: "10.30.0.1"}
			},
			err: "the same migration address"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := libvirtPlan()
			p.Libvirt = tt.block
			if tt.mutate != nil {
				tt.mutate(p)
			}
			err := p.Validate()
			if err == nil || !strings.Contains(err.Error(), tt.err) {
				t.Fatalf("got %v, want an error containing %q", err, tt.err)
			}
		})
	}

	t.Run("valid", func(t *testing.T) {
		p := libvirtPlan()
		p.Libvirt = &LibvirtConfig{
			Hosts: []string{"vm-01", "10.0.0.12"}, RBD: true, Development: true, EnableCRB: true,
			Migration: &LibvirtMigration{Enabled: true, Interface: "ens5", PortMin: 50000, PortMax: 50063,
				CIDRs: []string{"10.30.0.0/24", "10.40.0.1"}, CACertPath: "ca.pem", CAKeyPath: "ca-key.pem"},
		}
		p.Inventory.Clients[0].Libvirt = &NodeLibvirt{MigrationAddress: "10.30.0.1"}
		p.Inventory.Clients[1].Libvirt = &NodeLibvirt{MigrationInterface: "ens6"}
		if err := p.Validate(); err != nil {
			t.Fatalf("valid libvirt block rejected: %v", err)
		}
	})

	// Migration turned off takes no ports: its range is not checked
	// against the others (doc/errors.md 3.9).
	t.Run("migration off", func(t *testing.T) {
		p := libvirtPlan()
		p.Libvirt = &LibvirtConfig{Migration: &LibvirtMigration{PortMin: 20000, PortMax: 20100}}
		if err := p.Validate(); err != nil {
			t.Fatalf("refused: %v", err)
		}
	})

	// The leaf node port is free for migration while bus.leafnodes is off:
	// no listener uses it.
	t.Run("bus leafnode port without leafnodes", func(t *testing.T) {
		p := libvirtPlan()
		p.Libvirt = enabled(LibvirtMigration{PortMin: 50000, PortMax: 50100})
		p.Network.Ports.BusLeafNode = 50050
		if err := p.Validate(); err != nil {
			t.Fatalf("rejected: %v", err)
		}
	})

	t.Run("plan names of the VM hosts' O", func(t *testing.T) {
		for _, name := range []string{"prod", "my prod.eu_1-a", strings.Repeat("a", 64)} {
			p := libvirtPlan()
			p.Metadata.Name = name
			p.Libvirt = enabled(LibvirtMigration{})
			if err := p.Validate(); err != nil {
				t.Errorf("name %q rejected: %v", name, err)
			}
		}
		// Without migration the name is no DN.
		p := libvirtPlan()
		p.Metadata.Name = "*"
		p.Libvirt = &LibvirtConfig{Migration: &LibvirtMigration{}}
		if err := p.Validate(); err != nil && strings.Contains(err.Error(), "metadata.name") {
			t.Errorf("name checked without migration: %v", err)
		}
	})

	t.Run("all errors are reported", func(t *testing.T) {
		p := libvirtPlan()
		p.Libvirt = &LibvirtConfig{Roles: []string{"worker"}, Hosts: []string{"nope"}, EnableCRB: true}
		err := p.Validate()
		for _, want := range []string{"libvirt.roles", "libvirt.hosts", "libvirt.enable_crb"} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("got %v, want it to report %q", err, want)
			}
		}
	})
}

func TestLibvirtWarnings(t *testing.T) {
	has := func(p *DeploymentPlan, fragment string) bool {
		for _, w := range p.Warnings() {
			if strings.Contains(w, fragment) {
				return true
			}
		}
		return false
	}
	migrating := func() *DeploymentPlan {
		p := libvirtPlan()
		p.Tuning.ApplyFirewallRules = true
		p.Tuning.Firewall = &FirewallConfig{DefaultDeny: true}
		p.Libvirt = &LibvirtConfig{Migration: &LibvirtMigration{Enabled: true}}
		return p
	}

	p := migrating()
	if w := p.Warnings(); len(w) != 0 {
		t.Errorf("a complete migration plan warns: %v", w)
	}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		mutate   func(p *DeploymentPlan)
		fragment string
	}{
		{"no node", func(p *DeploymentPlan) { p.Libvirt.Hosts = []string{"win-01"} }, "libvirt selects no node"},
		{"one node", func(p *DeploymentPlan) { p.Libvirt.Hosts = []string{"vm-01"} }, "migration needs two VM hosts"},
		{"no firewall rules", func(p *DeploymentPlan) {
			p.Tuning.ApplyFirewallRules = false
			p.Tuning.Firewall = nil
		}, "open 16514/tcp and 49152-49215/tcp between the VM hosts yourself"},
		{"custom ports in the firewall warning", func(p *DeploymentPlan) {
			p.Tuning.ApplyFirewallRules = false
			p.Tuning.Firewall = nil
			p.Libvirt.Migration.PortMin, p.Libvirt.Migration.PortMax = 50000, 50010
		}, "open 16514/tcp and 50000-50010/tcp between the VM hosts yourself"},
		{"no default deny", func(p *DeploymentPlan) { p.Tuning.Firewall = nil }, "nothing denies other sources"},
		{"development without dnf", func(p *DeploymentPlan) { p.Libvirt.Development = true },
			"libvirt-devel needs the CRB repository"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := migrating()
			tt.mutate(p)
			if !has(p, tt.fragment) {
				t.Errorf("warnings %q lack %q", p.Warnings(), tt.fragment)
			}
		})
	}

	t.Run("quiet cases", func(t *testing.T) {
		p := migrating()
		p.Libvirt.Development = true
		p.Libvirt.EnableCRB = true
		if has(p, "CRB") {
			t.Error("enable_crb still warns of the CRB repository")
		}
		p = migrating()
		p.Libvirt.Development = true
		p.HostPackages = &HostPackages{Dnf: &DnfPackages{}}
		if has(p, "CRB") {
			t.Error("a dnf block still warns of the CRB repository")
		}
		p = migrating()
		p.Libvirt = nil
		if len(p.Warnings()) != 0 {
			t.Errorf("no libvirt block warns: %v", p.Warnings())
		}
	})
}

func TestLibvirtUnknownKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.yaml")
	doc := "inventory:\n  masters:\n    - host: 10.0.0.1\nlibvirt:\n  daemons: true\n"
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadFromFile(path)
	if err == nil || !strings.Contains(err.Error(), `libvirt (line 5): unknown key "daemons"`) {
		t.Fatalf("got %v, want the unknown key daemons with line 5", err)
	}

	doc = "inventory:\n  masters:\n    - host: 10.0.0.1\n      libvirt:\n        migration_nic: ens6\n"
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = LoadFromFile(path)
	if err == nil || !strings.Contains(err.Error(), `unknown key "migration_nic"`) {
		t.Fatalf("got %v, want the unknown key migration_nic", err)
	}
}

// An empty libvirt key (its keys commented out) is no block: its presence
// turns libvirt on, but YAML reads it as null, which is "no libvirt" and on
// a host set up before starts a removal. It is refused (doc/errors.md
// 3.9f); libvirt: {} is the block with its defaults.
func TestLibvirtEmptyKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.yaml")
	for doc, want := range map[string]string{
		"inventory:\n  masters:\n    - host: 10.0.0.1\nlibvirt:\n":                   "libvirt (line 4): empty",
		"inventory:\n  masters:\n    - host: 10.0.0.1\nlibvirt:\n#  migration: {}\n": "libvirt (line 4): empty",
		"inventory:\n  masters:\n    - host: 10.0.0.1\nlibvirt: null\n":              "libvirt (line 4): empty",
		"inventory:\n  masters:\n    - host: 10.0.0.1\nlibvirt: {}\n":                "",
	} {
		if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		p, err := LoadFromFile(path)
		switch {
		case want == "" && (err != nil || p.Libvirt == nil):
			t.Errorf("%q: %v, libvirt %v", doc, err, p)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%q: got %v, want %q", doc, err, want)
		}
	}
}
