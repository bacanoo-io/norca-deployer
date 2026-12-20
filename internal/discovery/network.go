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

// ResolveAdvertiseAddress produces the appropriate Nomad/Norca advertise expression based on configuration.
func ResolveAdvertiseAddress(netCfg *config.NetworkConfig, nodeHost string, port int) string {
	return net.JoinHostPort(ResolveNodeAddress(netCfg, nodeHost), strconv.Itoa(port))
}

// ResolveNodeAddress is the address of a node in the cluster network: a
// go-sockaddr template when an interface is matched, otherwise the node's
// cluster address. It is used for advertising and for binding.
//
// go-sockaddr's GetInterfaceIP takes an exact interface name, so prefix and
// suffix matches are expressed with GetAllInterfaces and a name regexp.
func ResolveNodeAddress(netCfg *config.NetworkConfig, nodeHost string) string {
	re, exact, ok := InterfaceSelector(netCfg)
	switch {
	case !ok:
		return nodeHost
	case exact != "":
		return fmt.Sprintf("{{ GetInterfaceIP %q }}", exact)
	}
	return interfaceRegexpTemplate(re)
}

// InterfaceSelector says which interface of a node holds its cluster
// address, as ResolveNodeAddress's template selects it: a regexp of the
// interface name (network.interface_prefix or interface_suffix, or those of
// the VPN), or the exact name (network.vpn.interface_name). ok is false when
// no interface is matched and the address is the one of the plan.
func InterfaceSelector(netCfg *config.NetworkConfig) (nameRegexp, exactName string, ok bool) {
	if netCfg.InterfacePrefix != "" {
		return "^" + regexp.QuoteMeta(netCfg.InterfacePrefix), "", true
	}
	if netCfg.InterfaceSuffix != "" {
		return regexp.QuoteMeta(netCfg.InterfaceSuffix) + "$", "", true
	}
	if v := netCfg.VPN; v != nil && v.Enabled {
		switch {
		case v.InterfacePrefix != "":
			return "^" + regexp.QuoteMeta(v.InterfacePrefix), "", true
		case v.InterfaceSuffix != "":
			return regexp.QuoteMeta(v.InterfaceSuffix) + "$", "", true
		case v.InterfaceName != "":
			return "", v.InterfaceName, true
		}
	}
	return "", "", false
}

// interfaceRegexpTemplate selects the first IPv4 address of the first
// interface whose name matches the regexp.
func interfaceRegexpTemplate(nameRegexp string) string {
	return fmt.Sprintf(`{{ GetAllInterfaces | include "name" %q | include "type" "IPv4" | exclude "flags" "loopback" | limit 1 | attr "address" }}`,
		nameRegexp)
}
