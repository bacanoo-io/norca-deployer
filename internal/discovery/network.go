// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package discovery

import (
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// ResolveAdvertiseAddress is ResolveNodeAddress with a port, as the agent takes it.
func ResolveAdvertiseAddress(plan *config.DeploymentPlan, node *config.NodeConfig, port int) string {
	if card, ok := plan.AddressCard(node); ok {
		// It is an IPv4 address in the end. A name with a colon would get brackets.
		return cardTemplate(card, ":"+strconv.Itoa(port))
	}
	return net.JoinHostPort(node.Address(), strconv.Itoa(port))
}

// ResolveNodeAddress is the address of a node in the cluster network for the configuration of its
// own agent: a go-sockaddr template when the address is on a network card, so that the agent finds
// a new one by itself, and otherwise the address of the plan. It is used for advertising and for
// binding. All other places take NodeConfig.Address.
func ResolveNodeAddress(plan *config.DeploymentPlan, node *config.NodeConfig) string {
	if card, ok := plan.AddressCard(node); ok {
		return cardTemplate(card, "")
	}
	return node.Address()
}

// cardTemplate takes the first IPv4 address of the first card that fits, or the first one in the range
// of the cluster network that is not on a bridge for containers, in the order of the system, with port
// behind it. The deployer picks the same one (internal/engine), so the two change together. Each network has
// an exclude of its own: go-sockaddr adds an address once for each network of a list that does not have it.
//
// If the run stops without the card or the network, the agent stops too: the template then gives a sentence.
// It is no address, so the error of the agent has it. With an empty result a client would start with a wrong
// address. The keys of network that name a card have no sentence, as the run goes on with host for them.
func cardTemplate(card config.Card, port string) string {
	by, name, without := "name", "^"+regexp.QuoteMeta(card.Name)+"$", ""
	switch {
	case card.Network.IsValid():
		by, name = "address", networkPattern(card.Network)
		without = fmt.Sprintf(`exclude "name" %q | `, config.ContainerBridges)
	case card.Name != "":
	case card.Prefix != "":
		name = "^" + regexp.QuoteMeta(card.Prefix)
	default:
		name = regexp.QuoteMeta(card.Suffix) + "$"
	}
	address := fmt.Sprintf(`GetAllInterfaces | include %q %q | include "type" "IPv4" | exclude "network" "127.0.0.0/8" | `+
		`exclude "network" "169.254.0.0/16" | %slimit 1 | attr "address"`, by, name, without)
	if !card.Required {
		return "{{ " + address + " }}" + port
	}
	where := "in the network " + card.String()
	if !card.Network.IsValid() {
		where = fmt.Sprintf("on the network card {{ %q }}", card.Name) // a name can have braces
	}
	return fmt.Sprintf(`{{ with %s }}{{ . }}%s{{ else }}this machine has no address %s{{ end }}`, address, port, where)
}

// networkPattern is a regular expression for the addresses of a range. The "network" of go-sockaddr is no
// help: it leaves out an address on a card whose own network is larger than the range, as 10.8.0.11/8 for
// 10.8.0.0/16. go-sockaddr writes an address with the bits of its card (10.8.0.11/24), or alone.
func networkPattern(network netip.Prefix) string {
	var b strings.Builder
	b.WriteByte('^')
	octets, bits := network.Addr().As4(), network.Bits()
	for i, octet := range octets {
		fixed := min(bits-8*i, 8) // the bits of this octet that the range tells
		if fixed <= 0 {
			break
		}
		if n := 1 << (8 - fixed); n == 1 {
			fmt.Fprintf(&b, "%d", octet)
		} else {
			values := make([]string, n)
			for j := range values {
				values[j] = strconv.Itoa(int(octet) + j)
			}
			b.WriteString("(" + strings.Join(values, "|") + ")")
		}
		if i < len(octets)-1 {
			b.WriteString(`\.`)
		} else {
			b.WriteString(`\b`)
		}
	}
	return b.String()
}
