// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/discovery"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// configureFirewall opens the ports the node needs, from the sources of
// tuning.firewall. Only a failed default_deny fails the node; other problems
// are warnings.
func (r *Runner) configureFirewall(t *target) error {
	spec, planWarnings := r.firewallSpecWarnings(t)
	for _, w := range planWarnings {
		fmt.Printf("    [WARN] [%s] firewall: %s\n", t.node.Host, w)
	}
	res, err := firewall.Configure(t.conn, spec)
	if err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	for _, w := range res.Warnings {
		fmt.Printf("    [WARN] [%s] firewall (%s): %s\n", t.node.Host, res.Backend, w)
	}
	return nil
}

// firewallSpec is what the node t needs from the firewall: the ports of its
// roles from the sources of tuning.firewall.
func (r *Runner) firewallSpec(t *target) firewall.Spec {
	spec, _ := r.firewallSpecWarnings(t)
	return spec
}

// firewallSpecWarnings is firewallSpec with the warnings about what the plan
// could not turn into a rule.
func (r *Runner) firewallSpecWarnings(t *target) (firewall.Spec, []string) {
	var warnings []string
	fw := r.plan.Tuning.Firewall
	if fw == nil {
		fw = &config.FirewallConfig{}
	}
	busPort, busClusterPort := r.plan.Network.Ports.BusPorts()
	// The port is named also while the listener is off, so that firewalld
	// removes the rule of an earlier plan that had it on.
	leafPort := r.plan.Network.Ports.BusLeafNodePort()
	spec := firewall.Spec{
		Ports: firewall.Ports{
			HTTP: r.plan.Network.Ports.HTTP, RPC: r.plan.Network.Ports.RPC, Serf: r.plan.Network.Ports.Serf,
			Bus: busPort, BusCluster: busClusterPort, BusLeafNode: leafPort,
		},
		Server:         t.isMaster,
		Client:         t.needsClient(),
		OpenEphemeral:  r.plan.Tuning.OpenEphemeralPorts,
		ClusterCIDRs:   fw.ClusterCIDRs,
		APICIDRs:       fw.APICIDRs,
		LeafNodeCIDRs:  fw.LeafNodeCIDRs,
		LeafNodes:      r.plan.Bus != nil && r.plan.Bus.LeafNodes,
		EphemeralCIDRs: fw.EphemeralCIDRs,
		DefaultDeny:    fw.DefaultDeny,
		HostDNSSources: t.hostDNSSources,
	}
	spec.DynamicMin, spec.DynamicMax = r.plan.DynamicPortRange()
	role := config.RoleClient
	if t.isMaster {
		role = config.RoleMaster
	}
	for _, ep := range fw.ExtraPorts {
		roles := ep.Roles
		if len(roles) == 0 {
			roles = []string{config.RoleClient}
		}
		if !containsString(roles, role) && !(role == config.RoleMaster && t.needsClient() && containsString(roles, config.RoleClient)) {
			continue
		}
		sources := ep.CIDRs
		if len(sources) == 0 {
			sources = fw.ClusterCIDRs
		}
		protos := []string{"tcp"}
		switch ep.Proto {
		case "udp":
			protos = []string{"udp"}
		case "both":
			protos = []string{"tcp", "udp"}
		}
		for _, proto := range protos {
			spec.Extra = append(spec.Extra, firewall.Extra{Port: strings.Replace(ep.Port, "-", ":", 1), Proto: proto, Sources: sources})
		}
	}
	// Live migration between the VM hosts (libvirt.migration).
	spec.Extra = append(spec.Extra, r.libvirtFirewallExtras(t)...)
	// The direct migration of allocation data between the clients of a
	// datacenter.
	extras, warns := r.allocMigrateExtras(t)
	spec.Extra = append(spec.Extra, extras...)
	warnings = append(warnings, warns...)
	// The port the deployer reached the node on stays open; the ports sshd
	// listens on are detected on the node as well.
	if t.node.Connection.Mode != "local" {
		spec.SSHPorts = []int{t.node.Connection.SSHPort}
	}
	return spec, warnings
}

// allocMigrateExtras is the rule of the direct migration port
// (network.ports.alloc_migrate) on a node that runs a client: tcp, from
// tuning.firewall.migrate_cidrs of the node's datacenter, or else from the
// cluster addresses (/32, /128 for IPv6) of the nodes of the plan that run a
// client in the same datacenter, the node itself included. There is never a
// path between datacenters: their data goes through the servers.
//
// A node whose address is no IP address at plan time (an interface template
// of network.interface_prefix, a DNS name) is left out with a warning. With
// no source at all the rule is not added: empty sources would mean any.
func (r *Runner) allocMigrateExtras(t *target) ([]firewall.Extra, []string) {
	if t.isWindows() || !t.needsClient() {
		return nil, nil
	}
	p := r.plan
	dc := p.NodeDatacenter(t.node)
	port := p.Network.Ports.AllocMigratePort()
	var warnings []string
	var sources []string
	if fw := p.Tuning.Firewall; fw != nil {
		sources = slices.Clone(fw.MigrateCIDRs[dc])
	}
	if len(sources) == 0 {
		add := func(n *config.NodeConfig) {
			if p.NodeDatacenter(n) != dc {
				return
			}
			raw := ClusterAddress(n)
			addr, err := netip.ParseAddr(discovery.ResolveNodeAddress(&p.Network, raw))
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("direct migration port %d: the address of %s (%q) is no IP address at plan time, "+
					"so it is not a source; set tuning.firewall.migrate_cidrs.%s", port, config.NodeKey(n), raw, dc))
				return
			}
			if src := netip.PrefixFrom(addr, addr.BitLen()).String(); !slices.Contains(sources, src) {
				sources = append(sources, src)
			}
		}
		for i := range p.Inventory.Masters {
			if p.Inventory.Masters[i].ClientSettings != nil {
				add(&p.Inventory.Masters[i])
			}
		}
		for i := range p.Inventory.Clients {
			if !strings.EqualFold(p.Inventory.Clients[i].Platform, "windows") {
				add(&p.Inventory.Clients[i])
			}
		}
	}
	if len(sources) == 0 {
		return nil, append(warnings, fmt.Sprintf("direct migration port %d is not opened: no source address of datacenter %s is known", port, dc))
	}
	return []firewall.Extra{{Port: strconv.Itoa(port), Proto: "tcp", Sources: sources}}, warnings
}
