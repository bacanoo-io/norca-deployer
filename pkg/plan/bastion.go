// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// BastionConfig is a machine with SSH through which the deployer reaches
// nodes that are not open to it. A node names it in connection.bastion. The
// deployer logs in to the bastion and opens the connection to the node from
// there, or it connects to a port that the bastion forwards to the node
// (connection.forward_port). It does not log in for the second way, which
// needs nothing but the host.
//
// The keys mean what those of a connection mean, for the bastion itself.
type BastionConfig struct {
	Name             string `yaml:"name" json:"name"`
	Host             string `yaml:"host" json:"host"`
	SSHPort          int    `yaml:"ssh_port,omitempty" json:"ssh_port,omitempty"`
	SSHUser          string `yaml:"ssh_user,omitempty" json:"ssh_user,omitempty"`
	SSHKeyPath       string `yaml:"ssh_key_path,omitempty" json:"ssh_key_path,omitempty"`
	SSHPrivateKey    string `yaml:"ssh_private_key,omitempty" json:"ssh_private_key,omitempty"`
	SSHKeyPassphrase string `yaml:"ssh_key_passphrase,omitempty" json:"ssh_key_passphrase,omitempty"`
	SSHPassword      string `yaml:"ssh_password,omitempty" json:"ssh_password,omitempty"`
	HostKeyChecking  string `yaml:"host_key_checking,omitempty" json:"host_key_checking,omitempty"`
	KnownHostsFile   string `yaml:"known_hosts_file,omitempty" json:"known_hosts_file,omitempty"`

	// Source is the file and entry of a bastion from inventory.dir, as that
	// of a node (NodeConfig.Source).
	Source string `yaml:"-" json:"-"`
}

// LabelledBlock marks bastions "name" { ... } in HCL.
func (BastionConfig) LabelledBlock() {}

// hasCredentials reports whether the bastion has something to log in with.
func (b *BastionConfig) hasCredentials() bool {
	return b.SSHKeyPath != "" || b.SSHPrivateKey != "" || b.SSHPassword != ""
}

func (b *BastionConfig) setDefaults() {
	if b.SSHPort == 0 {
		b.SSHPort = 22
	}

	if b.HostKeyChecking == "" {
		b.HostKeyChecking = HostKeyTOFU
	}
}

// BastionOf returns the bastion through which a connection goes: nil for a
// direct one, and an error for a name that the inventory does not have.
func (p *DeploymentPlan) BastionOf(c *ConnectionConfig) (*BastionConfig, error) {
	if c.Bastion == nil || *c.Bastion == "" {
		return nil, nil
	}

	names := make([]string, 0, len(p.Inventory.Bastions))

	for i := range p.Inventory.Bastions {
		b := &p.Inventory.Bastions[i]
		if b.Name == *c.Bastion {
			return b, nil
		}

		names = append(names, shownName(b.Name))
	}

	has := "none"
	if len(names) > 0 {
		has = strings.Join(names, ", ")
	}

	return nil, fmt.Errorf("connection.bastion %s is not in inventory.bastions (it has %s)", shownName(*c.Bastion), has)
}

// ForwardedAddr is the address that a bastion forwards to the node of a
// connection, "" for a connection that takes no such port. Two nodes with
// the same one would be one machine.
func (p *DeploymentPlan) ForwardedAddr(c *ConnectionConfig) string {
	b, err := p.BastionOf(c)
	if err != nil || b == nil || c.ForwardPort == 0 {
		return ""
	}

	return net.JoinHostPort(hostSpelling(b.Host), strconv.Itoa(c.ForwardPort))
}

// ReachedAt is the address that the deployer connects to for a node: the port
// that a bastion forwards, or the host and SSH port of a direct node. Two
// nodes with the same one are one machine. It is "" for a local node, and for
// one in a tunnel, whose address counts in the network of its bastion.
func (p *DeploymentPlan) ReachedAt(n *NodeConfig) string {
	c := &n.Connection
	if addr := p.ForwardedAddr(c); addr != "" {
		return addr
	}

	if strings.EqualFold(c.Mode, "local") || c.Bastion != nil && *c.Bastion != "" || n.Host == "" {
		return ""
	}

	return net.JoinHostPort(hostSpelling(n.Host), strconv.Itoa(c.SSHPort))
}

// CheckForwardedAddr refuses a forwarded address that is the SSH port of a
// bastion: it leads to the bastion, not to a node. A bastion with a host alone
// says nothing about its SSH port. It may be a router, and port 22 of it may
// lead to a node.
func (p *DeploymentPlan) CheckForwardedAddr(addr string) error {
	for i := range p.Inventory.Bastions {
		b := &p.Inventory.Bastions[i]
		if b.SSHUser == "" && b.SSHPort == 22 {
			continue
		}

		if net.JoinHostPort(hostSpelling(b.Host), strconv.Itoa(b.SSHPort)) == addr {
			return fmt.Errorf("%s is the SSH port of the bastion %s itself: correct connection.forward_port", addr, b.Name)
		}
	}

	return nil
}

// reached are the addresses that the nodes of a plan are reached at.
type reached map[string]reachedNode

type reachedNode struct {
	what      string
	forwarded bool
}

// add notes the address of a node, or says which node has it already. Two
// direct nodes with one host are found by their names (nodeKeys).
func (r reached) add(p *DeploymentPlan, what string, n *NodeConfig, leaving bool) error {
	addr, forwarded := p.ReachedAt(n), p.ForwardedAddr(&n.Connection) != ""
	// The SSH port of a direct node that leaves may still come from the list
	// of installed nodes. The engine checks the whole.
	if addr == "" || leaving && !forwarded {
		return nil
	}

	if forwarded {
		if err := p.CheckForwardedAddr(addr); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
	}

	prev, ok := r[addr]

	switch {
	case !ok:
		r[addr] = reachedNode{what, forwarded}
	case forwarded && prev.forwarded:
		return fmt.Errorf("%s: the bastion %s forwards the port %d (%s) to one node, and %s has it too",
			what, *n.Connection.Bastion, n.Connection.ForwardPort, addr, prev.what)
	case forwarded:
		return fmt.Errorf("%s: %s is the SSH address of %s: correct connection.forward_port", what, addr, prev.what)
	case prev.forwarded:
		return fmt.Errorf("%s: its SSH address %s is the port that a bastion forwards to %s: correct connection.forward_port there",
			what, addr, prev.what)
	}

	return nil
}

// ValidateBastionOf checks the way of a connection to its node: the bastion
// is there, the keys fit together, and the bastion has what a login needs
// when the way needs one.
func (p *DeploymentPlan) ValidateBastionOf(c *ConnectionConfig) error {
	if err := p.validateBastionKeys(c); err != nil {
		return err
	}

	b, err := p.BastionOf(c)
	if err != nil {
		return err
	}

	if b == nil {
		if c.ForwardPort != 0 {
			return errPortWithoutBastion
		}

		return nil
	}

	if c.ForwardPort != 0 {
		return nil // no login to the bastion
	}

	var missing string

	switch {
	case b.SSHUser == "":
		missing = "ssh_user"
	case !b.hasCredentials():
		missing = "ssh_key_path, ssh_private_key or ssh_password"
	default:
		return nil
	}

	return fmt.Errorf("the deployer logs in to the bastion %s for this node, and it has no %s "+
		"(only a node with connection.forward_port needs no login)", b.Name, missing)
}

var errPortWithoutBastion = errors.New("connection.forward_port is a port of a bastion: set connection.bastion too")

// validateBastionKeys checks what a connection says about its bastion, and
// not what it leaves out: a decommission entry takes that from the installed
// node.
func (p *DeploymentPlan) validateBastionKeys(c *ConnectionConfig) error {
	if c.ForwardPort < 0 || c.ForwardPort > 65535 {
		return fmt.Errorf("connection.forward_port %d must be between 1 and 65535", c.ForwardPort)
	}

	b, err := p.BastionOf(c)

	switch {
	case err != nil:
		return err
	case b != nil && strings.EqualFold(c.Mode, "local"):
		return fmt.Errorf("connection.bastion %q cannot be used with mode local, which makes no connection "+
			"(bastion = \"\" takes the one of the defaults away)", b.Name)
	case b == nil && c.Bastion != nil && c.ForwardPort != 0:
		return errPortWithoutBastion
	}

	return nil
}

// validateBastions checks the bastions themselves. What a login needs is
// checked with the nodes that need one (ValidateBastionOf).
func (p *DeploymentPlan) validateBastions() error {
	seen := map[string]string{}

	for i := range p.Inventory.Bastions {
		b := &p.Inventory.Bastions[i]

		place := b.Source
		if place == "" {
			place = fmt.Sprintf("bastions[%d]", i)
		}

		if b.Name == "" {
			return fmt.Errorf("%s: 'name' field is required", place)
		}

		what := withName(place, b.Name)

		if prev, ok := seen[b.Name]; ok {
			return fmt.Errorf("%s: the name is given twice, also by %s", what, prev)
		}

		seen[b.Name] = place

		if b.Host == "" {
			return fmt.Errorf("%s: 'host' field is required", what)
		}

		if b.SSHPort < 1 || b.SSHPort > 65535 {
			return fmt.Errorf("%s: ssh_port %d must be between 1 and 65535", what, b.SSHPort)
		}

		switch b.HostKeyChecking {
		case HostKeyTOFU, HostKeyStrict, HostKeyOff:
		default:
			return fmt.Errorf("%s: host_key_checking %s must be tofu, strict or off", what, shownName(b.HostKeyChecking))
		}
	}

	return nil
}

// addBastions adds the bastions of a file of the inventory directory.
// nodeDefaults is what the defaults say about every node of the region.
//
// A bastion without credentials takes the login key of the nodes from there,
// so one key for all machines is written once. It does not take their
// password: a key is not shown to the machine that it opens, a password is.
func (r *inventoryReader) addBastions(file string, doc, nodeDefaults *yaml.Node) error {
	var nodes struct {
		Connection ConnectionConfig `yaml:"connection"`
	}
	if err := decodeMerged(nodeDefaults, &nodes); err != nil {
		return fmt.Errorf("%s: the defaults of the nodes: %w", r.shown(), err)
	}

	for i, item := range itemsOf(doc, "bastions") {
		r.rewritePaths(file, item, bastionPaths)

		b := BastionConfig{Source: r.entry(file, "bastions", i)}
		if err := decodeMerged(item, &b); err != nil {
			return fmt.Errorf("%s: %w", b.Source, err)
		}

		if !b.hasCredentials() {
			b.SSHKeyPath, b.SSHPrivateKey = nodes.Connection.SSHKeyPath, nodes.Connection.SSHPrivateKey
			if b.hasCredentials() && b.SSHKeyPassphrase == "" {
				b.SSHKeyPassphrase = nodes.Connection.SSHKeyPassphrase
			}
		}

		r.plan.Inventory.Bastions = append(r.plan.Inventory.Bastions, b)
	}

	return nil
}

// bastionPaths are the keys of a bastion that name a file of the operator
// machine.
var bastionPaths = [][]string{{"ssh_key_path"}, {"known_hosts_file"}}
