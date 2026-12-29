// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A node has its address from the first of four sources: cluster_address, cluster_interface, the
// keys of network, host. Each pair of them is a plan here, in both formats.
func TestAddressCard_Order(t *testing.T) {
	const (
		clusterAddress = iota
		clusterInterface
		networkKeys
		none
	)
	sources := []struct {
		name    string
		node    string // of the node, in YAML
		network string
		address string
		card    string
	}{
		clusterAddress:   {name: "cluster_address", node: ", cluster_address: 10.9.0.1", address: "10.9.0.1"},
		clusterInterface: {name: "cluster_interface", node: ", cluster_interface: wg0", address: "10.0.0.1", card: "wg0"},
		networkKeys:      {name: "network", network: "network: {interface_prefix: tun}\n", address: "10.0.0.1", card: "tun*"},
		none:             {name: "host", address: "10.0.0.1"},
	}
	for i, first := range sources {
		for _, second := range sources[i:] {
			t.Run(first.name+" and "+second.name, func(t *testing.T) {
				node, network := first.node, first.network
				if second.name != first.name {
					node, network = node+second.node, network+second.network
				}
				plan := parsePlan(t, network+"inventory:\n  masters:\n    - {host: 10.0.0.1, hostname: s1"+node+"}\n")
				n := &plan.Inventory.Masters[0]
				card, ok := plan.AddressCard(n)
				if got := card.String(); ok != (first.card != "") || ok && got != first.card {
					t.Errorf("the card is %q, %t, want %q", got, ok, first.card)
				}
				if card.Required != (first.name == "cluster_interface") {
					t.Errorf("Required is %t", card.Required)
				}
				if got := n.Address(); got != first.address {
					t.Errorf("before the card is read the address is %s, want %s", got, first.address)
				}
				n.FoundAddress = "10.8.0.1"
				want := "10.8.0.1"
				if first.name == "cluster_address" {
					want = "10.9.0.1"
				}
				if got := n.Address(); got != want {
					t.Errorf("after the card was read the address is %s, want %s", got, want)
				}
			})
		}
	}
}

func parsePlan(t *testing.T, text string) *DeploymentPlan {
	t.Helper()
	plan, err := Parse([]byte(text), FormatYAML, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

// The keys of network come in their own order.
func TestAddressCard_NetworkKeys(t *testing.T) {
	all := NetworkConfig{InterfacePrefix: "a", InterfaceSuffix: "b",
		VPN: &VPNConfig{Enabled: true, InterfacePrefix: "c", InterfaceSuffix: "d", InterfaceName: "e"}}
	for _, step := range []struct {
		want string
		drop func()
	}{
		{"a*", func() { all.InterfacePrefix = "" }},
		{"*b", func() { all.InterfaceSuffix = "" }},
		{"c*", func() { all.VPN.InterfacePrefix = "" }},
		{"*d", func() { all.VPN.InterfaceSuffix = "" }},
		{"e", func() { all.VPN.Enabled = false }},
		{"", func() {}},
	} {
		card, ok := (&DeploymentPlan{Network: all}).AddressCard(&NodeConfig{Host: "10.0.0.1"})
		if ok != (step.want != "") || ok && card.String() != step.want {
			t.Errorf("the card is %q, %t, want %q", card, ok, step.want)
		}
		if card.Required {
			t.Errorf("%s: a card of network must not stop a run", card)
		}
		step.drop()
	}
}

func TestCard_Matches(t *testing.T) {
	for _, tt := range []struct {
		card Card
		fits []string
		not  []string
	}{
		{Card{Name: "wg0"}, []string{"wg0"}, []string{"wg01", "awg0", "wg", "WG0", "wg0 ", ""}},
		{Card{Name: "eth0.100"}, []string{"eth0.100"}, []string{"eth0x100"}},
		{Card{Name: "br:1"}, []string{"br:1"}, []string{"br"}},
		{Card{Name: "Ethernet 2"}, []string{"Ethernet 2"}, []string{"Ethernet", "Ethernet  2"}},
		{Card{Name: "vEthernet (a+b)"}, []string{"vEthernet (a+b)"}, []string{"vEthernet aab"}},
		{Card{Name: "w.*"}, []string{"w.*"}, []string{"wg0"}},
		{Card{Prefix: "wg"}, []string{"wg", "wg0", "wg01"}, []string{"awg0"}},
		{Card{Prefix: "w."}, []string{"w.0"}, []string{"wg0"}},
		{Card{Suffix: ".vpn"}, []string{"a.vpn", ".vpn"}, []string{"avpn", "a.vpn0"}},
		{Card{}, nil, []string{"wg0", ""}},
	} {
		for _, name := range slices.Concat(tt.fits, tt.not) {
			if got, want := tt.card.Matches(name), slices.Contains(tt.fits, name); got != want {
				t.Errorf("%+v.Matches(%q) = %t", tt.card, name, got)
			}
		}
	}
}

// The address that was read is in no file and no output of the plan.
func TestFoundAddress_NotWritten(t *testing.T) {
	n := NodeConfig{Host: "10.0.0.1", ClusterInterface: "wg0", FoundAddress: "10.8.0.1"}
	for name, marshal := range map[string]func(any) ([]byte, error){"yaml": yaml.Marshal, "json": json.Marshal} {
		data, err := marshal(n)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "10.8.0.1") || !strings.Contains(string(data), "wg0") {
			t.Errorf("%s: %s", name, data)
		}
	}
}

func TestClusterInterface_Names(t *testing.T) {
	const refused = "must be the exact name of a network card"
	for _, tt := range []struct {
		value    string // in YAML
		platform string
		err      string
	}{
		{value: "wg0"}, {value: "eth0.100"}, {value: "'br:1'"}, {value: "vmbr0"}, {value: "'0'"},
		{value: "Ethernet 2", platform: "windows"}, {value: "vEthernet (a+b)", platform: "windows"},
		{value: "Ethernet 2", err: refused}, {value: `"wg0\t"`, err: refused},
		{value: `""`, err: "cluster_interface: is empty"}, {value: "''", platform: "windows", err: "cluster_interface: is empty"},
		{value: `"  "`, err: refused}, {value: `"  "`, platform: "windows", err: refused},
		{value: `" wg0"`, err: refused}, {value: `"Ethernet 2 "`, platform: "windows", err: refused},
		{value: `"wg0\n"`, err: refused}, {value: `"a\nb"`, platform: "windows", err: refused}, {value: `"a\rb"`, platform: "windows", err: refused},
		{value: "a/b", err: refused}, {value: "a/b", platform: "windows", err: refused},
		{value: `"a\u0007"`, err: refused}, {value: `"a\u007f"`, platform: "windows", err: refused},
		{value: `"a\u00a0b"`, platform: "windows", err: refused}, {value: `"a\u2028b"`, platform: "windows", err: refused},
	} {
		for _, role := range []string{RoleMaster, RoleClient} {
			t.Run(fmt.Sprintf("%s %s %s", role, tt.platform, tt.value), func(t *testing.T) {
				node := "- {host: 10.0.0.2, hostname: n2, cluster_interface: " + tt.value
				if tt.platform != "" {
					node += ", platform: " + tt.platform
				}
				text := "inventory:\n  masters:\n    - {host: 10.0.0.1, hostname: s1}\n"
				if role == RoleClient {
					text += "  clients:\n"
				}
				_, err := Parse([]byte(text+"    "+node+"}\n"), FormatYAML, t.TempDir())
				if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
					t.Errorf("error %v, want %q", err, tt.err)
				}
				if tt.err != "" && err != nil && !strings.Contains(err.Error(), "cluster_interface") {
					t.Errorf("the error does not name the key: %v", err)
				}
			})
		}
	}
}

// cluster_interface may stand in the defaults of an inventory directory. The node has the last
// word, and so has a cluster_address.
func TestClusterInterface_InventoryDefaults(t *testing.T) {
	files := map[string]string{
		"inventory/us-east/defaults.hcl": "node {\n  cluster_interface = \"wg0\"\n}\n" +
			"clients {\n  cluster_interface = \"wg1\"\n}\n",
		"inventory/us-east/nodes.hcl": `
masters {
  hostname = "s1"
  host     = "server-1.example.com"
}
masters {
  hostname        = "s2"
  host            = "server-2.example.com"
  cluster_address = "10.9.0.2"
}
clients {
  hostname = "c1"
  host     = "client-1.example.com"
}
clients {
  hostname          = "c2"
  host              = "client-2.example.com"
  cluster_interface = "eth0"
}
`,
	}
	plan := mustLoadDir(t, files)
	var got []string
	for _, n := range slices.Concat(plan.Inventory.Masters, plan.Inventory.Clients) {
		card, ok := plan.AddressCard(&n)
		got = append(got, fmt.Sprintf("%s %s %t", n.Hostname, card, ok))
	}
	if want := []string{"s1 wg0 true", "s2  false", "c1 wg1 true", "c2 eth0 true"}; !slices.Equal(got, want) {
		t.Errorf("the nodes have %q, want %q", got, want)
	}

	files["inventory/us-east/defaults.hcl"] = "node {\n  cluster_interface = \"\"\n}\n"
	if _, err := loadDir(t, files); err == nil || !strings.Contains(err.Error(), "cluster_interface: is empty") || !strings.Contains(err.Error(), "defaults.hcl") {
		t.Errorf("an empty name in defaults: %v", err)
	}
}

// A node with a card may have a name in host: the address is on the card. Without one the errors
// name both keys that help.
func TestClusterInterface_NameInHost(t *testing.T) {
	const listens = "the agent listens on its cluster address"
	for _, tt := range []struct {
		name, top, node, err string
	}{
		{"no card", "", "", listens},
		{"a card", "", ", cluster_interface: wg0", ""},
		{"a card of network", "network: {interface_suffix: vpn}\n", "", ""},
		{"a card of network, and a name in cluster_address", "network: {interface_suffix: vpn}\n", ", cluster_address: s1.example.com", listens},
		{"a card, and a name in cluster_address", "", ", cluster_interface: wg0, cluster_address: s1.example.com", listens},
		{"hosts.servers without a card", "network: {bind_address: 0.0.0.0}\nhosts: {servers: true}\n", "", "hosts.servers: "},
		{"hosts.servers with a card", "hosts: {servers: true}\n", ", cluster_interface: wg0", ""},
		{"hosts.servers with a card of network", "network: {interface_prefix: wg}\nhosts: {servers: true}\n", "", ""},
		{"hosts.servers with a name in cluster_address", "network: {bind_address: 0.0.0.0, interface_prefix: wg}\nhosts: {servers: true}\n",
			", cluster_address: s1.example.com", "hosts.servers: "},
		{"libvirt with a card", "libvirt:\n  migration: {enabled: true}\n", ", cluster_interface: wg0", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte("metadata: {name: prod}\n"+tt.top+"inventory:\n  masters:\n    - {host: server-1.example.com, hostname: s1"+tt.node+"}\n"), FormatYAML, t.TempDir())
			if tt.err == "" {
				if err != nil {
					t.Error(err)
				}
				return
			}
			if err == nil {
				t.Fatal("no error")
			}
			for _, want := range []string{tt.err, "cluster_address", "cluster_interface"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the error does not say %q: %v", want, err)
				}
			}
		})
	}
}
