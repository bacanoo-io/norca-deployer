// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// firewallRules stands in a plan for the rules of a node whose firewall program
// comes with the run: which program filters the node is not known before.
const firewallRules = "firewall rules"

// firewallPackages are the packages of the programs of firewall.Configure.
var firewallPackages = []string{"nftables", "ufw", "firewalld", "iptables"}

// configureFirewall opens the ports the node needs, from the sources of
// tuning.firewall. Only a failed default_deny fails the node; other problems
// are warnings.
func (r *Runner) configureFirewall(t *target) error {
	spec, planWarnings := r.firewallSpecWarnings(t)
	for _, w := range planWarnings {
		r.printf("    [WARN] [%s] firewall: %s\n", t.node.Host, w)
	}
	p := t.preview()
	if on := pendingPackage(p, false, firewallPackages...); on != "" {
		dependsOn(p, firewallRules, on)
		return nil
	}
	if key := r.sourceNotRead(t); key != "" {
		p.Record(connector.NodeChange{Kind: connector.ChangeUnknown, What: firewallRules + ": the address of " + key + " is not known, as it was not read"})
		return nil
	}
	res, err := firewall.Configure(t.conn, spec)
	switch {
	case errors.Is(err, firewall.ErrNoProgram):
		if t.leftOpen(firewallRules, err.Error()) {
			return nil
		}
	case err == nil && res.Backend == firewall.BackendNone:
		if t.leftOpen(firewallRules, res.Warnings[0]) {
			return nil
		}
	case err == nil && p != nil && res.Backend == firewall.BackendIPTables:
		// The package of a firewall program can come as a dependency.
		if on := pendingAny(p); on != "" {
			r.printf("    [WARN] [%s] firewall: %s can bring nftables, ufw or firewalld, which apply then uses in place of iptables\n", t.node.Host, on)
		}
	}
	if err == nil && t.hostDNSPending != "" {
		dependsOn(p, "firewall: 53/udp and 53/tcp from the subnet of docker0", t.hostDNSPending)
	}
	if res != nil {
		// Also before an error: a refused rule can say why the next command failed.
		for _, w := range res.Warnings {
			r.printf("    [WARN] [%s] firewall (%s): %s\n", t.node.Host, res.Backend, w)
		}
	}
	if err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	return nil
}

// askClosedPort asks a server whether a restore closed its RPC port. ours is false when this
// directory does not know that the restore is over, so the restore may still run.
func (r *Runner) askClosedPort(conn connector.Connector, windows bool) (c *firewall.Closed, ours bool, err error) {
	if c, err = firewall.ReadClosed(conn, windows); c == nil {
		return nil, true, err
	}
	ended, err := r.store.EndedRestore(r.plan.Metadata.Region)
	return c, c.ID == ended, err
}

// restoreRuns is the error of a run that would change a server of a restore.
func restoreRuns(c *firewall.Closed, conn connector.Connector, services service.Manager, paths *storage.ResolvedPaths) error {
	dataDir := paths.DataDir
	// The directory of the restore can have another plan. When nobody can read the file, the plan
	// here is the best guess.
	if of, err := configuredData(conn, services, paths); err == nil && len(of) > 0 && of[0].dataDir != "" {
		dataDir = of[0].dataDir
	}
	return fmt.Errorf("%s, closed the RPC port of this server, and nothing here says that it is over (nothing was changed).\n"+
		"  It goes on from its own directory: run `norca-deployer restore` there again.\n"+
		"  To end it without that directory, run these commands on the server as an administrator, each one only when the one before succeeded:\n    %s\n"+
		"  %s.\n  %s.\n"+
		"  If you moved the data directory away, begin a new restore then. An apply would make an empty cluster",
		c.Restore, strings.Join(c.ByHand(services.StopCommand(), dataDir), "\n    "), firewall.OwnDisk, firewall.SafeOrder)
}

// checkRestores stops a run before its first change when a restore of another directory runs. The
// servers and clients that such a run starts would reach a server whose state is not there yet.
func (r *Runner) checkRestores(masters []*target) error {
	own, err := r.store.LoadRestore(r.plan.Metadata.Region)
	if err != nil {
		return err
	}
	// A check before this one spoke of the others.
	read := slices.DeleteFunc(slices.Clone(masters), func(t *target) bool { return t.err != nil })
	r.eachNode(read, func(t *target) {
		c, ours, err := r.askClosedPort(t.conn, t.isWindows())
		switch t.closed = c; {
		case err != nil:
			t.err = fmt.Errorf("%w (nothing was changed)", err)
		case !ours && (own == nil || own.ID != c.ID): // refuseInRestore is about the own one
			t.err = restoreRuns(c, t.conn, t.serviceManager(), t.paths)
		}
	})
	return collect(read)
}

// openPort takes away the rule with which a restore closed the RPC port of a server. It is no
// part of the firewall rules of the plan: a server needs the port in any case.
func (r *Runner) openPort(t *target) error {
	if t.closed == nil {
		return nil
	}
	removed, err := firewall.OpenPort(t.conn, t.isWindows())
	if err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	if removed {
		r.printf("    [%s] a restore left the RPC port closed: it is open again\n", t.node.Host)
	}
	return nil
}

// openPorts is openPort for the servers that are prepared.
func (r *Runner) openPorts(servers []*target) {
	r.eachNode(servers, func(t *target) {
		if t.err == nil {
			t.err = r.openPort(t)
		}
	})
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
	if r.reading != nil {
		spec.NFTLines = &r.reading.nftLines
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
// A node with no IP address (a DNS name) is left out, with one warning per
// datacenter and apply, and so is one whose address nobody knows, which
// resolveAddresses names. With no source at all the rule is not added: empty
// sources would mean any.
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
		var unresolved []string
		known := map[string]bool{}
		add := func(n *config.NodeConfig) {
			if p.NodeDatacenter(n) != dc {
				return
			}
			key := config.NodeKey(n)
			if r.addrs.unknown[key] {
				return
			}
			addr, err := netip.ParseAddr(n.Address())
			if err != nil {
				unresolved = append(unresolved, key)
				return
			}
			if src := netip.PrefixFrom(addr, addr.BitLen()).String(); !known[src] {
				known[src] = true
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
		if len(unresolved) > 0 && r.firstWarning(dc) {
			warnings = append(warnings, fmt.Sprintf("direct migration port %d: the address of %s in datacenter %s is no IP address, "+
				"so it is not a source; set tuning.firewall.migrate_cidrs.%s", port, strings.Join(unresolved, ", "), dc, dc))
		}
	}
	if len(sources) == 0 {
		if r.firstWarning(dc + "\x00none") {
			warnings = append(warnings, fmt.Sprintf("direct migration port %d is not opened in datacenter %s: no source address is known", port, dc))
		}
		return nil, warnings
	}
	return []firewall.Extra{{Port: strconv.Itoa(port), Proto: "tcp", Sources: sources}}, warnings
}

// firstWarning is true once per key and apply: the unresolved-address
// warnings are printed once per datacenter, not once per node, and those of a
// check that can run again once per server (warnStoppedServers,
// resolveAddresses).
func (r *Runner) firstWarning(key string) bool {
	r.warnedMu.Lock()
	defer r.warnedMu.Unlock()
	if r.warned == nil {
		r.warned = map[string]bool{}
	}
	if r.warned[key] {
		return false
	}
	r.warned[key] = true
	return true
}
