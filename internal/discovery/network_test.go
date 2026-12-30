// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package discovery

import (
	"encoding/binary"
	"net/netip"
	"regexp"
	"strings"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// template is that of a card whose name fits the regular expression, which stands in it with
// the escapes of a Go string.
func template(re string) string {
	return `{{ GetAllInterfaces | include "name" "` + re + `" | include "type" "IPv4" | exclude "network" "127.0.0.0/8" | ` +
		`exclude "network" "169.254.0.0/16" | limit 1 | attr "address" }}`
}

// orSentence is a template that gives a sentence without an address. No agent takes it for one.
func orSentence(template, port, sentence string) string {
	pipe := strings.TrimSuffix(template, " }}")
	return strings.Replace(pipe, "{{ ", "{{ with ", 1) + " }}{{ . }}" + port + "{{ else }}this machine has no address " + sentence + "{{ end }}"
}

// rangeTemplate is that of the range 10.8.0.0/16. It leaves out the bridges for containers.
func rangeTemplate(port string) string {
	pipe := strings.Replace(template(`^10\\.8\\.`), `"name"`, `"address"`, 1)
	pipe = strings.Replace(pipe, " | limit 1", ` | exclude "name" "^(docker0|docker_gwbridge|nomad|br-[0-9a-f]{12})$" | limit 1`, 1)
	return orSentence(pipe, port, "in the network 10.8.0.0/16")
}

// cardTemplateOf is that of cluster_interface, for its name as a regular expression and as a text of Go.
func cardTemplateOf(re, quoted, port string) string {
	return orSentence(template(re), port, "on the network card {{ "+quoted+" }}")
}

// Each pair of the sources of an address: the first one counts.
func TestResolveNodeAddress_Order(t *testing.T) {
	sources := []struct {
		name string
		set  func(*config.DeploymentPlan, *config.NodeConfig)
		want string
	}{
		{"cluster_address", func(_ *config.DeploymentPlan, n *config.NodeConfig) { n.ClusterAddress = "10.9.0.1" }, "10.9.0.1"},
		{"cluster_interface", func(_ *config.DeploymentPlan, n *config.NodeConfig) { n.ClusterInterface = "wg0" }, cardTemplateOf("^wg0$", `"wg0"`, "")},
		{"cluster_network", func(_ *config.DeploymentPlan, n *config.NodeConfig) { n.ClusterNetwork = "10.8.0.0/16" }, rangeTemplate("")},
		{"network", func(p *config.DeploymentPlan, _ *config.NodeConfig) { p.Network.InterfacePrefix = "tun" }, template("^tun")},
		{"host", func(*config.DeploymentPlan, *config.NodeConfig) {}, "10.0.0.1"},
	}
	for i, first := range sources {
		for _, second := range sources[i:] {
			if first.name == "cluster_interface" && second.name == "cluster_network" {
				continue // refused in a plan
			}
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
				switch want += ":4647"; first.name {
				case "cluster_interface":
					want = cardTemplateOf("^wg0$", `"wg0"`, ":4647")
				case "cluster_network":
					want = rangeTemplate(":4647")
				}
				if got := ResolveAdvertiseAddress(plan, node, 4647); got != want {
					t.Errorf("%s and %s, with the port:\n got  %s\n want %s", first.name, second.name, got, want)
				}
			}
		}
	}
}

// The template for a range compares the address of a card, whatever the network of the card is. An include
// "network" of go-sockaddr would not find 10.8.0.11/8 in 10.8.0.0/16.
func TestNetworkPattern(t *testing.T) {
	for network, want := range map[string]string{
		"10.0.0.0/8":    `^10\.`,
		"10.8.0.0/16":   `^10\.8\.`,
		"10.8.0.0/24":   `^10\.8\.0\.`,
		"10.8.0.11/32":  `^10\.8\.0\.11\b`,
		"10.8.4.0/22":   `^10\.8\.(4|5|6|7)\.`,
		"10.8.0.248/30": `^10\.8\.0\.(248|249|250|251)\b`,
		"172.16.0.0/12": `^172\.(16|17|18|19|20|21|22|23|24|25|26|27|28|29|30|31)\.`,
		"10.8.0.10/31":  `^10\.8\.0\.(10|11)\b`,
	} {
		if got := networkPattern(netip.MustParsePrefix(network)); got != want {
			t.Errorf("%s: got %s, want %s", network, got, want)
		}
	}
	// It fits the same addresses as the range, as go-sockaddr writes them: with the bits of the network of
	// the card, or without them for a card with one address.
	for bits := 1; bits <= 32; bits++ {
		for _, text := range []string{"10.8.0.11", "192.168.129.2", "1.1.1.1", "110.108.100.250"} {
			network := netip.PrefixFrom(netip.MustParseAddr(text), bits).Masked()
			re := regexp.MustCompile(networkPattern(network))
			first := binary.BigEndian.Uint32(network.Addr().AsSlice())
			last := first | uint32(1<<(32-bits)-1)
			for _, at := range []uint32{first - 1, first, first + 1, last - 1, last, last + 1, first ^ 1<<31, last / 10, last * 10, first ^ 1<<8, last ^ 1<<16} {
				addr := netip.AddrFrom4([4]byte(binary.BigEndian.AppendUint32(nil, at)))
				for _, shown := range []string{addr.String(), addr.String() + "/8", addr.String() + "/24"} {
					if got, want := re.MatchString(shown), network.Contains(addr); got != want {
						t.Errorf("%s: %s fits %s: %t, want %t", network, re, shown, got, want)
					}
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
		// quoted is the name in the sentence of cluster_interface. The agent of the other keys gets no
		// sentence: the run goes on with host for them.
		quoted string
	}{
		{name: "prefix", cfg: config.NetworkConfig{InterfacePrefix: "wg"}, want: "^wg"},
		{name: "suffix", cfg: config.NetworkConfig{InterfaceSuffix: ".vpn"}, want: `\\.vpn$`},
		{name: "prefix of the VPN", cfg: vpn(config.VPNConfig{InterfacePrefix: "w+"}), want: `^w\\+`},
		{name: "suffix of the VPN", cfg: vpn(config.VPNConfig{InterfaceSuffix: "0"}), want: "0$"},
		{name: "exact name of the VPN", cfg: vpn(config.VPNConfig{InterfaceName: "wg0"}), want: "^wg0$"},
		{name: "a dot", card: "eth0.100", want: `^eth0\\.100$`, quoted: `"eth0.100"`},
		{name: "a colon", card: "br:1", want: "^br:1$", quoted: `"br:1"`},
		{name: "a space and signs", card: "vEthernet (a+b)", want: `^vEthernet \\(a\\+b\\)$`, quoted: `"vEthernet (a+b)"`},
		{name: "braces that open", card: `{{x{`, want: `^\\{\\{x\\{$`, quoted: `"{{x{"`},
		{name: "a quote and braces", card: `a"}}b`, want: `^a\"\\}\\}b$`, quoted: `"a\"}}b"`},
	} {
		plan, node := &config.DeploymentPlan{Network: tt.cfg}, &config.NodeConfig{Host: "10.0.0.1", ClusterInterface: tt.card}
		want := template(tt.want) + ":4647"
		if tt.quoted != "" {
			want = cardTemplateOf(tt.want, tt.quoted, ":4647")
		}
		if got := ResolveAdvertiseAddress(plan, node, 4647); got != want {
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
