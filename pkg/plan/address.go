// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"cmp"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

// The address of a node in the network of the cluster. A plan can tell it in four ways, and the
// first one that is there counts:
//
//  1. cluster_address of the node
//  2. cluster_interface of the node: the address on that network card, or
//     cluster_network: the one of the machine that is in that range
//  3. the keys of network for all nodes: cluster_network, or one of interface_prefix,
//     interface_suffix and vpn
//  4. host of the node
//
// AddressCard has this order, and nothing else decides it.

// The keys of NodeConfig.ClusterInterface and NodeConfig.ClusterNetwork. One place of a plan has only
// one of them, and a later place of an inventory directory replaces both (mergeNodes).
const (
	clusterInterfaceKey = "cluster_interface"
	clusterNetworkKey   = "cluster_network"
)

// Card is the network card with the address of a node, by its name or by the range of the address.
type Card struct {
	// Name is the exact name. Without one the name begins with Prefix, or ends with Suffix.
	Name, Prefix, Suffix string
	// Network is the range of the address. The card can have any name then but that of a bridge for
	// containers (ContainerBridges), and only one card may have an address there.
	Network netip.Prefix
	// Required: a run stops if the machine does not have it. It is so for the card of this node
	// (cluster_interface) and for a range, as no script of a plan makes that network. A card of the
	// other keys of network can come during the first apply.
	Required bool
}

// ContainerBridges is a regular expression for the names of the cards that Docker and the client of Norca make
// for containers. Their addresses are the same on many machines, and lead no other machine to this one, so a
// range leaves these cards out. The agent does it with the same expression (discovery.cardTemplate), and the
// script of a scaled machine with patterns of the shell (machine_install.sh.tmpl).
const ContainerBridges = `^(docker0|docker_gwbridge|nomad|br-[0-9a-f]{12})$`

var containerBridges = regexp.MustCompile(ContainerBridges)

// LeavesOut says whether an address is in the range of the card and does not count, as it is on a bridge for
// containers.
func (c Card) LeavesOut(name string, addr netip.Addr) bool {
	return c.Network.IsValid() && c.Network.Contains(addr) && containerBridges.MatchString(name)
}

// Matches says whether an address of a card can be the one of the node. The names are texts, and
// never patterns.
func (c Card) Matches(name string, addr netip.Addr) bool {
	switch {
	case c.Network.IsValid():
		return c.Network.Contains(addr) && !c.LeavesOut(name, addr)
	case c.Name != "":
		return name == c.Name
	case c.Prefix != "":
		return strings.HasPrefix(name, c.Prefix)
	default:
		return c.Suffix != "" && strings.HasSuffix(name, c.Suffix)
	}
}

// String is the name or the range for a message: wg0, wg*, *vpn or 10.8.0.0/16.
func (c Card) String() string {
	switch {
	case c.Network.IsValid():
		return c.Network.String()
	case c.Name != "":
		return c.Name
	case c.Prefix != "":
		return c.Prefix + "*"
	case c.Suffix != "":
		return "*" + c.Suffix
	}
	return ""
}

// Place says in a message where the address is: "on its network card wg0" or "in the network 10.8.0.0/16".
func (c Card) Place() string {
	if c.Network.IsValid() {
		return "in the network " + c.String()
	}
	return "on its network card " + c.String()
}

// AddressCard says which card has the address of n. ok is false when the plan tells the address
// itself, with cluster_address or host.
func (p *DeploymentPlan) AddressCard(n *NodeConfig) (card Card, ok bool) {
	net := &p.Network
	switch v := net.VPN; {
	case n.ClusterAddress != "":
		return Card{}, false
	case n.ClusterInterface != "":
		return Card{Name: n.ClusterInterface, Required: true}, true
	case n.ClusterNetwork != "":
		return networkCard(n.ClusterNetwork), true
	case net.ClusterNetwork != "":
		return networkCard(net.ClusterNetwork), true
	case net.InterfacePrefix != "":
		return Card{Prefix: net.InterfacePrefix}, true
	case net.InterfaceSuffix != "":
		return Card{Suffix: net.InterfaceSuffix}, true
	case v == nil || !v.Enabled:
		return Card{}, false
	case v.InterfacePrefix != "":
		return Card{Prefix: v.InterfacePrefix}, true
	case v.InterfaceSuffix != "":
		return Card{Suffix: v.InterfaceSuffix}, true
	default:
		return Card{Name: v.InterfaceName}, v.InterfaceName != ""
	}
}

func networkCard(network string) Card {
	prefix, _ := netip.ParsePrefix(network) // Validate refuses what is none
	return Card{Network: prefix, Required: true}
}

// Address is the address on which the other nodes reach n: cluster_address, the one that this run
// read on its card, or host.
func (n *NodeConfig) Address() string { return cmp.Or(n.ClusterAddress, n.FoundAddress, n.Host) }

// validateClusterInterface checks the name of a card. It is compared as it is, so a name that no
// card can have is refused here, and not looked for on the machine.
func validateClusterInterface(n *NodeConfig) error {
	name := n.ClusterInterface
	windows := strings.EqualFold(n.Platform, "windows")
	bad := func(r rune) bool {
		return r == '/' || unicode.IsControl(r) || unicode.IsSpace(r) && (r != ' ' || !windows)
	}
	if strings.TrimSpace(name) != name || strings.ContainsFunc(name, bad) {
		return fmt.Errorf("%s %s must be the exact name of a network card, such as wg0: "+
			"without '/', a line break or a control character, and with a space only inside a name on Windows", clusterInterfaceKey, shownName(name))
	}
	return nil
}

// validateClusterNetwork checks the way to the address of a node by a range.
func validateClusterNetwork(n *NodeConfig) error {
	if n.ClusterNetwork != "" && n.ClusterInterface != "" {
		return fmt.Errorf("has %s and %s. Both tell the address of the node: leave one of them out", clusterInterfaceKey, clusterNetworkKey)
	}
	return checkRange(n.ClusterNetwork)
}

// validateClusterNetwork checks the way to the addresses of all nodes by a range.
func (c *NetworkConfig) validateClusterNetwork() error {
	if c.ClusterNetwork == "" {
		return nil
	}
	others := []struct{ key, value string }{{"interface_prefix", c.InterfacePrefix}, {"interface_suffix", c.InterfaceSuffix}}
	if v := c.VPN; v != nil && v.Enabled {
		others = append(others, []struct{ key, value string }{
			{"vpn.interface_prefix", v.InterfacePrefix}, {"vpn.interface_suffix", v.InterfaceSuffix}, {"vpn.interface_name", v.InterfaceName}}...)
	}
	for _, other := range others {
		if other.value != "" {
			return fmt.Errorf("network.%s and network.%s both tell the address of all nodes: leave one of them out", clusterNetworkKey, other.key)
		}
	}
	if err := checkRange(c.ClusterNetwork); err != nil {
		return fmt.Errorf("network.%w", err)
	}
	return nil
}

// checkRange checks the range of the cluster network. The deployer and the agent look for an IPv4 address
// in it that other machines can use.
func checkRange(value string) error {
	if value == "" {
		return nil
	}
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%s %s "+format, slices.Concat([]any{clusterNetworkKey, shownName(value)}, args)...)
	}
	network, err := netip.ParsePrefix(value)
	switch {
	case err != nil:
		return bad("must be the IPv4 range of the cluster network, such as 10.8.0.0/16")
	case !network.Addr().Is4():
		return bad("is an IPv6 range, and the nodes of a %s have IPv4 addresses", clusterNetworkKey)
	case network.Bits() == 0:
		return bad("has every address. Write the range of the cluster network, such as 10.8.0.0/16")
	case network != network.Masked():
		return bad("has bits set behind the prefix. The range is %s", network.Masked())
	case network.Addr().IsLoopback() || network.Bits() >= 16 && network.Addr().IsLinkLocalUnicast():
		return bad("has only addresses that no other machine can use")
	}
	return nil
}

// checkOneCard refuses a file of defaults with both keys for the card, also in two of its blocks.
func checkOneCard(defaults *yaml.Node) error {
	place := func(key string) string {
		for _, block := range []string{"node", "masters", "clients"} {
			if !isNull(childOf(defaults, block, key)) {
				return block + "." + key
			}
		}
		return ""
	}
	if card, network := place(clusterInterfaceKey), place(clusterNetworkKey); card != "" && network != "" {
		return fmt.Errorf("%s and %s: both tell the address of a node, and one file of defaults can have only one of the two keys. "+
			"A node can have the other one", card, network)
	}
	return nil
}

// mergeNodes merges the keys of nodes, the later ones on top. cluster_interface and cluster_network
// replace each other, as each of them tells the address. res is a copy at each step (mergeDocuments).
func mergeNodes(docs ...*yaml.Node) *yaml.Node {
	var res *yaml.Node
	for _, doc := range docs {
		if res != nil && (!isNull(childOf(doc, clusterInterfaceKey)) || !isNull(childOf(doc, clusterNetworkKey))) {
			for _, key := range []string{clusterInterfaceKey, clusterNetworkKey} {
				if i := keyIndex(res, key); i >= 0 {
					res.Content = slices.Delete(res.Content, i, i+2)
				}
			}
		}
		res = mergeDocuments(res, doc)
	}
	return res
}

// checkEmptyCard refuses a cluster_interface or a cluster_network that is written and empty: the node would take
// another address without a word. A decoded plan does not show that, so the readers of YAML and
// HCL ask here, with the value that a variable gave. at is the place of the key.
func checkEmptyCard(key string, value any, at string) error {
	if n, ok := value.(*yaml.Node); ok {
		if n = resolveNode(n); isNull(n) || n.Kind != yaml.ScalarNode {
			return nil
		}
		value = n.Value
	}
	what := map[string]string{clusterInterfaceKey: "name a network card", clusterNetworkKey: "write the range of the cluster network"}[key]
	if what == "" || value != "" {
		return nil
	}
	return fmt.Errorf("%s: is empty: %s, or leave the key out", at, what)
}
