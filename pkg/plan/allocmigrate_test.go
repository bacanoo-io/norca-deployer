// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"strings"
	"testing"
)

func TestAllocMigratePortDefault(t *testing.T) {
	if got := (PortsConfig{}).AllocMigratePort(); got != 4651 {
		t.Fatalf("default port %d", got)
	}
	if got := (PortsConfig{AllocMigrate: 5000}).AllocMigratePort(); got != 5000 {
		t.Fatalf("set port %d", got)
	}
}

func TestValidateAllocMigrate(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(p *DeploymentPlan)
		err    string
	}{
		{name: "port of the bus", mutate: func(p *DeploymentPlan) { p.Network.Ports.AllocMigrate = 4649 },
			err: "overlaps the Norca port 4649 (network.ports.bus)"},
		{name: "port of rpc", mutate: func(p *DeploymentPlan) { p.Network.Ports.AllocMigrate = p.Network.Ports.RPC },
			err: "(network.ports.rpc)"},
		// The Norca agent refuses its leaf node port as the alloc_migrate
		// port whether or not bus.leafnodes is on ("port 4652 is also
		// ports.bus_leafnode").
		{name: "leaf node port without leaf nodes", mutate: func(p *DeploymentPlan) { p.Network.Ports.AllocMigrate = 4652 },
			err: "overlaps the Norca port 4652 (network.ports.bus_leafnode); the Norca agent refuses it even without bus.leafnodes"},
		{name: "leaf node port with leaf nodes", mutate: func(p *DeploymentPlan) {
			p.Bus = &BusConfig{LeafNodes: true}
			p.Network.Ports.AllocMigrate = 4652
		}, err: "overlaps the Norca port 4652 (network.ports.bus_leafnode)"},
		{name: "set leaf node port without leaf nodes", mutate: func(p *DeploymentPlan) {
			p.Network.Ports.BusLeafNode = 4700
			p.Network.Ports.AllocMigrate = 4700
		}, err: "overlaps the Norca port 4700 (network.ports.bus_leafnode); it is kept for bus.leafnodes"},
		{name: "default leaf node port of the agent", mutate: func(p *DeploymentPlan) {
			// Without bus.leafnodes the deployer writes no bus_leafnode,
			// and the agent keeps 4652.
			p.Network.Ports.BusLeafNode = 4700
			p.Network.Ports.AllocMigrate = 4652
		}, err: "overlaps the Norca port 4652 (network.ports.bus_leafnode); without bus.leafnodes the Norca agent keeps"},
		{name: "port too high", mutate: func(p *DeploymentPlan) { p.Network.Ports.AllocMigrate = 70000 },
			err: "network.ports.alloc_migrate: 70000 is not a port"},
		{name: "port negative", mutate: func(p *DeploymentPlan) { p.Network.Ports.AllocMigrate = -1 },
			err: "network.ports.alloc_migrate: -1 is not a port"},
		{name: "mode", mutate: func(p *DeploymentPlan) {
			p.Inventory.Clients[0].ClientSettings = &ClientSettings{AllocMigrate: &AllocMigrateSettings{Mode: "fast"}}
		}, err: `alloc_migrate.mode "fast" must be auto, direct or relay`},
		{name: "mode of the defaults", mutate: func(p *DeploymentPlan) {
			p.ClientDefaults = &ClientSettings{AllocMigrate: &AllocMigrateSettings{Mode: "fast"}}
		}, err: `alloc_migrate.mode "fast" must be auto, direct or relay`},
		{name: "unknown datacenter", mutate: func(p *DeploymentPlan) {
			p.Tuning.Firewall = &FirewallConfig{MigrateCIDRs: map[string][]string{"nodc": {"10.1.0.0/24"}}}
		}, err: `tuning.firewall.migrate_cidrs: "nodc" is no datacenter of the plan`},
		{name: "bad cidr", mutate: func(p *DeploymentPlan) {
			p.Tuning.Firewall = &FirewallConfig{MigrateCIDRs: map[string][]string{"dc1": {"x"}}}
		}, err: `tuning.firewall.migrate_cidrs.dc1: "x" is not a CIDR or an IP address`},
		{name: "libvirt range holds 4651", mutate: func(p *DeploymentPlan) {
			p.Libvirt = &LibvirtConfig{Migration: &LibvirtMigration{Enabled: true, PortMin: 4651, PortMax: 4660}}
		}, err: "overlaps the Norca port 4651 (network.ports.alloc_migrate)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := libvirtPlan()
			p.Metadata.Datacenter = "dc1"
			tt.mutate(p)
			err := p.Validate()
			if err == nil || !strings.Contains(err.Error(), tt.err) {
				t.Fatalf("got %v, want an error containing %q", err, tt.err)
			}
		})
	}

	t.Run("valid", func(t *testing.T) {
		p := libvirtPlan()
		p.Metadata.Datacenter = "dc1"
		p.Inventory.Clients[1].Datacenter = "dc2"
		p.Network.Ports.AllocMigrate = 4700
		p.ClientDefaults = &ClientSettings{AllocMigrate: &AllocMigrateSettings{Mode: "relay"}}
		p.Tuning.Firewall = &FirewallConfig{MigrateCIDRs: map[string][]string{"dc1": {"10.1.0.0/24"}, "dc2": {"10.2.0.1"}}}
		if err := p.Validate(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("valid 4652 beside another leaf node port", func(t *testing.T) {
		// With bus.leafnodes the deployer writes bus_leafnode, so the agent
		// does not keep 4652.
		p := libvirtPlan()
		p.Bus = &BusConfig{LeafNodes: true}
		p.Network.Ports.BusLeafNode = 4700
		p.Network.Ports.AllocMigrate = 4652
		if err := p.Validate(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestAllocMigrateClientDefaultsMerge(t *testing.T) {
	p := libvirtPlan()
	p.ClientDefaults = &ClientSettings{AllocMigrate: &AllocMigrateSettings{Mode: "relay"}}
	p.Inventory.Clients[1].ClientSettings = &ClientSettings{AllocMigrate: &AllocMigrateSettings{Mode: "direct"}}
	p.applyClientDefaults()
	if m := p.Inventory.Clients[0].ClientSettings.AllocMigrate; m == nil || m.Mode != "relay" {
		t.Fatalf("client without its own: %+v", m)
	}
	if m := p.Inventory.Clients[1].ClientSettings.AllocMigrate; m == nil || m.Mode != "direct" {
		t.Fatalf("client with its own: %+v", m)
	}
}
