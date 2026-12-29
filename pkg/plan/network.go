// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca-pki"
)

var portRangeRe = regexp.MustCompile(`^[1-9][0-9]{0,4}(-[1-9][0-9]{0,4})?$`)

// MatchesInterface reports whether the cluster address of the nodes comes
// from an interface match (network.interface_prefix/suffix or network.vpn)
// rather than from their configured addresses.
func (n *NetworkConfig) MatchesInterface() bool {
	if n.InterfacePrefix != "" || n.InterfaceSuffix != "" {
		return true
	}
	v := n.VPN
	return v != nil && v.Enabled && (v.InterfacePrefix != "" || v.InterfaceSuffix != "" || v.InterfaceName != "")
}

// SPIFFETrustDomain returns the trust domain URI, or nil when SPIFFE IDs are
// off.
func (p *DeploymentPlan) SPIFFETrustDomain() (*url.URL, error) {
	s := p.Security.PKI
	if s == nil || s.SPIFFE == nil || !s.SPIFFE.Enabled {
		return nil, nil
	}
	return pki.TrustDomain(s.SPIFFE.TrustDomain)
}

// CheckPath is the error of a value that is the text of a file, for example a private key, in
// the place of its path. Errors name paths, so the key would be in them. This error does not show
// the value. key is where the value is from.
func CheckPath(key, path string) error {
	if strings.Contains(path, "-----BEGIN") || strings.ContainsAny(path, "\r\n") {
		return fmt.Errorf("%s takes the path of a file, not its content", key)
	}
	return nil
}

// validatePKI checks that a configured CA names both of its files: with only
// one of them the engine would generate a CA the user did not choose.
func (p *DeploymentPlan) validatePKI() error {
	s := p.Security.PKI
	if s == nil {
		return nil
	}
	if err := errors.Join(CheckPath("security.pki.ca_cert_path", s.CACertPath), CheckPath("security.pki.ca_key_path", s.CAKeyPath)); err != nil {
		return err
	}
	if (s.CACertPath == "") != (s.CAKeyPath == "") {
		return fmt.Errorf("security.pki.ca_cert_path and ca_key_path go together: set both to use your own CA, or neither")
	}
	return nil
}

// validateSPIFFE checks the trust domain and that the region and the node
// names can be SPIFFE path segments.
func (p *DeploymentPlan) validateSPIFFE() error {
	td, err := p.SPIFFETrustDomain()
	if err != nil || td == nil {
		if err != nil && p.Security.PKI.SPIFFE.derived {
			return fmt.Errorf("security.pki.spiffe.trust_domain is not set, and the one made of metadata.name %q is invalid "+
				"(set security.pki.spiffe.trust_domain or change metadata.name): %w", p.Metadata.Name, err)
		}
		if err != nil {
			return fmt.Errorf("security.pki.spiffe.trust_domain: %w", err)
		}
		return nil
	}
	if !p.Security.TLSEnabled {
		return fmt.Errorf("security.pki.spiffe needs security.tls_enabled")
	}
	nodes := append(append([]NodeConfig{}, p.Inventory.Masters...), p.Inventory.Clients...)
	for i := range nodes {
		if _, err := pki.SPIFFEID(td, "norca", p.Metadata.Region, RoleClient, NodeKey(&nodes[i])); err != nil {
			return fmt.Errorf("%s: %w", placeOf(&nodes[i], "node "+NodeKey(&nodes[i])), err)
		}
	}
	return nil
}

// validatePorts checks the ports of network.ports: each 1 to 65535 (0 of
// the bus ports is the default), and no two services of the agent on one
// port (the leaf node port only when bus.leafnodes uses it).
func (p *DeploymentPlan) validatePorts() error {
	ports := p.Network.Ports
	bus, cluster := ports.BusPorts()
	list := []struct {
		key        string
		set, value int
	}{
		{"http", ports.HTTP, ports.HTTP},
		{"rpc", ports.RPC, ports.RPC},
		{"serf", ports.Serf, ports.Serf},
		{"bus", ports.Bus, bus},
		{"bus_cluster", ports.BusCluster, cluster},
		{"bus_leafnode", ports.BusLeafNode, ports.BusLeafNodePort()},
	}
	used := map[int]string{}
	for _, port := range list {
		if port.set < 0 || port.set > maxPort {
			return fmt.Errorf("network.ports.%s: %d is not a port (1-%d)", port.key, port.set, maxPort)
		}
		if port.key == "bus_leafnode" && (p.Bus == nil || !p.Bus.LeafNodes) {
			continue
		}
		if other, ok := used[port.value]; ok {
			return fmt.Errorf("network.ports.%s: port %d is also the port of %s", port.key, port.value, other)
		}
		used[port.value] = port.key
	}
	// The direct migration port of the clients: 1-65535 (0 is the default),
	// and not the port of another service of the agent.
	if set := ports.AllocMigrate; set < 0 || set > maxPort {
		return fmt.Errorf("network.ports.alloc_migrate: %d is not a port (1-%d)", set, maxPort)
	}
	migrate := ports.AllocMigratePort()
	for _, np := range p.allocMigrateReservedPorts() {
		if np.port == migrate {
			return fmt.Errorf("network.ports.alloc_migrate: port %d overlaps the Norca port %d (network.ports.%s)%s",
				np.port, np.port, np.name, np.note)
		}
	}
	return nil
}

// reservedPort is a port that the Norca agent refuses as
// client.alloc_migrate.port, with a note for the error when the plan does not
// use the port itself.
type reservedPort struct {
	name string
	port int
	note string
}

// allocMigrateReservedPorts are the ports the Norca agent compares
// client.alloc_migrate.port against (validateAllocMigrate in the agent):
// http, rpc, serf, bus, bus_cluster and bus_leafnode, whether or not a
// feature uses them. The agent always has a leaf node port: without
// bus.leafnodes the deployer writes no bus_leafnode, and the agent keeps its
// default.
func (p *DeploymentPlan) allocMigrateReservedPorts() []reservedPort {
	ports := p.Network.Ports
	bus, busCluster := ports.BusPorts()
	res := []reservedPort{
		{name: "http", port: ports.HTTP},
		{name: "rpc", port: ports.RPC},
		{name: "serf", port: ports.Serf},
		{name: "bus", port: bus},
		{name: "bus_cluster", port: busCluster},
		{name: "bus_leafnode", port: ports.BusLeafNodePort()},
	}
	if p.Bus != nil && p.Bus.LeafNodes {
		return res
	}
	if ports.BusLeafNodePort() == DefaultBusLeafNodePort {
		res[len(res)-1].note = "; the Norca agent refuses it even without bus.leafnodes"
		return res
	}
	res[len(res)-1].note = "; it is kept for bus.leafnodes"
	return append(res, reservedPort{name: "bus_leafnode", port: DefaultBusLeafNodePort,
		note: "; without bus.leafnodes the Norca agent keeps its default leaf node port and refuses it"})
}

// validateMigrateCIDRs checks tuning.firewall.migrate_cidrs: each key is a
// datacenter of the plan, each source a CIDR or an IP address.
func (p *DeploymentPlan) validateMigrateCIDRs(fw *FirewallConfig) error {
	if len(fw.MigrateCIDRs) == 0 {
		return nil
	}
	dcs := map[string]bool{p.Metadata.Datacenter: true}
	nodes := append(append([]NodeConfig{}, p.Inventory.Masters...), p.Inventory.Clients...)
	for i := range nodes {
		dcs[p.NodeDatacenter(&nodes[i])] = true
	}
	for _, dc := range slices.Sorted(maps.Keys(fw.MigrateCIDRs)) {
		if !dcs[dc] {
			return fmt.Errorf("tuning.firewall.migrate_cidrs: %s is no datacenter of the plan", shownKey(dc, strings.Join(fw.MigrateCIDRs[dc], "")))
		}
		for _, c := range fw.MigrateCIDRs[dc] {
			if _, _, err := net.ParseCIDR(c); err != nil && net.ParseIP(c) == nil {
				return fmt.Errorf("tuning.firewall.migrate_cidrs.%s: %q is not a CIDR or an IP address", dc, c)
			}
		}
	}
	return nil
}

// maxPort is the highest TCP and UDP port.
const maxPort = 65535

// parsePortRange parses "4222" or "4222-4223": ports 1 to 65535, the
// range going up.
func parsePortRange(s string) (low, high int, ok bool) {
	if !portRangeRe.MatchString(s) {
		return 0, 0, false
	}
	lowText, highText, isRange := strings.Cut(s, "-")
	low, _ = strconv.Atoi(lowText)
	high = low
	if isRange {
		high, _ = strconv.Atoi(highText)
	}
	return low, high, low <= high && high <= maxPort
}

// validateNetwork checks the bind address, the ports and the firewall
// sources.
func (p *DeploymentPlan) validateNetwork() error {
	if err := p.validatePorts(); err != nil {
		return err
	}
	// bind_addr of the agent: an IP address, or a go-sockaddr template.
	if b := p.Network.BindAddress; b != "" && net.ParseIP(b) == nil && !strings.HasPrefix(strings.TrimSpace(b), "{{") {
		return fmt.Errorf("network.bind_address %q must be an IP address or a go-sockaddr template ({{ GetPrivateIP }})", b)
	}
	// Without bind_address each node listens on its cluster address, which
	// must then be an IP address (the agent cannot bind to a DNS name).
	if p.Network.BindAddress == "" && !p.Network.MatchesInterface() {
		nodes := append(append([]NodeConfig{}, p.Inventory.Masters...), p.Inventory.Clients...)
		for i := range nodes {
			n := &nodes[i]
			addr := n.ClusterAddress
			if addr == "" {
				addr = n.Host
			}
			if net.ParseIP(addr) == nil {
				return fmt.Errorf("%s: the agent listens on its cluster address, which must be an IP address (%q); "+
					"set cluster_address, network.interface_prefix, or network.bind_address", placeOf(n, "node "+NodeKey(n)), addr)
			}
		}
	}

	fw := p.Tuning.Firewall
	if fw == nil {
		return nil
	}
	for _, source := range []struct {
		key  string
		list []string
	}{
		{"cluster_cidrs", fw.ClusterCIDRs},
		{"api_cidrs", fw.APICIDRs},
		{"leafnode_cidrs", fw.LeafNodeCIDRs},
		{"ephemeral_cidrs", fw.EphemeralCIDRs},
	} {
		key := source.key
		for _, c := range source.list {
			if _, _, err := net.ParseCIDR(c); err != nil && net.ParseIP(c) == nil {
				return fmt.Errorf("tuning.firewall.%s: %q is not a CIDR or an IP address", key, c)
			}
		}
	}
	if err := p.validateMigrateCIDRs(fw); err != nil {
		return err
	}
	for i, ep := range fw.ExtraPorts {
		what := fmt.Sprintf("tuning.firewall.extra_ports[%d]", i)
		if _, _, ok := parsePortRange(ep.Port); !ok {
			return fmt.Errorf("%s: port %q must be a port (1-%d) or a range like 4222-4223", what, ep.Port, maxPort)
		}
		switch ep.Proto {
		case "", "tcp", "udp", "both":
		default:
			return fmt.Errorf("%s: proto %q must be tcp, udp or both", what, ep.Proto)
		}
		for _, c := range ep.CIDRs {
			if _, _, err := net.ParseCIDR(c); err != nil && net.ParseIP(c) == nil {
				return fmt.Errorf("%s: %q is not a CIDR or an IP address", what, c)
			}
		}
		if err := validateRoles(what, ep.Roles); err != nil {
			return err
		}
	}
	if fw.DefaultDeny && !p.Tuning.ApplyFirewallRules {
		return fmt.Errorf("tuning.firewall.default_deny needs tuning.apply_firewall_rules")
	}
	return nil
}

// HasDistrustedCAs reports whether the servers get a list of distrusted CAs
// (security.pki.distrusted_ca_files, with TLS).
func (p *DeploymentPlan) HasDistrustedCAs() bool {
	return p.Security.TLSEnabled && p.Security.PKI != nil && len(p.Security.PKI.DistrustedCAFiles) > 0
}
