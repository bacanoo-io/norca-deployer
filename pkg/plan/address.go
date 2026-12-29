// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"cmp"
	"fmt"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

// The address of a node in the network of the cluster. A plan can tell it in four ways, and the
// first one that is there counts:
//
//  1. cluster_address of the node
//  2. cluster_interface of the node: the address on that network card
//  3. the keys of network for the cards of all nodes: interface_prefix, interface_suffix, vpn
//  4. host of the node
//
// AddressCard has this order, and nothing else decides it.

// clusterInterfaceKey is the key of NodeConfig.ClusterInterface.
const clusterInterfaceKey = "cluster_interface"

// Card is a network card of a node by its name.
type Card struct {
	// Name is the exact name. Without one the name begins with Prefix, or ends with Suffix.
	Name, Prefix, Suffix string
	// Required: the plan names the card of this node (cluster_interface), so a run stops if the
	// machine does not have it. A card of the keys of network can come during the first apply.
	Required bool
}

// Matches says whether a card has this name. The names are texts, and never patterns.
func (c Card) Matches(name string) bool {
	switch {
	case c.Name != "":
		return name == c.Name
	case c.Prefix != "":
		return strings.HasPrefix(name, c.Prefix)
	default:
		return c.Suffix != "" && strings.HasSuffix(name, c.Suffix)
	}
}

// String is the name for a message: wg0, wg* or *vpn.
func (c Card) String() string {
	switch {
	case c.Name != "":
		return c.Name
	case c.Prefix != "":
		return c.Prefix + "*"
	case c.Suffix != "":
		return "*" + c.Suffix
	}
	return ""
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

// checkEmptyCard refuses a cluster_interface that is written and empty: the node would take
// another address without a word. A decoded plan does not show that, so the readers of YAML and
// HCL ask here, with the value that a variable gave. at is the place of the key.
func checkEmptyCard(key string, value any, at string) error {
	if n, ok := value.(*yaml.Node); ok {
		if n = resolveNode(n); isNull(n) || n.Kind != yaml.ScalarNode {
			return nil
		}
		value = n.Value
	}
	if key != clusterInterfaceKey || value != "" {
		return nil
	}
	return fmt.Errorf("%s: is empty: name a network card, or leave the key out", at)
}
