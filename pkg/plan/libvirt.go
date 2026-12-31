// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
)

// The ports of the live migration of libvirt.
const (
	// DefaultLibvirtMigrationPortMin and DefaultLibvirtMigrationPortMax are
	// the ports QEMU takes for the incoming migrations of a domain.
	DefaultLibvirtMigrationPortMin = 49152
	DefaultLibvirtMigrationPortMax = 49215
	// LibvirtTLSPort is the port of the TLS listener of libvirtd.
	LibvirtTLSPort = 16514
)

// libvirtInterfaceRe is an interface name of Linux: at most 15 characters.
var libvirtInterfaceRe = regexp.MustCompile(`^[A-Za-z0-9_.:@-]{1,15}$`)

// libvirtPlanNameRe is what metadata.name may be when it is the O of the VM
// hosts' certificates: no DN separator ('=', ',', '+', '\'), quote or glob
// character, so the DN that libvirt renders matches tls_allowed_dn_list
// literally and no name widens the list; no trailing space, which a DN
// string escapes; at most 64 characters, the X.520 bound of an O.
var libvirtPlanNameRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9 ._-]{0,62}[A-Za-z0-9._-])?$`)

// LibvirtConfig prepares the nodes that host virtual machines: the libvirt
// daemon with QEMU/KVM, the storage and block drivers of RBD, the headers,
// and the TLS listener, certificates and firewall rules of live migration.
// Its presence turns it on.
type LibvirtConfig struct {
	// Roles, Hosts and NodePools select the nodes: those of the roles that are in
	// hosts or in one of the node pools, or all of the roles without the two.
	// The default role is client.
	Roles     []string `yaml:"roles,omitempty" json:"roles,omitempty"`
	Hosts     []string `yaml:"hosts,omitempty" json:"hosts,omitempty"`
	NodePools []string `yaml:"node_pools,omitempty" json:"node_pools,omitempty"`
	// Daemon installs and starts the libvirt daemon and QEMU; default true.
	Daemon *bool `yaml:"daemon,omitempty" json:"daemon,omitempty"`
	// RBD adds the RBD storage backend of libvirt and the RBD block driver
	// of QEMU.
	RBD bool `yaml:"rbd,omitempty" json:"rbd,omitempty"`
	// Development adds the libvirt headers.
	Development bool `yaml:"development,omitempty" json:"development,omitempty"`
	// EnableCRB enables the CRB repository on the RHEL family; development
	// needs it there.
	EnableCRB bool `yaml:"enable_crb,omitempty" json:"enable_crb,omitempty"`
	// DisableGuestsService turns the libvirt-guests service off; default
	// true.
	DisableGuestsService *bool `yaml:"disable_guests_service,omitempty" json:"disable_guests_service,omitempty"`
	// Migration is the TLS listener, the certificates and the firewall rules
	// of live migration between the VM hosts.
	Migration *LibvirtMigration `yaml:"migration,omitempty" json:"migration,omitempty"`
}

// LibvirtMigration is the live migration between the VM hosts.
type LibvirtMigration struct {
	Enabled bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// Interface carries the migration traffic; empty: the cluster address.
	Interface string `yaml:"interface,omitempty" json:"interface,omitempty"`
	// PortMin and PortMax are the ports QEMU takes for incoming migrations;
	// 49152 and 49215 when 0.
	PortMin int `yaml:"port_min,omitempty" json:"port_min,omitempty"`
	PortMax int `yaml:"port_max,omitempty" json:"port_max,omitempty"`
	// CIDRs are the sources of 16514 and the migration ports; empty: the
	// other VM hosts.
	CIDRs []string `yaml:"cidrs,omitempty" json:"cidrs,omitempty"`
	// CACertPath and CAKeyPath name the CA of the VM hosts' certificates,
	// both or neither; empty: the deployer's libvirt CA of the region.
	CACertPath string `yaml:"ca_cert_path,omitempty" json:"ca_cert_path,omitempty"`
	CAKeyPath  string `yaml:"ca_key_path,omitempty" json:"ca_key_path,omitempty"`
}

// NodeLibvirt is what one node sets differently from the libvirt block: how
// its migration traffic leaves it. At most one of the two keys.
type NodeLibvirt struct {
	MigrationInterface string `yaml:"migration_interface,omitempty" json:"migration_interface,omitempty"`
	MigrationAddress   string `yaml:"migration_address,omitempty" json:"migration_address,omitempty"`
}

// LibvirtNode is a node the libvirt block selects.
type LibvirtNode struct {
	Node     *NodeConfig
	IsMaster bool
}

// DaemonOn reports whether the libvirt daemon is installed (default true).
func (c *LibvirtConfig) DaemonOn() bool { return c.Daemon == nil || *c.Daemon }

// GuestsOff reports whether libvirt-guests is turned off (default true).
func (c *LibvirtConfig) GuestsOff() bool {
	return c.DisableGuestsService == nil || *c.DisableGuestsService
}

// MigrationOn reports whether live migration is set up.
func (c *LibvirtConfig) MigrationOn() bool {
	return c != nil && c.Migration != nil && c.Migration.Enabled
}

// MigrationPorts returns the ports QEMU takes for incoming migrations.
func (c *LibvirtConfig) MigrationPorts() (lo, hi int) {
	lo, hi = DefaultLibvirtMigrationPortMin, DefaultLibvirtMigrationPortMax
	if m := c.Migration; m != nil {
		if m.PortMin != 0 {
			lo = m.PortMin
		}
		if m.PortMax != 0 {
			hi = m.PortMax
		}
	}
	return lo, hi
}

// LibvirtSelects reports whether the libvirt block selects the node. The
// default role is client; a master that runs a client counts as one, as in
// the firewall. A Windows node is never selected.
func (p *DeploymentPlan) LibvirtSelects(node *NodeConfig, isMaster bool) bool {
	c := p.Libvirt
	return c != nil && c.selection().selects(node, isMaster)
}

func (c *LibvirtConfig) selection() *selection {
	return &selection{block: "libvirt", hosts: c.Hosts, pools: c.NodePools, unfit: c.unfit, all: true}
}

// unfit says why the block cannot take a node, "" if it can.
func (c *LibvirtConfig) unfit(node *NodeConfig, isMaster bool) string {
	roles := c.Roles
	if len(roles) == 0 {
		roles = []string{RoleClient}
	}
	switch {
	case node.Platform == "windows":
		return isWindows
	case slices.Contains(roles, RoleClient) && (!isMaster || node.ClientSettings != nil):
	case isMaster && slices.Contains(roles, RoleMaster):
	default:
		return "not in roles"
	}
	return ""
}

// LibvirtNodes returns the nodes the libvirt block selects, masters first,
// in inventory order.
func (p *DeploymentPlan) LibvirtNodes() []LibvirtNode {
	var res []LibvirtNode
	for i := range p.Inventory.Masters {
		if n := &p.Inventory.Masters[i]; p.LibvirtSelects(n, true) {
			res = append(res, LibvirtNode{Node: n, IsMaster: true})
		}
	}
	for i := range p.Inventory.Clients {
		if n := &p.Inventory.Clients[i]; p.LibvirtSelects(n, false) {
			res = append(res, LibvirtNode{Node: n})
		}
	}
	return res
}

// validateLibvirt checks the libvirt block and the libvirt settings of the
// nodes without connecting to them, and reports every error it finds.
func (p *DeploymentPlan) validateLibvirt() error {
	var errs []error
	if c := p.Libvirt; c != nil {
		errs = append(errs, p.validateLibvirtBlock(c)...)
	}
	errs = append(errs, p.validateLibvirtNodes()...)
	return errors.Join(errs...)
}

func (p *DeploymentPlan) validateLibvirtBlock(c *LibvirtConfig) []error {
	var errs []error
	for _, r := range c.Roles {
		if r != RoleMaster && r != RoleClient {
			errs = append(errs, fmt.Errorf("libvirt.roles: %s must be master or client", r))
		}
	}
	known := p.nodesByName()
	for _, h := range c.Hosts {
		for _, n := range known[h] {
			if n.Platform == "windows" {
				errs = append(errs, fmt.Errorf("libvirt.hosts: %s is a Windows node", h))
			}
		}
		if len(known[h]) == 0 {
			errs = append(errs, fmt.Errorf("libvirt.hosts: %s is not a host or hostname of the inventory", h))
		}
	}
	if err := p.validatePools(c.selection()); err != nil {
		errs = append(errs, err)
	}
	if !c.DaemonOn() && c.RBD {
		errs = append(errs, errors.New("libvirt.rbd needs libvirt.daemon"))
	}
	if !c.DaemonOn() && c.MigrationOn() {
		errs = append(errs, errors.New("libvirt.migration needs libvirt.daemon"))
	}
	if c.EnableCRB && !c.Development {
		errs = append(errs, errors.New("libvirt.enable_crb needs libvirt.development"))
	}
	if c.Migration != nil {
		errs = append(errs, p.validateLibvirtMigration(c)...)
	}
	return errs
}

func (p *DeploymentPlan) validateLibvirtMigration(c *LibvirtConfig) []error {
	m := c.Migration
	var errs []error
	if m.Enabled && !libvirtPlanNameRe.MatchString(p.Metadata.Name) {
		errs = append(errs, fmt.Errorf("metadata.name %q is the O of the VM hosts' certificates with libvirt.migration: "+
			"up to 64 letters, digits, ' ', '.', '_' and '-', beginning with a letter or digit and not ending with a space",
			p.Metadata.Name))
	}
	if m.Interface != "" && !libvirtInterfaceRe.MatchString(m.Interface) {
		errs = append(errs, fmt.Errorf("libvirt.migration.interface: %q is not an interface name", m.Interface))
	}
	for _, s := range m.CIDRs {
		_, prefixErr := netip.ParsePrefix(s)
		_, addrErr := netip.ParseAddr(s)
		if prefixErr != nil && addrErr != nil {
			errs = append(errs, fmt.Errorf("libvirt.migration.cidrs: %q is not a CIDR or address", s))
		}
	}
	for _, f := range []struct{ key, path string }{
		{"libvirt.migration.ca_cert_path", m.CACertPath}, {"libvirt.migration.ca_key_path", m.CAKeyPath},
	} {
		if err := CheckPath(f.key, f.path); err != nil {
			errs = append(errs, err)
		}
	}
	if (m.CACertPath == "") != (m.CAKeyPath == "") {
		errs = append(errs, errors.New("libvirt.migration: ca_cert_path and ca_key_path go together"))
	}
	// Turned off, migration takes no ports.
	if !c.MigrationOn() {
		return errs
	}
	return append(errs, p.validateLibvirtPorts(c)...)
}

func (p *DeploymentPlan) validateLibvirtPorts(c *LibvirtConfig) []error {
	lo, hi := c.MigrationPorts()
	const minPort, maxPort = 1024, 65535
	if lo < minPort || lo > maxPort || hi < minPort || hi > maxPort {
		return []error{fmt.Errorf("libvirt.migration: port_min %d and port_max %d must be between %d and %d",
			lo, hi, minPort, maxPort)}
	}
	if lo > hi {
		return []error{fmt.Errorf("libvirt.migration: port_min must not be above port_max (%d > %d)", lo, hi)}
	}
	var errs []error
	if dlo, dhi := p.DynamicPortRange(); lo <= dhi && dlo <= hi {
		errs = append(errs, fmt.Errorf("libvirt.migration: the ports %d-%d overlaps the dynamic ports %d-%d (network.dynamic_ports)",
			lo, hi, dlo, dhi))
	}
	for _, np := range p.norcaPorts() {
		if np.port >= lo && np.port <= hi {
			errs = append(errs, fmt.Errorf("libvirt.migration: the ports %d-%d overlaps the Norca port %d (network.ports.%s)",
				lo, hi, np.port, np.name))
		}
	}
	return errs
}

// namedPort is a port of the Norca agent with its key under network.ports.
type namedPort struct {
	name string
	port int
}

// norcaPorts are the ports the Norca agent listens on. The leaf node port
// has a listener only with bus.leafnodes, as in validatePorts.
func (p *DeploymentPlan) norcaPorts() []namedPort {
	bus, busCluster := p.Network.Ports.BusPorts()
	ports := []namedPort{
		{"http", p.Network.Ports.HTTP},
		{"rpc", p.Network.Ports.RPC},
		{"serf", p.Network.Ports.Serf},
		{"bus", bus},
		{"bus_cluster", busCluster},
		{"alloc_migrate", p.Network.Ports.AllocMigratePort()},
	}
	if p.Bus != nil && p.Bus.LeafNodes {
		ports = append(ports, namedPort{"bus_leafnode", p.Network.Ports.BusLeafNodePort()})
	}
	return ports
}

// libvirtInventory returns the masters and clients in inventory order.
func (p *DeploymentPlan) libvirtInventory() []LibvirtNode {
	res := make([]LibvirtNode, 0, len(p.Inventory.Masters)+len(p.Inventory.Clients))
	for i := range p.Inventory.Masters {
		res = append(res, LibvirtNode{Node: &p.Inventory.Masters[i], IsMaster: true})
	}
	for i := range p.Inventory.Clients {
		res = append(res, LibvirtNode{Node: &p.Inventory.Clients[i]})
	}
	return res
}

// validateLibvirtNodes checks the libvirt settings of the nodes: only a
// selected node may have them, with one of the two keys, and no two VM
// hosts migrate over the same address.
func (p *DeploymentPlan) validateLibvirtNodes() []error {
	var errs []error
	addresses := map[netip.Addr]string{}
	for _, n := range p.libvirtInventory() {
		l := n.Node.Libvirt
		if l == nil {
			continue
		}
		name := placeOf(n.Node, NodeKey(n.Node))
		if !p.LibvirtSelects(n.Node, n.IsMaster) {
			errs = append(errs, fmt.Errorf("node %s has libvirt settings but libvirt does not select it", name))
			continue
		}
		if l.MigrationInterface != "" && l.MigrationAddress != "" {
			errs = append(errs, fmt.Errorf("node %s: set migration_interface or migration_address, not both", name))
			continue
		}
		if l.MigrationInterface != "" && !libvirtInterfaceRe.MatchString(l.MigrationInterface) {
			errs = append(errs, fmt.Errorf("node %s: libvirt.migration_interface %q is not an interface name",
				name, l.MigrationInterface))
		}
		if l.MigrationAddress == "" {
			continue
		}
		addr, err := netip.ParseAddr(l.MigrationAddress)
		if err != nil {
			errs = append(errs, fmt.Errorf("node %s: libvirt.migration_address %q is not an IP address", name, l.MigrationAddress))
			continue
		}
		if other, ok := addresses[addr]; ok {
			errs = append(errs, fmt.Errorf("nodes %s and %s have the same migration address %s", other, name, addr))
			continue
		}
		addresses[addr] = name
	}
	return errs
}

// libvirtWarnings are the findings about the libvirt block that do not
// refuse the plan.
func (p *DeploymentPlan) libvirtWarnings() []string {
	c := p.Libvirt
	if c == nil {
		return nil
	}
	var res []string
	nodes := p.LibvirtNodes()
	if len(nodes) == 0 {
		res = append(res, "libvirt selects no node")
	}
	if c.MigrationOn() {
		lo, hi := c.MigrationPorts()
		if len(nodes) < 2 {
			res = append(res, "libvirt: migration needs two VM hosts, the block selects fewer")
		}
		if !p.Tuning.ApplyFirewallRules {
			res = append(res, fmt.Sprintf("libvirt: tuning.apply_firewall_rules is false: open %d/tcp and %d-%d/tcp between the VM hosts yourself",
				LibvirtTLSPort, lo, hi))
		}
		if p.Tuning.Firewall == nil || !p.Tuning.Firewall.DefaultDeny {
			res = append(res, fmt.Sprintf("libvirt: the libvirt rules allow the other VM hosts, but nothing denies other sources: "+
				"%d and %d-%d are open to anyone who reaches the hosts unless tuning.firewall.default_deny is on or another firewall denies them",
				LibvirtTLSPort, lo, hi))
		}
	}
	if c.Development && !c.EnableCRB && (p.HostPackages == nil || p.HostPackages.Dnf == nil) {
		res = append(res, "libvirt: on the RHEL family libvirt-devel needs the CRB repository: set enable_crb or enable it yourself")
	}
	return res
}
