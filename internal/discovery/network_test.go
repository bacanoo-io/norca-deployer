// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package discovery

import (
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// template is that of a card whose name fits the regular expression, which stands in it with
// the escapes of a Go string.
func template(re string) string {
	return `{{ GetAllInterfaces | include "name" "` + re + `" | include "type" "IPv4" | exclude "network" "127.0.0.0/8" | ` +
		`exclude "network" "169.254.0.0/16" | limit 1 | attr "address" }}`
}

// Each pair of the four sources of an address: the first one counts.
func TestResolveNodeAddress_Order(t *testing.T) {
	sources := []struct {
		name string
		set  func(*config.DeploymentPlan, *config.NodeConfig)
		want string
	}{
		{"cluster_address", func(_ *config.DeploymentPlan, n *config.NodeConfig) { n.ClusterAddress = "10.9.0.1" }, "10.9.0.1"},
		{"cluster_interface", func(_ *config.DeploymentPlan, n *config.NodeConfig) { n.ClusterInterface = "wg0" }, template("^wg0$")},
		{"network", func(p *config.DeploymentPlan, _ *config.NodeConfig) { p.Network.InterfacePrefix = "tun" }, template("^tun")},
		{"host", func(*config.DeploymentPlan, *config.NodeConfig) {}, "10.0.0.1"},
	}
	for i, first := range sources {
		for _, second := range sources[i:] {
			plan, node := &config.DeploymentPlan{}, &config.NodeConfig{Host: "10.0.0.1"}
			first.set(plan, node)
			second.set(plan, node)
			for _, found := range []string{"", "10.8.0.1"} { // the agent gets the template all the same
				want := first.want
				if first.name == "host" && found != "" {
					continue // nothing is read there
				}
				node.FoundAddress = found
				if got := ResolveNodeAddress(plan, node); got != want {
					t.Errorf("%s and %s:\n got  %s\n want %s", first.name, second.name, got, want)
				}
				if got := ResolveAdvertiseAddress(plan, node, 4647); got != want+":4647" {
					t.Errorf("%s and %s, with the port:\n got  %s\n want %s", first.name, second.name, got, want)
				}
			}
		}
	}
}

// The name of a card is a text in the template and never a pattern, and a port comes after the
// template without brackets.
func TestResolveAdvertiseAddress_Card(t *testing.T) {
	vpn := func(v config.VPNConfig) config.NetworkConfig {
		v.Enabled = true
		return config.NetworkConfig{VPN: &v}
	}
	for _, tt := range []struct {
		name string
		card string // cluster_interface
		cfg  config.NetworkConfig
		want string
	}{
		{name: "prefix", cfg: config.NetworkConfig{InterfacePrefix: "wg"}, want: "^wg"},
		{name: "suffix", cfg: config.NetworkConfig{InterfaceSuffix: ".vpn"}, want: `\\.vpn$`},
		{name: "prefix of the VPN", cfg: vpn(config.VPNConfig{InterfacePrefix: "w+"}), want: `^w\\+`},
		{name: "suffix of the VPN", cfg: vpn(config.VPNConfig{InterfaceSuffix: "0"}), want: "0$"},
		{name: "exact name of the VPN", cfg: vpn(config.VPNConfig{InterfaceName: "wg0"}), want: "^wg0$"},
		{name: "a dot", card: "eth0.100", want: `^eth0\\.100$`},
		{name: "a colon", card: "br:1", want: "^br:1$"},
		{name: "a space and signs", card: "vEthernet (a+b)", want: `^vEthernet \\(a\\+b\\)$`},
		{name: "a quote and braces", card: `a"}}b`, want: `^a\"\\}\\}b$`},
	} {
		plan, node := &config.DeploymentPlan{Network: tt.cfg}, &config.NodeConfig{Host: "10.0.0.1", ClusterInterface: tt.card}
		if got, want := ResolveAdvertiseAddress(plan, node, 4647), template(tt.want)+":4647"; got != want {
			t.Errorf("%s:\n got  %s\n want %s", tt.name, got, want)
		}
	}
}

// An IPv6 cluster address is bracketed before its port: "fd00::10:4647"
// is another address (doc/errors.md 3.7).
func TestResolveAdvertiseAddressIPv6(t *testing.T) {
	if got := ResolveAdvertiseAddress(&config.DeploymentPlan{}, &config.NodeConfig{Host: "fd00::10"}, 4647); got != "[fd00::10]:4647" {
		t.Fatalf("got %s", got)
	}
}
