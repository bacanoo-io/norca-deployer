// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// writeFiles writes files, by their path below a new directory, and returns
// the directory.
func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, text := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// dirPlan is the plan of us-east, whose nodes are in ../inventory.
const dirPlan = `
metadata {
  region = "us-east"
}
inventory {
  dir = "../inventory"
}
`

// loadDir loads the plan us-east/cluster.hcl of files; without one the plan
// is dirPlan.
func loadDir(t *testing.T, files map[string]string) (*DeploymentPlan, error) {
	t.Helper()
	all := map[string]string{"us-east/cluster.hcl": dirPlan}
	maps.Copy(all, files)
	return LoadFromFile(filepath.Join(writeFiles(t, all), "us-east", "cluster.hcl"))
}

func mustLoadDir(t *testing.T, files map[string]string) *DeploymentPlan {
	t.Helper()
	p, err := loadDir(t, files)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

const serverFile = "masters {\n  host = \"10.0.0.1\"\n}\n"

func TestInventoryDir_SamePlan(t *testing.T) {
	const clientDefaults = `
client_defaults {
  node_class = "std"
  meta {
    zone = "z1"
    rack = "r0"
  }
  drain_on_shutdown {
    deadline = "10m"
  }
  extra = "\n\n\tgc_interval = \"1m\"\n"
}
`
	const nodes = `
masters {
  host     = "10.0.0.1"
  hostname = "s1"
  connection {
    ssh_user = "deploy"
    become   = true
  }
  client_settings {
    drivers = ["exec"]
  }
}
masters {
  host     = "10.0.0.2"
  hostname = "s2"
  server_settings {
    role = "standby"
    extra {
      num_schedulers = 2
    }
  }
}
clients {
  host       = "10.0.0.3"
  hostname   = "w1"
  datacenter = "dc2"
  client_settings {
    meta {
      rack = "r1"
    }
    host_networks {
      name = "lan"
      cidr = "10.0.0.0/8"
    }
  }
}
clients {
  host = "10.0.0.4"
}
decommission {
  hostname       = "w9"
  drain_deadline = 30
}
`
	inPlan, err := Parse([]byte("metadata {\n  region = \"us-east\"\n}\n"+clientDefaults+"inventory {\n"+nodes+"}\n"), FormatHCL, "")
	if err != nil {
		t.Fatal(err)
	}
	inDir := mustLoadDir(t, map[string]string{
		"us-east/cluster.hcl":         dirPlan + clientDefaults,
		"inventory/us-east/nodes.hcl": nodes,
	})

	// As YAML, which has no difference between no list and an empty one.
	text := func(v any) string {
		t.Helper()
		data, err := yaml.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	got, want := inDir.Inventory, inPlan.Inventory
	got.Dir = ""
	if len(want.Masters) != 2 || len(want.Clients) != 2 || len(want.Decommission) != 1 {
		t.Fatalf("the plan with its nodes in it: %+v", want)
	}
	if text(got) != text(want) {
		t.Errorf("got\n%s\nwant\n%s", text(got), text(want))
	}
	if cs := got.Clients[0].ClientSettings; cs.Extra != "\n\n\tgc_interval = \"1m\"\n" || cs.Meta["zone"] != "z1" {
		t.Errorf("client_defaults: %+v", cs)
	}
}

// The files of a region are read in the order of their names, in any format,
// and every node knows its file and its place there.
func TestInventoryDir_Files(t *testing.T) {
	p := mustLoadDir(t, map[string]string{
		"inventory/us-east/c.hcl":  "clients {\n  host = \"10.0.1.1\"\n}\nclients {\n  host = \"10.0.1.2\"\n}\n",
		"inventory/us-east/b.YAML": "clients: [{host: 10.0.2.1}]\n",
		"inventory/us-east/a.json": `{"masters": [{"host": "10.0.0.1"}], "clients": [{"host": "10.0.3.1"}]}`,
		"inventory/us-east/d.yml":  "clients:\n  - &d {host: 10.0.4.1, datacenter: dc4}\n  - {<<: *d, host: 10.0.4.2}\n",
	})
	if got := p.Inventory.Masters[0].Source; got != "../inventory/us-east/a.json: masters[0]" {
		t.Errorf("source of the master: %q", got)
	}
	var got []string
	for _, c := range p.Inventory.Clients {
		got = append(got, c.Host+" "+c.Datacenter+" "+c.Source)
	}
	want := []string{
		"10.0.3.1  ../inventory/us-east/a.json: clients[0]",
		"10.0.2.1  ../inventory/us-east/b.YAML: clients[0]",
		"10.0.1.1  ../inventory/us-east/c.hcl: clients[0]",
		"10.0.1.2  ../inventory/us-east/c.hcl: clients[1]",
		"10.0.4.1 dc4 ../inventory/us-east/d.yml: clients[0]",
		"10.0.4.2 dc4 ../inventory/us-east/d.yml: clients[1]",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// One key in every layer: without the highest one the next one counts.
func TestInventoryDir_Order(t *testing.T) {
	class := func(name string) string { return "client_settings {\n node_class = \"" + name + "\"\n}\n" }

	for removed := range 5 {
		has := func(i int) bool { return i >= removed }
		files := map[string]string{"inventory/us-east/a.hcl": serverFile}

		node := "clients {\n  host = \"10.0.0.2\"\n"
		if has(0) {
			node += class("node")
		}
		files["inventory/us-east/nodes.hcl"] = node + "}\n"
		if has(1) {
			files["inventory/us-east/defaults.hcl"] = "clients {\n" + class("region") + "}\n"
		}
		if has(2) {
			files["inventory/defaults.yaml"] = "clients: {client_settings: {node_class: common}}\n"
		}
		plan := dirPlan
		if has(3) {
			plan += "client_defaults {\n  node_class = \"plan\"\n}\n"
		}
		files["us-east/cluster.hcl"] = plan

		want := []string{"node", "region", "common", "plan", ""}[removed]
		if got := mustLoadDir(t, files).Inventory.Clients[0].ClientSettings.NodeClass; got != want {
			t.Errorf("without %d layers: node_class %q, want %q", removed, got, want)
		}
	}

	// node takes no client_settings, so its two places have a key of theirs.
	want := []string{"dc-item", "dc-region-clients", "dc-region-node", "dc-common-clients", "dc-common-node", "dc1"}
	for removed := range want {
		pick := func(i int) string {
			if i < removed {
				return "{}"
			}
			return "{datacenter: " + want[i] + "}"
		}
		item := "{host: 10.0.0.2}"
		if removed == 0 {
			item = "{host: 10.0.0.2, datacenter: dc-item}"
		}
		p := mustLoadDir(t, map[string]string{
			"inventory/us-east/a.hcl":         serverFile,
			"inventory/us-east/nodes.yaml":    "clients: [" + item + "]\n",
			"inventory/us-east/defaults.yaml": "clients: " + pick(1) + "\nnode: " + pick(2) + "\n",
			"inventory/defaults.yaml":         "clients: " + pick(3) + "\nnode: " + pick(4) + "\nmasters: {datacenter: dc-masters}\n",
		})
		if got := p.NodeDatacenter(&p.Inventory.Clients[0]); got != want[removed] {
			t.Errorf("without %d layers: datacenter %q, want %q", removed, got, want[removed])
		}
	}
}

// Blocks and maps are joined, lists are replaced.
func TestInventoryDir_Merge(t *testing.T) {
	p := mustLoadDir(t, map[string]string{
		"us-east/cluster.hcl": dirPlan + "client_defaults {\n  meta {\n    a = \"plan\"\n    b = \"plan\"\n  }\n}\n",
		"inventory/defaults.hcl": "node {\n  connection {\n    ssh_user = \"deploy\"\n    ssh_port = 2222\n  }\n}\n" +
			"clients {\n  client_settings {\n    drivers = [\"docker\", \"java\"]\n    meta {\n      b = \"common\"\n    }\n  }\n}\n",
		"inventory/us-east/a.hcl": serverFile,
		"inventory/us-east/b.hcl": "clients {\n  host = \"10.0.0.2\"\n  connection {\n    ssh_port = 22022\n  }\n" +
			"  client_settings {\n    drivers = [\"exec\"]\n    meta {\n      c = \"node\"\n    }\n  }\n}\n",
	})
	c := p.Inventory.Clients[0]
	if c.Connection.SSHUser != "deploy" || c.Connection.SSHPort != 22022 || !slices.Equal(c.ClientSettings.Drivers, []string{"exec"}) ||
		!reflect.DeepEqual(c.ClientSettings.Meta, map[string]string{"a": "plan", "b": "common", "c": "node"}) {
		t.Errorf("connection %+v, settings %+v", c.Connection, c.ClientSettings)
	}
	if m := p.Inventory.Masters[0]; m.Connection.SSHUser != "deploy" || m.Connection.SSHPort != 2222 {
		t.Errorf("connection of the master %+v", m.Connection)
	}
}

func TestInventoryDir_WrittenFalse(t *testing.T) {
	const defaults = "client_defaults {\n  enable_raw_exec = true\n  gc_disk_usage_threshold = 70\n}\n"
	const node = "clients {\n  host = \"10.0.0.2\"\n  connection {\n    become = false\n  }\n" +
		"  client_settings {\n    enable_raw_exec = false\n    gc_disk_usage_threshold = 0\n    drivers = []\n  }\n}\n"

	c := mustLoadDir(t, map[string]string{
		"us-east/cluster.hcl":     dirPlan + defaults,
		"inventory/defaults.hcl":  "node {\n  connection {\n    become = true\n  }\n}\n",
		"inventory/us-east/a.hcl": serverFile + node + "clients {\n  host = \"10.0.0.3\"\n}\n",
	}).Inventory.Clients
	if c[0].Connection.Become || c[0].ClientSettings.EnableRawExec || c[0].ClientSettings.GCDiskUsageThreshold != 0 {
		t.Errorf("a written false or 0 does not count: %+v %+v", c[0].Connection, c[0].ClientSettings)
	}
	if !slices.Equal(c[0].ClientSettings.Drivers, DefaultDrivers()) {
		t.Errorf("the built-in defaults do not fill an empty list: %v", c[0].ClientSettings.Drivers)
	}
	if !c[1].Connection.Become || !c[1].ClientSettings.EnableRawExec || c[1].ClientSettings.GCDiskUsageThreshold != 70 {
		t.Errorf("the node without the keys: %+v %+v", c[1].Connection, c[1].ClientSettings)
	}

	// A plan with its nodes in it keeps its rule: true of either wins.
	p, err := Parse([]byte(defaults+"inventory {\n"+serverFile+node+"}\n"), FormatHCL, "")
	if err != nil {
		t.Fatal(err)
	}
	if cs := p.Inventory.Clients[0].ClientSettings; !cs.EnableRawExec || cs.GCDiskUsageThreshold != 70 {
		t.Errorf("the plan without dir changed: %+v", cs)
	}
}

func TestInventoryDir_ServersRunNoJobs(t *testing.T) {
	files := map[string]string{
		"us-east/cluster.hcl":        dirPlan + "client_defaults {\n  node_class = \"std\"\n  drain_on_shutdown {}\n}\n",
		"inventory/defaults.hcl":     "clients {\n  client_settings {\n    node_pool = \"general\"\n  }\n}\n",
		"inventory/us-east/a.yaml":   "masters:\n  - {host: 10.0.0.1}\n  - {host: 10.0.0.2, client_settings: null}\n  - {host: 10.0.0.3, client_settings: {}}\n",
		"inventory/us-east/web.yaml": "clients: [{host: 10.0.0.4}]\n",
	}
	p := mustLoadDir(t, files)
	m := p.Inventory.Masters
	if m[0].ClientSettings != nil || m[1].ClientSettings != nil {
		t.Errorf("a server became a client: %+v, %+v", m[0].ClientSettings, m[1].ClientSettings)
	}
	// A server that runs a client has client_defaults, without the drain.
	if cs := m[2].ClientSettings; cs == nil || cs.NodeClass != "std" || cs.NodePool != "" || cs.DrainOnShutdown != nil {
		t.Errorf("the server with client_settings: %+v", cs)
	}
	if cs := p.Inventory.Clients[0].ClientSettings; cs.NodeClass != "std" || cs.NodePool != "general" || cs.DrainOnShutdown == nil {
		t.Errorf("the client: %+v", cs)
	}

	// The defaults of the masters may say that all of them run jobs.
	files["inventory/us-east/defaults.hcl"] = "masters {\n  client_settings {}\n}\n"
	for i, m := range mustLoadDir(t, files).Inventory.Masters {
		if m.ClientSettings == nil || m.ClientSettings.NodeClass != "std" {
			t.Errorf("master %d: %+v", i, m.ClientSettings)
		}
	}
}

func TestInventoryDir_Errors(t *testing.T) {
	const region = "inventory/us-east/"
	node := func(block, body string) map[string]string {
		return map[string]string{region + "a.hcl": serverFile, region + "defaults.hcl": block + " {\n" + body + "\n}\n"}
	}
	inPlan := func(body string) map[string]string {
		return map[string]string{"us-east/cluster.hcl": strings.Replace(dirPlan, `"../inventory"`, "\"../inventory\"\n"+body, 1), region + "a.hcl": serverFile}
	}
	tests := []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{"dir and masters", inPlan("masters {\n host = \"10.0.0.9\"\n}"), []string{"inventory: ", "dir (../inventory) and masters", "not in both"}},
		{"dir and clients", inPlan("clients {\n host = \"10.0.0.9\"\n}"), []string{"dir (../inventory) and clients"}},
		{"dir and decommission", inPlan("decommission {\n hostname = \"w9\"\n}"), []string{"dir (../inventory) and decommission"}},
		{"dir and bastions", inPlan("bastions \"jump\" {\n host = \"192.0.2.1\"\n}"), []string{"dir (../inventory) and bastions", "not in both"}},
		{"no directory", map[string]string{}, []string{"inventory: ", filepath.Join("inventory")}},
		{"a directory in the home directory", map[string]string{"us-east/cluster.hcl": strings.Replace(dirPlan, `"../inventory"`, `"~/inventory"`, 1), region + "a.hcl": serverFile},
			[]string{"inventory: ~/inventory: ", "~ is not expanded in inventory.dir", "relative to the plan"}},
		{"no directory of the region", map[string]string{"inventory/us-west/a.hcl": serverFile, "inventory/eu-west/a.hcl": serverFile},
			[]string{`inventory: ../inventory has no directory for the region "us-east" (it has eu-west, us-west)`}},
		{"another case", map[string]string{"inventory/US-East/a.hcl": serverFile},
			[]string{`has no directory for the region "us-east" (it has US-East)`}},
		{"a file instead of the directory", map[string]string{"inventory/us-east": "x"}, []string{`"us-east" (it has no directory at all)`}},
		{"no region of the plan", map[string]string{"us-east/cluster.hcl": strings.Replace(dirPlan, "region", "name", 1), region + "a.hcl": serverFile},
			[]string{`no directory for the region "global" (it has us-east)`}},
		{"two defaults of the region", map[string]string{region + "a.hcl": serverFile, region + "defaults.hcl": "", region + "defaults.yaml": ""},
			[]string{"../inventory/us-east has defaults.hcl and defaults.yaml"}},
		{"two defaults of all regions", map[string]string{region + "a.hcl": serverFile, "inventory/defaults.json": "", "inventory/defaults.yml": ""},
			[]string{"../inventory has defaults.json and defaults.yml"}},
		{"defaults in another case", map[string]string{region + "a.hcl": serverFile, region + "Defaults.hcl": ""},
			[]string{"../inventory/us-east/Defaults.hcl: ", "lower case"}},
		{"a stray file", map[string]string{region + "a.hcl": serverFile, "inventory/web.hcl": ""},
			[]string{"../inventory/web.hcl: no plan reads a file here", "../inventory/us-east/web.hcl"}},
		{"a file in a subdirectory", map[string]string{region + "a.hcl": serverFile, region + "web/rack1/b.yaml": ""},
			[]string{"../inventory/us-east/web/rack1/b.yaml: ", "not read", "../inventory/us-east"}},
		{"client_settings in node", node("node", "client_settings {}"), []string{"../inventory/us-east/defaults.hcl: node.client_settings: "}},
		{"server_settings in node", node("node", "server_settings {\n log_level = \"DEBUG\"\n}"), []string{"../inventory/us-east/defaults.hcl: node.server_settings: "}},
		{"host in defaults", node("clients", "host = \"10.0.0.9\""), []string{"defaults.hcl: clients.host: belongs to one machine"}},
		{"empty host in defaults", node("node", "host = \"\""), []string{"defaults.hcl: node.host: belongs to one machine"}},
		{"hostname in defaults", node("masters", "hostname = \"s\""), []string{"defaults.hcl: masters.hostname: belongs to one machine"}},
		{"cluster_address in defaults", node("node", "cluster_address = \"10.0.0.9\""), []string{"defaults.hcl: node.cluster_address: belongs to one machine"}},
		{"migration_address in defaults", node("node", "libvirt {\n migration_address = \"10.0.0.9\"\n}"),
			[]string{"defaults.hcl: node.libvirt.migration_address: belongs to one machine"}},
		{"forward_port in defaults", node("clients", "connection {\n bastion = \"b\"\n forward_port = 2201\n}"),
			[]string{"defaults.hcl: clients.connection.forward_port: belongs to one machine"}},
		{"a bastion given twice", map[string]string{region + "a.hcl": serverFile + "bastions \"jump\" {\n  host = \"192.0.2.1\"\n}\n",
			"inventory/defaults.yaml": "bastions: [{name: jump, host: 192.0.2.2}]\n"},
			[]string{"../inventory/us-east/a.hcl: bastions[0] (jump): ", "../inventory/defaults.yaml: bastions[0]"}},
		{"an unknown key of a bastion", map[string]string{region + "a.hcl": serverFile + "bastions \"jump\" {\n  hots = \"192.0.2.1\"\n}\n"},
			[]string{"../inventory/us-east/a.hcl: ", `"hots"`}},
		{"an unknown bastion", node("node", "connection {\n bastion = \"b\"\n}"), []string{"../inventory/us-east/a.hcl: masters[0] (10.0.0.1): ", `connection.bastion "b"`}},
		{"decommission in defaults", node("decommission", "hostname = \"w9\""),
			[]string{`defaults.hcl: unknown key "decommission"`, "node, masters, clients"}},
		{"defaults given twice", map[string]string{region + "a.hcl": serverFile, region + "defaults.hcl": "clients {}\nclients {}\n"},
			[]string{"../inventory/us-east/defaults.hcl: clients: block given 2 times"}},
		{"an error in the defaults of all regions", map[string]string{region + "a.hcl": serverFile, "inventory/defaults.hcl": "nodes {}\n"},
			[]string{`../inventory/defaults.hcl: unknown key "nodes"`}},
		{"a host given twice", map[string]string{region + "a.hcl": serverFile, region + "b.yaml": "clients:\n  - host: 10.0.0.2\n  - host: 10.0.0.1\n"},
			[]string{"../inventory/us-east/b.yaml: clients[1] (10.0.0.1): ", "../inventory/us-east/a.hcl: masters[0] (10.0.0.1)"}},
		{"an unknown key, yaml", map[string]string{region + "a.yaml": "masters:\n  - host: 10.0.0.1\n    hostnam: s1\n"},
			[]string{"../inventory/us-east/a.yaml: masters[0] (line 3): ", `"hostnam"`}},
		{"an unknown key, hcl", map[string]string{region + "a.hcl": "masters {\n  hostnam = \"s1\"\n}\n"},
			[]string{"../inventory/us-east/a.hcl: masters[0]: ", `"hostnam"`}},
		{"dir in a file of the region", map[string]string{region + "a.hcl": "dir = \"x\"\n"}, []string{`a.hcl: unknown key "dir"`, "masters, clients, decommission"}},
		{"no host", map[string]string{region + "a.hcl": serverFile, region + "b.yaml": "clients:\n  - hostname: w1\n  -\n"},
			[]string{"../inventory/us-east/b.yaml: clients[0] (w1): 'host' field is required"}},
		{"a list item without anything", map[string]string{region + "a.hcl": serverFile, region + "b.yaml": "clients:\n  -\n"},
			[]string{"../inventory/us-east/b.yaml: clients[0]: 'host' field is required"}},
		{"no servers", map[string]string{region + "b.yaml": "clients: [{host: 10.0.0.2}]\n"},
			[]string{"at least one master", `no file of the region "us-east" in ../inventory has masters`}},
		{"a wrong value", map[string]string{region + "a.hcl": serverFile, region + "b.yaml": "clients: [{host: 10.0.0.2, platform: bsd}]\n"},
			[]string{`../inventory/us-east/b.yaml: clients[0] (10.0.0.2): platform "bsd"`}},
		{"a wrong setting", map[string]string{region + "a.hcl": serverFile, region + "b.yaml": "clients: [{host: 10.0.0.2, client_settings: {node_pool: all}}]\n"},
			[]string{`../inventory/us-east/b.yaml: clients[0] (10.0.0.2): node_pool "all"`}},
		{"a key that is not supported", map[string]string{region + "a.hcl": serverFile, region + "b.yaml": "clients: [{host: 10.0.0.2, client_settings: {cni_subnet: x}}]\n"},
			[]string{"../inventory/us-east/b.yaml: clients[0] (10.0.0.2): client_settings.cni_subnet is not supported"}},
		{"a drain on a server", map[string]string{region + "a.yaml": "masters: [{host: 10.0.0.1, client_settings: {drain_on_shutdown: {}}}]\n"},
			[]string{"../inventory/us-east/a.yaml: masters[0] (10.0.0.1): client_settings.drain_on_shutdown"}},
		{"a role that does not exist", map[string]string{region + "a.yaml": "masters: [{host: 10.0.0.1}, {host: 10.0.0.2, server_settings: {role: boss}}]\n"},
			[]string{`../inventory/us-east/a.yaml: masters[1] (10.0.0.2): role "boss"`}},
		{"a name for an address", map[string]string{region + "a.hcl": serverFile, region + "b.yaml": "clients: [{host: web.example.com}]\n"},
			[]string{"../inventory/us-east/b.yaml: clients[0] (web.example.com): the agent listens"}},
		{"a decommission entry", map[string]string{region + "a.hcl": serverFile, region + "b.yaml": "decommission: [{hostname: w1, role: boss}]\n"},
			[]string{`../inventory/us-east/b.yaml: decommission[0] (w1): role "boss"`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := loadDir(t, tt.files)
			if err == nil {
				t.Fatal("no error")
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q has no %q", err, w)
				}
			}
		})
	}
}

// The keys of the inventory block are few, and dir is easy to miss.
func TestInventory_UnknownKey(t *testing.T) {
	const keys = "(the keys of inventory are dir, masters, clients, decommission, bastions)"
	for _, tt := range []struct {
		name   string
		format Format
		text   string
		want   string
	}{
		{"hcl", FormatHCL, "inventory {\n  directory = \"../inventory\"\n}\n", `inventory: unknown key "directory" ` + keys},
		{"yaml", FormatYAML, "inventory:\n  directory: ../inventory\n", `inventory (line 2): unknown key "directory" ` + keys},
		{"json", FormatJSON, `{"inventory": {"directory": "../inventory"}}`, `inventory (line 1): unknown key "directory" ` + keys},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Parse([]byte(tt.text), tt.format, t.TempDir()); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want %q", err, tt.want)
			}
		})
	}
	// Below it, and in other blocks, the error stays short.
	_, err := Parse([]byte("inventory:\n  masters:\n    - hots: x\n"), FormatYAML, t.TempDir())
	if err == nil || strings.Contains(err.Error(), "the keys of") {
		t.Errorf("got %v", err)
	}
}

// client_defaults has a key that is refused: the error names it once, not
// for every node of the directory.
func TestInventoryDir_UnsupportedClientDefaults(t *testing.T) {
	_, err := loadDir(t, map[string]string{
		"us-east/cluster.hcl":     dirPlan + "client_defaults {\n  cni_subnet = \"10.1.0.0/16\"\n}\n",
		"inventory/us-east/a.hcl": serverFile + "clients {\n  host = \"10.0.0.2\"\n}\n",
	})
	if err == nil || strings.Count(err.Error(), "cni_subnet") != 1 || !strings.Contains(err.Error(), "client_defaults.cni_subnet") {
		t.Fatalf("got %v", err)
	}
}

func TestInventoryDir_OtherRegionsAreNotRead(t *testing.T) {
	p := mustLoadDir(t, map[string]string{
		"inventory/us-east/a.hcl":        serverFile,
		"inventory/eu-west/broken.hcl":   "masters {",
		"inventory/eu-west/defaults.hcl": "nonsense = 1\n",
		"inventory/eu-west/sub/a.hcl":    "",
	})
	if len(p.Inventory.Masters) != 1 || len(p.Inventory.Clients) != 0 {
		t.Errorf("inventory %+v", p.Inventory)
	}
}

func TestInventoryDir_Ignored(t *testing.T) {
	p := mustLoadDir(t, map[string]string{
		"inventory/README.md":                "text",
		"inventory/.hidden.hcl":              "broken {",
		"inventory/.git/config.yaml":         "a: [",
		"inventory/us-east/a.hcl":            serverFile,
		"inventory/us-east/README.md":        "text",
		"inventory/us-east/.hidden.hcl":      "broken {",
		"inventory/us-east/b.hcl.bak":        "broken {",
		"inventory/us-east/.old/b.hcl":       "broken {",
		"inventory/us-east/keys/id_ed25519":  "key",
		"inventory/us-east/keys/.cache.json": "broken",
	})
	if len(p.Inventory.Masters) != 1 || len(p.Inventory.Clients) != 0 {
		t.Errorf("inventory %+v", p.Inventory)
	}
}

func TestInventoryDir_EmptyFiles(t *testing.T) {
	p := mustLoadDir(t, map[string]string{
		"inventory/defaults.hcl":          "",
		"inventory/us-east/defaults.yaml": "# nothing yet\n",
		"inventory/us-east/a.hcl":         serverFile,
		"inventory/us-east/b.hcl":         "# clients {}\n",
		"inventory/us-east/c.yaml":        "",
		"inventory/us-east/d.yaml":        "clients:\n",
		"inventory/us-east/e.json":        "{}",
	})
	if len(p.Inventory.Masters) != 1 || len(p.Inventory.Clients) != 0 {
		t.Errorf("inventory %+v", p.Inventory)
	}
}

func TestInventoryDir_Paths(t *testing.T) {
	absolute := filepath.Join(t.TempDir(), "known_hosts")
	auth := "      driver_options: {docker: {auth: {config_file: docker/config.json}}}\n"
	files := map[string]string{
		"us-east/cluster.hcl":             dirPlan,
		"inventory/defaults.yaml":         "node: {connection: {ssh_key_path: keys/common, known_hosts_file: known_hosts}}\n",
		"inventory/us-east/defaults.yaml": "clients:\n  connection: {ssh_key_path: ../region}\n",
		"inventory/us-east/a.hcl":         serverFile,
		"inventory/us-east/b.yaml": "clients:\n" +
			"  - host: 10.0.0.2\n" +
			"  - host: 10.0.0.3\n    connection: {ssh_key_path: keys/web, known_hosts_file: \"~/.ssh/known_hosts\"}\n" +
			"  - host: 10.0.0.4\n    connection: {ssh_key_path: /etc/keys/id, known_hosts_file: '" + absolute + "'}\n" +
			"  - host: 10.0.0.5\n    connection: {ssh_key_path: 'C:\\keys\\id', known_hosts_file: \"\"}\n    client_settings:\n" + auth +
			"decommission:\n  - {hostname: w9, connection: {ssh_key_path: keys/old}}\n",
	}
	type paths struct{ key, hosts string }
	pathsOf := func(p *DeploymentPlan) []paths {
		var res []paths
		for _, n := range slices.Concat(p.Inventory.Masters, p.Inventory.Clients) {
			res = append(res, paths{n.Connection.SSHKeyPath, n.Connection.KnownHostsFile})
		}
		return append(res, paths{p.Inventory.Decommission[0].Connection.SSHKeyPath, ""})
	}
	want := []paths{
		{"../inventory/keys/common", "../inventory/known_hosts"},
		{"../inventory/region", "../inventory/known_hosts"},
		{"../inventory/us-east/keys/web", "~/.ssh/known_hosts"},
		{"/etc/keys/id", absolute},
		{`C:\keys\id`, ""},
		{"../inventory/us-east/keys/old", ""},
	}
	root := writeFiles(t, files)

	check := func(t *testing.T, path string) *DeploymentPlan {
		t.Helper()
		p, err := LoadFromFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := pathsOf(p); !slices.Equal(got, want) {
			t.Errorf("got  %q\nwant %q", got, want)
		}
		if got := p.Inventory.Clients[3].ClientSettings.DockerAuthFile(); got != "../inventory/us-east/docker/config.json" {
			t.Errorf("the credentials of docker: %q", got)
		}
		return p
	}
	t.Run("absolute path of the plan", func(t *testing.T) { check(t, filepath.Join(root, "us-east", "cluster.hcl")) })
	t.Run("from the directory of the plan", func(t *testing.T) {
		t.Chdir(filepath.Join(root, "us-east"))
		check(t, "cluster.hcl")
	})
	t.Run("from another directory", func(t *testing.T) {
		t.Chdir(root)
		p := check(t, filepath.Join("us-east", "cluster.hcl"))
		// The path leads to the file from there too.
		got := p.ResolveLocalPath(p.Inventory.Clients[1].Connection.SSHKeyPath)
		if wantFile := filepath.Join("inventory", "us-east", "keys", "web"); got != wantFile {
			t.Errorf("the key is %s, want %s", got, wantFile)
		}
	})

	// With an absolute dir the paths are relative to the plan too, so the
	// list of installed nodes holds in another checkout.
	t.Run("absolute dir", func(t *testing.T) {
		plan := strings.Replace(dirPlan, "../inventory", filepath.ToSlash(filepath.Join(root, "inventory")), 1)
		if err := os.WriteFile(filepath.Join(root, "us-east", "absolute.hcl"), []byte(plan), 0o600); err != nil {
			t.Fatal(err)
		}
		check(t, filepath.Join(root, "us-east", "absolute.hcl"))
		t.Chdir(root)
		p := check(t, filepath.Join("us-east", "absolute.hcl"))
		if got, want := p.Inventory.Masters[0].Source, filepath.ToSlash(filepath.Join(root, "inventory", "us-east", "a.hcl"))+": masters[0]"; got != want {
			t.Errorf("source %q, want %q", got, want)
		}
	})
}

// Between two drives there is no relative path: the path is absolute then.
func TestInventoryDir_PathsOnAnotherDrive(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("drives are of Windows")
	}
	r := &inventoryReader{plan: &DeploymentPlan{baseDir: `C:\plans\us-east`}, dir: `D:\inventory`}
	if got := r.planPath("us-east", `keys\web`); got != `D:\inventory\us-east\keys\web` {
		t.Errorf("got %q", got)
	}
}

// A link counts as what it leads to: a region or a file behind one is not
// left out.
func TestInventoryDir_Links(t *testing.T) {
	root := writeFiles(t, map[string]string{
		"us-east/cluster.hcl":  dirPlan,
		"shared/region/a.hcl":  serverFile,
		"shared/web.yaml":      "clients: [{host: 10.0.0.2}]\n",
		"shared/more/late.hcl": "",
		"inventory/README.md":  "",
	})
	link := func(to, at string) {
		t.Helper()
		if err := os.Symlink(filepath.Join(root, filepath.FromSlash(to)), filepath.Join(root, filepath.FromSlash(at))); err != nil {
			t.Skipf("no links here: %v", err)
		}
	}
	link("shared/region", "inventory/us-east")
	link("shared/web.yaml", "inventory/us-east/web.yaml")
	plan := filepath.Join(root, "us-east", "cluster.hcl")
	p, err := LoadFromFile(plan)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Inventory.Masters) != 1 || len(p.Inventory.Clients) != 1 {
		t.Fatalf("inventory %+v", p.Inventory)
	}

	link("shared/more", "inventory/us-east/more")
	if _, err := LoadFromFile(plan); err == nil || !strings.Contains(err.Error(), "../inventory/us-east/more/late.hcl: ") {
		t.Errorf("a file in a linked subdirectory: %v", err)
	}
}

// linkDir makes at a link to the directory to: a junction on Windows, which
// needs no rights there.
func linkDir(t *testing.T, to, at string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		if err := os.Symlink(to, at); err != nil {
			t.Fatal(err)
		}
		return
	}
	if out, err := exec.CommandContext(t.Context(), "cmd", "/c", "mklink", "/J", at, to).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v: %s", err, out)
	}
}

// The machines in a directory below the one of a region are not read, and
// that is said for every way that leads to them.
func TestInventoryDir_LinkedSubdirectory(t *testing.T) {
	type link struct{ to, at string }
	tests := []struct {
		name  string
		links []link
		file  string // the file the error names, "" for a plan that loads
	}{
		{"in the region", []link{{"other", "inventory/us-east/old"}}, "old/x.hcl"},
		{"in a subdirectory", []link{{"other", "inventory/us-east/notes/old"}}, "notes/old/x.hcl"},
		{"behind another link", []link{{"empty", "inventory/us-east/old"}, {"other", "empty/more"}}, "old/more/x.hcl"},
		{"to a directory without files", []link{{"empty", "inventory/us-east/old"}}, ""},
		{"to itself", []link{{"inventory/us-east/notes", "inventory/us-east/notes/again"}}, ""},
		{"to each other", []link{{"empty", "inventory/us-east/notes/a"}, {"inventory/us-east/notes", "empty/b"}}, ""},
		{"a cycle before the machines", []link{
			{"inventory/us-east/notes", "inventory/us-east/notes/again"},
			{"other", "inventory/us-east/notes/old"},
		}, "notes/old/x.hcl"},
		// Its files are the ones that are read.
		{"back to the region", []link{{"inventory/us-east", "inventory/us-east/notes/up"}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := writeFiles(t, map[string]string{
				"us-east/cluster.hcl":               dirPlan,
				"inventory/us-east/a.hcl":           serverFile,
				"inventory/us-east/notes/README.md": "",
				"other/x.hcl":                       "clients {\n  host = \"10.0.0.2\"\n}\n",
				"empty/README.md":                   "",
			})
			for _, l := range tt.links {
				linkDir(t, filepath.Join(root, filepath.FromSlash(l.to)), filepath.Join(root, filepath.FromSlash(l.at)))
			}
			p, err := LoadFromFile(filepath.Join(root, "us-east", "cluster.hcl"))
			if tt.file == "" {
				if err != nil {
					t.Fatal(err)
				}
				if len(p.Inventory.Masters) != 1 || len(p.Inventory.Clients) != 0 {
					t.Fatalf("inventory %+v", p.Inventory)
				}
				return
			}
			want := "../inventory/us-east/" + tt.file + ": a directory below the one of the region is not read"
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("got %v, want %q", err, want)
			}
		})
	}
}

// Nobody knows what is behind a link whose target cannot be reached, so its
// name does not matter: there may be machines.
func TestInventoryDir_BrokenLinks(t *testing.T) {
	tests := []struct {
		name, at string
		wantErr  bool
	}{
		{"in the region", "inventory/us-east/old", true},
		{"with the name of another file", "inventory/us-east/notes.txt", true},
		{"with the name of an inventory file", "inventory/us-east/gone.hcl", true},
		{"in a subdirectory", "inventory/us-east/notes/old", true},
		{"a name with a dot", "inventory/us-east/.old", false},
		// A fault of another region does not stop this one.
		{"another region", "inventory/eu-west", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := writeFiles(t, map[string]string{
				"us-east/cluster.hcl":               dirPlan,
				"inventory/us-east/a.hcl":           serverFile,
				"inventory/us-east/notes/README.md": "",
			})
			gone := filepath.Join(root, "gone")
			if err := os.Mkdir(gone, 0o755); err != nil {
				t.Fatal(err)
			}
			linkDir(t, gone, filepath.Join(root, filepath.FromSlash(tt.at)))
			if err := os.Remove(gone); err != nil {
				t.Fatal(err)
			}
			_, err := LoadFromFile(filepath.Join(root, "us-east", "cluster.hcl"))
			if !tt.wantErr {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			want := "../" + tt.at + ": the target of the link cannot be reached: "
			if err == nil || !strings.Contains(err.Error(), want) || !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("got %v, want %q and the reason", err, want)
			}
		})
	}
}

// What a missing permission hides is an error too, behind a link and in a
// subdirectory.
func TestInventoryDir_NoPermission(t *testing.T) {
	root := writeFiles(t, map[string]string{
		"us-east/cluster.hcl":           dirPlan,
		"inventory/us-east/a.hcl":       serverFile,
		"closed/machines/x.hcl":         "",
		"inventory/us-east/notes/x.txt": "",
	})
	closed, notes := filepath.Join(root, "closed"), filepath.Join(root, "inventory", "us-east", "notes")
	for _, dir := range []string{closed, notes} {
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	}
	if _, err := os.ReadDir(notes); err == nil {
		t.Skip("this user reads every directory")
	}
	plan := filepath.Join(root, "us-east", "cluster.hcl")
	_, err := LoadFromFile(plan)
	if err == nil || !strings.Contains(err.Error(), "../inventory/us-east/notes: ") || !errors.Is(err, fs.ErrPermission) {
		t.Errorf("a subdirectory: %v", err)
	}
	if err := os.Chmod(notes, 0o700); err != nil {
		t.Fatal(err)
	}
	linkDir(t, filepath.Join(closed, "machines"), filepath.Join(root, "inventory", "us-east", "old"))
	_, err = LoadFromFile(plan)
	if err == nil || !strings.Contains(err.Error(), "../inventory/us-east/old: ") || !errors.Is(err, fs.ErrPermission) {
		t.Errorf("behind a link: %v", err)
	}
}

// An encrypted value of a file reaches the node as it is written: the
// deployer decrypts it where it is used.
func TestInventoryDir_EncryptedValues(t *testing.T) {
	const own, shared = "!enc:v1:aes-gcm:b3du", "!enc:v1:aes-gcm:c2hhcmVk"
	p := mustLoadDir(t, map[string]string{
		"inventory/defaults.yaml":            "node: {connection: {ssh_password: \"" + shared + "\"}}\n",
		"inventory/us-east/defaults.hcl":     "clients {\n  connection {\n    become_password = \"" + shared + "\"\n  }\n}\n",
		"inventory/us-east/a-servers.hcl":    "masters {\n  host = \"10.0.0.1\"\n  connection {\n    ssh_password = \"" + own + "\"\n  }\n}\n",
		"inventory/us-east/b-clients.yaml":   "clients: [{host: 10.0.0.2, connection: {ssh_private_key: \"" + own + "\"}}]\n",
		"inventory/us-east/c-more.json":      `{"clients": [{"host": "10.0.0.3", "connection": {"become_password": "` + own + `"}}]}`,
		"inventory/us-east/d-old-nodes.yaml": "decommission: [{hostname: w9, connection: {ssh_password: \"" + own + "\"}}]\n",
	})
	type secrets struct{ password, privateKey, become string }
	of := func(n NodeConfig) secrets {
		return secrets{n.Connection.SSHPassword, n.Connection.SSHPrivateKey, n.Connection.BecomePassword}
	}
	got := []secrets{of(p.Inventory.Masters[0]), of(p.Inventory.Clients[0]), of(p.Inventory.Clients[1]), of(p.Inventory.Decommission[0].NodeConfig)}
	want := []secrets{{password: own}, {shared, own, shared}, {password: shared, become: own}, {password: own}}
	if !slices.Equal(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestInventoryDir_SaveToFile(t *testing.T) {
	root := writeFiles(t, map[string]string{
		"us-east/cluster.hcl":     dirPlan + "client_defaults {\n  enable_raw_exec = true\n}\n",
		"inventory/us-east/a.hcl": serverFile + "clients {\n  host = \"10.0.0.2\"\n  client_settings {\n    enable_raw_exec = false\n  }\n}\ndecommission {\n  hostname = \"w9\"\n}\n",
	})
	p, err := LoadFromFile(filepath.Join(root, "us-east", "cluster.hcl"))
	if err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(root, "us-east", "saved.yaml")
	if err := p.SaveToFile(saved); err != nil {
		t.Fatal(err)
	}
	if len(p.Inventory.Masters) != 1 {
		t.Error("the save changed the plan in memory")
	}
	data, err := os.ReadFile(saved)
	if err != nil {
		t.Fatal(err)
	}
	if text := string(data); !strings.Contains(text, "dir: ../inventory\n") || strings.Contains(text, "10.0.0.") || strings.Contains(text, "masters:") || strings.Contains(text, "w9") {
		t.Errorf("the written plan:\n%s", text)
	}
	again, err := LoadFromFile(saved)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again.Inventory, p.Inventory) {
		t.Errorf("got  %+v\nwant %+v", again.Inventory, p.Inventory)
	}

	// A node that a program added has no file: it is not dropped.
	p.Inventory.Clients = append(p.Inventory.Clients, NodeConfig{Host: "10.0.0.7", Hostname: "w7"})
	if err := p.SaveToFile(saved); err == nil || !strings.Contains(err.Error(), "w7") {
		t.Errorf("the added node: %v", err)
	}
}

func TestInventoryDir_Parse(t *testing.T) {
	root := writeFiles(t, map[string]string{"inventory/us-east/a.hcl": serverFile, "us-east/x": ""})
	p, err := Parse([]byte(dirPlan), FormatHCL, filepath.Join(root, "us-east"))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Inventory.Masters) != 1 || p.Inventory.Masters[0].ServerSettings.BootstrapExpect != 1 {
		t.Errorf("masters %+v", p.Inventory.Masters)
	}
}

// What a node has from defaults is no mistake of the node: a warning about
// options without effect names the node only for its own.
func TestInventoryDir_DriverOptionWarnings(t *testing.T) {
	options := func(driver string) string {
		return "client_settings: {driver_options: {" + driver + ": {allow_caps: [net_raw]}}"
	}
	p := mustLoadDir(t, map[string]string{
		"us-east/cluster.hcl":     dirPlan + "client_defaults {\n  driver_options {\n    exec {\n      allow_caps = [\"net_raw\"]\n    }\n  }\n}\n",
		"inventory/defaults.yaml": "clients: {" + options("java") + "}}\n",
		"inventory/us-east/a.yaml": "masters: [{host: 10.0.0.1}]\nclients:\n" +
			"  - {host: 10.0.0.2, client_settings: {drivers: [docker]}}\n" +
			"  - {host: 10.0.0.3, " + options("docker") + ", drivers: [exec]}}\n",
	})
	var got []string
	for _, w := range p.driverOptionWarnings() {
		got = append(got, w[:strings.Index(w, " has no effect")])
	}
	want := []string{"client 10.0.0.3: driver_options.docker", "the defaults of ../inventory: driver_options.java"}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

// client_defaults are laid below the documents of the nodes: every kind of
// value has to come through.
func TestStructNode(t *testing.T) {
	yes, no := true, false
	want := ClientSettings{
		NetworkInterface: "true", NodeClass: "12", Extra: "\n\n\ttext \"quoted\" # no comment\r\n\x7f",
		GCDiskUsageThreshold: 70, EnableRawExec: true, Drivers: []string{"", "null", "~"},
		Meta:            map[string]string{"b": "", "a": "yes", "<<": "x"},
		HostNetworks:    []HostNetworkConfig{{Name: "lan"}, {}},
		DrainOnShutdown: &DrainOnShutdownConfig{},
		DNS:             &ClientDNSConfig{Enabled: &yes, ConsulCompat: &no},
		DriverOptions:   &DriverOptions{Docker: &DockerDriverOptions{AllowCaps: []string{"all"}}},
	}
	var got ClientSettings
	if err := structNode(reflect.ValueOf(want)).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}
