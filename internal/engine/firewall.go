// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/discovery"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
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

// interfaceAddresses shows the IPv4 addresses of each interface of a node.
const interfaceAddresses = "ip -4 -o addr show 2>/dev/null || true"

// resolveAllocMigrateAddresses reads, once after the preflight and before
// any node is prepared, the real cluster address of every reachable client
// node whose address in the plan is an interface template
// (network.interface_prefix, interface_suffix or the VPN): the first IPv4
// address of the first interface (not loopback) the template selects, as
// the agent takes it. A node that runs a client and cannot be read is
// left out of the sources of its datacenter's direct migration rule; one
// warning names them all.
//
// The nodes that a limited run leaves out come later (resolveLeftOutAddresses).
func (r *Runner) resolveAllocMigrateAddresses(ts []*target) {
	r.allocMigrateAddrs = map[string]string{}
	r.allocMigrateUnreached = map[string]bool{}
	pick, ok := r.clusterInterface()
	if !ok {
		return
	}
	var missed []string
	for _, t := range ts {
		if t.isWindows() || !t.needsClient() || t.leftOut {
			continue
		}
		// migrate_cidrs of its datacenter replace the addresses.
		if fw := r.plan.Tuning.Firewall; fw != nil && len(fw.MigrateCIDRs[r.plan.NodeDatacenter(t.node)]) > 0 {
			continue
		}
		key := config.NodeKey(t.node)
		if t.err != nil || t.conn == nil {
			if r.addressKnown(t) {
				continue
			}
			r.allocMigrateUnreached[key] = true
			missed = append(missed, t.node.Host)
			continue
		}
		out, err := connector.Query(t.conn, interfaceAddresses)
		if err != nil {
			if r.addressKnown(t) {
				continue
			}
			r.allocMigrateUnreached[key] = true
			missed = append(missed, t.node.Host)
			continue
		}
		if addr, ok := pick(out); ok {
			r.allocMigrateAddrs[key] = addr.String()
		}
	}
	if len(missed) > 0 {
		r.printf("    [WARN] firewall: %s not reached or not read: their peers get no direct-migration rule for them, "+
			"and a migration to them uses the relay (mode auto); set tuning.firewall.migrate_cidrs to name their addresses\n",
			strings.Join(missed, ", "))
	}
}

// addressKnown takes the address of a node that cannot be read now from an earlier check of the
// daemon, or for a limited run from the list of installed nodes, and says whether there is one.
func (r *Runner) addressKnown(t *target) bool {
	if addr := r.recorded(t.node).ClusterAddress; addr != "" {
		r.allocMigrateAddrs[config.NodeKey(t.node)] = addr
		return true
	}
	return r.addressReadBefore(t)
}

// clusterInterface picks the cluster address of a node from the answer to interfaceAddresses.
// ok is false when the plan names no interface for it.
func (r *Runner) clusterInterface() (pick func(out string) (netip.Addr, bool), ok bool) {
	nameRe, exact, ok := discovery.InterfaceSelector(&r.plan.Network)
	if !ok {
		return nil, false
	}
	// The prefix and suffix templates match the interface name as a regexp
	// and take the first IPv4 address; the exact name of the VPN is the
	// regexp of go-sockaddr's GetInterfaceIP, which also filters and sorts.
	pattern := nameRe
	if exact != "" {
		pattern = exact
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, false
	}
	return func(out string) (netip.Addr, bool) { return pickInterfaceAddress(out, re, exact != "") }, true
}

// nonForwardableV4 are the IPv4 blocks go-sockaddr does not call
// forwardable (its ForwardingBlacklist, taken from RFC 6890).
var nonForwardableV4 = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("255.255.255.255/32"),
}

// pickInterfaceAddress picks, from the output of `ip -4 -o addr show`, the
// address the agent's template takes. With byName (network.vpn.interface_name:
// {{ GetInterfaceIP "name" }}) it mirrors go-sockaddr's GetInterfaceIP: the
// name is matched as an unanchored regexp (IfByName), only forwardable
// addresses stay (IfByFlag "forwardable", the blacklist above), and they are
// sorted +type,+size: the smaller netmask first, so a /24 comes before a /32
// (AscNetworkSize compares the masks). The sort is stable, so the order of
// `ip` breaks ties (go-sockaddr's is not stable). Without byName (prefix or
// suffix templates: name regexp, IPv4, not loopback, limit 1) it is the first
// match. Only IPv4 is read: when the agent would take an IPv6 address of the
// interface (no forwardable IPv4 on it), none is found here and the node
// falls into the "no address" warning.
func pickInterfaceAddress(out string, re *regexp.Regexp, byName bool) (netip.Addr, bool) {
	var found []netip.Prefix
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) < 4 || f[2] != "inet" {
			continue
		}
		p, err := netip.ParsePrefix(f[3])
		if err != nil || !re.MatchString(strings.TrimSuffix(f[1], ":")) {
			continue
		}
		if !byName {
			if strings.TrimSuffix(f[1], ":") == "lo" {
				continue
			}
			return p.Addr(), true
		}
		if !slices.ContainsFunc(nonForwardableV4, func(b netip.Prefix) bool { return b.Contains(p.Addr()) }) {
			found = append(found, p)
		}
	}
	if len(found) == 0 {
		return netip.Addr{}, false
	}
	slices.SortStableFunc(found, func(a, b netip.Prefix) int { return a.Bits() - b.Bits() })
	return found[0].Addr(), true
}

// allocMigrateExtras is the rule of the direct migration port
// (network.ports.alloc_migrate) on a node that runs a client: tcp, from
// tuning.firewall.migrate_cidrs of the node's datacenter, or else from the
// cluster addresses (/32, /128 for IPv6) of the nodes of the plan that run a
// client in the same datacenter, the node itself included. There is never a
// path between datacenters: their data goes through the servers.
//
// A cluster address that is an interface template is the address
// resolveAllocMigrateAddresses read from the node. A node with no IP
// address (not read, or a DNS name) is left out, with one warning per
// datacenter and apply (a node that was not reached is named by the warning
// of the pre-pass). With no source at all the rule is not added: empty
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
			raw := discovery.ResolveNodeAddress(&p.Network, ClusterAddress(n))
			addr, err := netip.ParseAddr(raw)
			if err != nil {
				addr, err = netip.ParseAddr(r.allocMigrateAddrs[key])
			}
			if err != nil {
				if !r.allocMigrateUnreached[key] {
					unresolved = append(unresolved, key)
				}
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
// warnings are printed once per datacenter, not once per node, and the one
// of warnStoppedServers once per server.
func (r *Runner) firstWarning(key string) bool {
	r.allocMigrateMu.Lock()
	defer r.allocMigrateMu.Unlock()
	if r.allocMigrateWarned == nil {
		r.allocMigrateWarned = map[string]bool{}
	}
	if r.allocMigrateWarned[key] {
		return false
	}
	r.allocMigrateWarned[key] = true
	return true
}
