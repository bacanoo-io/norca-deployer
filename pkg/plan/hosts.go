// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"fmt"
	"net/netip"
	"regexp"
	"strings"
)

// HostsConfig is the hosts section of a plan: names in /etc/hosts of the
// Linux nodes, in a section of their own that the deployer keeps. It is
// meant for a few names (the servers, a database, a mirror), not for every
// node of a large cluster, and it reaches no task with a network of its
// own (bridge mode), which gets an /etc/hosts of its allocation: names for
// those come from DNS. Windows nodes are left out.
type HostsConfig struct {
	// Servers adds the masters of the inventory: their hostname at the
	// address the other nodes reach them on (cluster_address, or host).
	Servers bool `yaml:"servers,omitempty" json:"servers,omitempty"`
	// Entries are names of other hosts.
	Entries []HostsEntry `yaml:"entries,omitempty" json:"entries,omitempty"`
}

// HostsEntry is one line of the section: an IP address and its names.
type HostsEntry struct {
	Address string   `yaml:"address" json:"address"`
	Names   []string `yaml:"names" json:"names"`
}

// hostNameRe is a host name of RFC 1123: labels of letters, digits and
// hyphens, not starting or ending with a hyphen, separated by dots.
var hostNameRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)

// HostsLines returns the lines of the section, "address name..." each: the
// servers first, in the order of the inventory, then the entries. None
// without the section.
func (p *DeploymentPlan) HostsLines() []string {
	h := p.Hosts
	if h == nil {
		return nil
	}
	var lines []string
	if h.Servers {
		for _, m := range p.Inventory.Masters {
			lines = append(lines, serverAddress(&m)+" "+m.Hostname)
		}
	}
	for _, e := range h.Entries {
		lines = append(lines, e.Address+" "+strings.Join(e.Names, " "))
	}
	return lines
}

// serverAddress is the address the other nodes reach a master on.
func serverAddress(m *NodeConfig) string {
	if m.ClusterAddress != "" {
		return m.ClusterAddress
	}
	return m.Host
}

// validateHostsSection checks the addresses and the names of the section; a name
// may stand on one line only.
func (p *DeploymentPlan) validateHostsSection() error {
	h := p.Hosts
	if h == nil {
		return nil
	}
	if !h.Servers && len(h.Entries) == 0 {
		return fmt.Errorf("hosts: set servers or entries")
	}
	seen := map[string]bool{}
	if h.Servers {
		for _, m := range p.Inventory.Masters {
			if m.Hostname == "" {
				return fmt.Errorf("hosts.servers: %s has no hostname", placeOf(&m, "master "+m.Host))
			}
			addr := serverAddress(&m)
			if _, err := netip.ParseAddr(addr); err != nil {
				return fmt.Errorf("hosts.servers: %s is reached by a name, not an IP address: give it cluster_address", placeOf(&m, "master "+addr))
			}
			if !hostNameRe.MatchString(m.Hostname) || len(m.Hostname) > 253 {
				return fmt.Errorf("hosts.servers: the hostname %q of %s is not a host name", m.Hostname, placeOf(&m, "master "+m.Host))
			}
			if seen[strings.ToLower(m.Hostname)] {
				return fmt.Errorf("hosts.servers: the hostname %q is given twice", m.Hostname)
			}
			seen[strings.ToLower(m.Hostname)] = true
		}
	}
	for i, e := range h.Entries {
		if _, err := netip.ParseAddr(e.Address); err != nil {
			return fmt.Errorf("hosts.entries[%d]: address %q is not an IP address", i, e.Address)
		}
		at := fmt.Sprintf("hosts.entries[%d] (%s)", i, e.Address)
		if len(e.Names) == 0 {
			return fmt.Errorf("%s: names is empty", at)
		}
		for _, n := range e.Names {
			if !hostNameRe.MatchString(n) || len(n) > 253 {
				return fmt.Errorf("%s: %q is not a host name", at, n)
			}
			if seen[strings.ToLower(n)] {
				return fmt.Errorf("%s: the name %q is given twice", at, n)
			}
			seen[strings.ToLower(n)] = true
		}
	}
	return nil
}
