// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package discovery

import (
	"fmt"
	"net"
	"regexp"
	"strconv"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// ResolveAdvertiseAddress is ResolveNodeAddress with a port, as the agent takes it.
func ResolveAdvertiseAddress(plan *config.DeploymentPlan, node *config.NodeConfig, port int) string {
	addr := ResolveNodeAddress(plan, node)
	if _, ok := plan.AddressCard(node); ok {
		// It is an IPv4 address in the end. A name with a colon would get brackets.
		return addr + ":" + strconv.Itoa(port)
	}
	return net.JoinHostPort(addr, strconv.Itoa(port))
}

// ResolveNodeAddress is the address of a node in the cluster network for the configuration of its
// own agent: a go-sockaddr template when the address is on a network card, so that the agent finds
// a new one by itself, and otherwise the address of the plan. It is used for advertising and for
// binding. All other places take NodeConfig.Address.
func ResolveNodeAddress(plan *config.DeploymentPlan, node *config.NodeConfig) string {
	if card, ok := plan.AddressCard(node); ok {
		return cardTemplate(card)
	}
	return node.Address()
}

// cardTemplate takes the first IPv4 address of the first card that fits, in the order of the
// system. The deployer picks the same one (internal/engine), so the two change together. Each
// network has an exclude of its own: go-sockaddr adds an address once for each network of a list
// that does not have it.
func cardTemplate(card config.Card) string {
	name := "^" + regexp.QuoteMeta(card.Name) + "$"
	switch {
	case card.Name != "":
	case card.Prefix != "":
		name = "^" + regexp.QuoteMeta(card.Prefix)
	default:
		name = regexp.QuoteMeta(card.Suffix) + "$"
	}
	return fmt.Sprintf(`{{ GetAllInterfaces | include "name" %q | include "type" "IPv4" | exclude "network" "127.0.0.0/8" | `+
		`exclude "network" "169.254.0.0/16" | limit 1 | attr "address" }}`, name)
}
