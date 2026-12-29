// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"encoding/json"
	"fmt"
	"maps"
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

// The name of a card can come from a variable of the plan, also in the defaults of an inventory
// directory. The rules for the name are those of a name in the plan.
func TestClusterInterface_Variable(t *testing.T) {
	const card = `"${var.card}"`
	yamlPlan := func(value string) string {
		return "variables: {card: " + value + "}\ninventory:\n  masters: [{host: 10.0.0.1, hostname: s1, cluster_interface: " + card + "}]\n" +
			"  clients: [{host: 10.0.0.2, hostname: c1, platform: windows, cluster_interface: \"Ethernet ${var.card}\"}]\n"
	}
	hclPlan := func(value string) string {
		return "variables {\n  card = " + value + "\n}\ninventory {\n  masters {\n    host = \"10.0.0.1\"\n    hostname = \"s1\"\n    cluster_interface = " + card + "\n  }\n" +
			"  clients {\n    host = \"10.0.0.2\"\n    hostname = \"c1\"\n    platform = \"windows\"\n    cluster_interface = \"Ethernet ${var.card}\"\n  }\n}\n"
	}
	names := func(p *DeploymentPlan) []string {
		var res []string
		for _, n := range slices.Concat(p.Inventory.Masters, p.Inventory.Clients) {
			c, _ := p.AddressCard(&n)
			res = append(res, fmt.Sprintf("%s %t", c, c.Required))
		}
		return res
	}
	for format, plan := range map[Format]func(string) string{FormatYAML: yamlPlan, FormatHCL: hclPlan} {
		for value, want := range map[string][]string{`"wg0"`: {"wg0 true", "Ethernet wg0 true"}, "2": {"2 true", "Ethernet 2 true"}} {
			if got := names(mustParse(t, format, plan(value))); !slices.Equal(got, want) {
				t.Errorf("%s, the variable %s: %q, want %q", format, value, got, want)
			}
		}
		for value, want := range map[string]string{
			`""`: "cluster_interface: is empty: name a network card", `"wg/0"`: "must be the exact name of a network card", `["wg0"]`: "cluster_interface",
		} {
			if _, err := Parse([]byte(plan(value)), format, ""); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s, the variable %s: error %v, want %q", format, value, err, want)
			}
		}
	}

	for _, defaults := range []map[string]string{
		{"inventory/defaults.yaml": "node: {cluster_interface: " + card + "}\nclients: {cluster_interface: \"${var.card}-c\"}\n"},
		{"inventory/defaults.hcl": "node {\n  cluster_interface = " + card + "\n}\nclients {\n  cluster_interface = \"${var.card}-c\"\n}\n"},
	} {
		load := func(value string) (*DeploymentPlan, error) {
			files := map[string]string{
				"us-east/cluster.hcl":          "variables {\n  card = " + value + "\n}\n" + dirPlan,
				"inventory/us-east/nodes.yaml": "masters: [{host: 10.0.0.1, hostname: s1}]\nclients: [{host: 10.0.0.2, hostname: c1}]\n",
			}
			maps.Copy(files, defaults)
			return loadDir(t, files)
		}
		plan, err := load(`"wg0"`)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := names(plan), []string{"wg0 true", "wg0-c true"}; !slices.Equal(got, want) {
			t.Errorf("defaults: %q, want %q", got, want)
		}
		if _, err := load(`""`); err == nil || !strings.Contains(err.Error(), "cluster_interface: is empty") || !strings.Contains(err.Error(), "defaults.") {
			t.Errorf("defaults with an empty variable: %v", err)
		}
	}
}

// An empty name is refused in each format, also without a variable. null is no value, as for all
// other keys.
func TestClusterInterface_EmptyInEachFormat(t *testing.T) {
	const is = "inventory.masters[0].cluster_interface: is empty"
	for _, tt := range []struct {
		format Format
		plan   string
		empty  bool
	}{
		{FormatYAML, "inventory: {masters: [{host: 10.0.0.1, cluster_interface: ''}]}\n", true},
		{FormatYAML, "inventory: {masters: [{host: 10.0.0.1, cluster_interface: null}]}\n", false},
		{FormatYAML, "inventory:\n  masters:\n    - host: 10.0.0.1\n      cluster_interface:\n", false},
		{FormatYAML, "inventory: {masters: [{host: 10.0.0.1, <<: {cluster_interface: ''}}]}\n", true},
		{FormatYAML, "metadata: {name: &no ''}\ninventory: {masters: [{host: 10.0.0.1, cluster_interface: *no}]}\n", true},
		{FormatJSON, `{"inventory": {"masters": [{"host": "10.0.0.1", "cluster_interface": ""}]}}`, true},
		{FormatHCL, "inventory {\n  masters {\n    host = \"10.0.0.1\"\n    cluster_interface = \"\"\n  }\n}\n", true},
	} {
		_, err := Parse([]byte(tt.plan), tt.format, "")
		if tt.empty != (err != nil) || err != nil && !strings.Contains(err.Error(), is) {
			t.Errorf("%s: error %v in\n%s", tt.format, err, tt.plan)
		}
	}
}

// The address that a run reads is no key of a plan, and no variable gives it.
func TestFoundAddress_NoKeyOfPlan(t *testing.T) {
	for _, key := range []string{"found_address", "FoundAddress", "foundaddress", "-"} {
		for format, plan := range map[Format]string{
			FormatYAML: "variables: {FoundAddress: 10.8.0.9}\ninventory: {masters: [{host: 10.0.0.1, hostname: s1, \"" + key + "\": \"${var.FoundAddress}\"}]}\n",
			FormatHCL: "variables {\n  FoundAddress = \"10.8.0.9\"\n}\ninventory {\n  masters {\n    host = \"10.0.0.1\"\n    hostname = \"s1\"\n    \"" + key +
				"\" = \"${var.FoundAddress}\"\n  }\n}\n",
		} {
			if _, err := Parse([]byte(plan), format, ""); err == nil || !strings.Contains(err.Error(), "unknown key") {
				t.Errorf("%s, %s: error %v", format, key, err)
			}
		}
		files := map[string]string{"inventory/us-east/defaults.yaml": "node: {\"" + key + "\": 10.8.0.9}\n",
			"inventory/us-east/nodes.yaml": "masters: [{host: 10.0.0.1, hostname: s1}]\n"}
		if _, err := loadDir(t, files); err == nil || !strings.Contains(err.Error(), "unknown key") {
			t.Errorf("%s in the defaults: error %v", key, err)
		}
	}
	p := mustParse(t, FormatYAML, "variables: {FoundAddress: 10.8.0.9, found_address: 10.8.0.9}\ninventory: {masters: [{host: 10.0.0.1, hostname: s1, cluster_interface: wg0}]}\n")
	if n := p.Inventory.Masters[0]; n.FoundAddress != "" || n.Address() != "10.0.0.1" {
		t.Errorf("the node has the address %q", n.FoundAddress)
	}
}

// Without the line of the next key, YAML reads its text as a part of the name. So the error shows
// a name only when it has the signs of one.
func TestClusterInterface_ErrorShowsNoOtherText(t *testing.T) {
	for _, tt := range []struct{ value, shown string }{
		{"wg0\n        ssh_password Zq7", notShown}, {`"wg0 Zq7"`, notShown}, {`"Zq7!/x"`, notShown}, {`"eth0/1"`, `"eth0/1"`},
	} {
		for _, key := range []string{"cluster_interface", `"cluster_interface"`} {
			_, err := Parse([]byte("inventory:\n  masters:\n    - host: 10.0.0.1\n      "+key+": "+tt.value+"\n"), FormatYAML, "")
			if err == nil || strings.Contains(err.Error(), "Zq7") || !strings.Contains(err.Error(), "cluster_interface "+tt.shown+" must be") {
				t.Errorf("%q: error %v", tt.value, err)
			}
		}
	}
}
