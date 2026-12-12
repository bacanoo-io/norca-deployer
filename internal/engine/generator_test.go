// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	hclv1 "github.com/hashicorp/hcl"

	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

func TestGenerateBackupBlock(t *testing.T) {
	plan := &config.DeploymentPlan{
		Inventory: config.InventoryConfig{Masters: []config.NodeConfig{{Host: "10.0.0.1", Hostname: "m1"}}},
		Backup: &config.BackupConfig{
			Enabled:     true,
			Schedule:    "0 * * * *",
			Destination: config.BackupDestinationConfig{Name: "local", Type: "directory", Path: "/srv/backups"},
			Encryption:  config.BackupEncryptionConfig{Recipients: []string{"age1abc"}},
			Retention:   &config.BackupRetentionConfig{KeepDaily: 7, KeepMonthly: 6},
		},
	}
	plan.SetDefaults()
	node := &plan.Inventory.Masters[0]
	hcl := GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), true, GenOptions{})

	for _, want := range []string{
		`path             = "/srv/backups"`,
		`recipients = [`,
		`"age1abc",`,
		`keep_daily   = 7`,
		`keep_monthly = 6`,
	} {
		if !strings.Contains(hcl, want) {
			t.Errorf("generated config lacks %q:\n%s", want, hcl)
		}
	}
	for _, unwanted := range []string{"keep_hourly", "keep_weekly", "force_path_style"} {
		if strings.Contains(hcl, unwanted) {
			t.Errorf("generated config has %q for a directory destination with unset values", unwanted)
		}
	}
}

func TestGenerateBusBlock(t *testing.T) {
	plan := &config.DeploymentPlan{
		Inventory: config.InventoryConfig{
			Masters: []config.NodeConfig{{Host: "10.0.0.1", Hostname: "m1"}, {Host: "10.0.0.2", Hostname: "m2"}},
			Clients: []config.NodeConfig{{Host: "10.0.0.3", Hostname: "c1"}},
		},
		Bus: &config.BusConfig{ConsulKVMaxBytes: "512MiB"},
	}
	plan.SetDefaults()
	want := "\n  bus {\n    consul_kv_max_bytes = \"512MiB\"\n  }\n"

	// The same block in the server block of every server, and none on a
	// client or without the setting.
	for i := range plan.Inventory.Masters {
		node := &plan.Inventory.Masters[i]
		hcl := GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), true, GenOptions{})
		server := hcl[strings.Index(hcl, "server {"):]
		server = server[:strings.Index(server, "\n}\n")+1]
		if !strings.Contains(server, want) {
			t.Errorf("%s: the server block lacks the bus block:\n%s", node.Hostname, hcl)
		}
	}
	client := &plan.Inventory.Clients[0]
	if hcl := GenerateNorcaConfig(client, plan, storage.ResolveNodePaths(client, plan), false, GenOptions{}); strings.Contains(hcl, "consul_kv_max_bytes") {
		t.Errorf("the client has a bus block:\n%s", hcl)
	}
	plan.Bus = &config.BusConfig{}
	node := &plan.Inventory.Masters[0]
	if hcl := GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), true, GenOptions{}); strings.Contains(hcl, "\n  bus {") {
		t.Errorf("an empty bus section wrote a block:\n%s", hcl)
	}
}

func TestGenerateBusLeafNodes(t *testing.T) {
	plan := &config.DeploymentPlan{
		Inventory: config.InventoryConfig{
			Masters: []config.NodeConfig{{Host: "10.0.0.1", Hostname: "m1"}},
			Clients: []config.NodeConfig{{Host: "10.0.0.3", Hostname: "c1"}},
		},
		Bus: &config.BusConfig{LeafNodes: true},
	}
	plan.SetDefaults()
	node := &plan.Inventory.Masters[0]
	hcl := GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), true, GenOptions{})
	for _, want := range []string{"  bus_leafnode = 4652\n", "\n  bus {\n    leafnodes {\n      enabled = true\n    }\n  }\n"} {
		if !strings.Contains(hcl, want) {
			t.Errorf("the server configuration lacks %q:\n%s", want, hcl)
		}
	}
	// With the KV limit too, and another port.
	plan.Bus.ConsulKVMaxBytes = "512MiB"
	plan.Network.Ports.BusLeafNode = 7422
	hcl = GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), true, GenOptions{})
	want := "\n  bus {\n    consul_kv_max_bytes = \"512MiB\"\n\n    leafnodes {\n      enabled = true\n    }\n  }\n"
	if !strings.Contains(hcl, want) || !strings.Contains(hcl, "  bus_leafnode = 7422\n") {
		t.Errorf("the server configuration:\n%s", hcl)
	}
	// A client and a plan without leaf nodes write neither.
	client := &plan.Inventory.Clients[0]
	if hcl := GenerateNorcaConfig(client, plan, storage.ResolveNodePaths(client, plan), false, GenOptions{}); strings.Contains(hcl, "leafnodes") {
		t.Errorf("the client has a leafnodes block:\n%s", hcl)
	}
	plan.Bus = nil
	if hcl := GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), true, GenOptions{}); strings.Contains(hcl, "leafnode") {
		t.Errorf("leaf nodes without the setting:\n%s", hcl)
	}
}

func TestGenerateMetricsStoreBlock(t *testing.T) {
	plan := &config.DeploymentPlan{
		Inventory: config.InventoryConfig{
			Masters: []config.NodeConfig{{Host: "10.0.0.1", Hostname: "m1"}, {Host: "10.0.0.2", Hostname: "m2"}},
			Clients: []config.NodeConfig{{Host: "10.0.0.3", Hostname: "c1"}},
		},
		MetricsStore: &config.MetricsStoreConfig{Retention: "7d", MaxDiskSize: "4GiB"},
	}
	plan.SetDefaults()
	want := "\n  metrics_store {\n    retention     = \"7d\"\n    max_disk_size = \"4GiB\"\n  }\n"

	// The same block in the server block of every server.
	for i := range plan.Inventory.Masters {
		node := &plan.Inventory.Masters[i]
		hcl := GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), true, GenOptions{})
		server := hcl[strings.Index(hcl, "server {"):]
		server = server[:strings.Index(server, "\n}\n")+1]
		if !strings.Contains(server, want) {
			t.Errorf("%s: the server block lacks the metrics_store block:\n%s", node.Hostname, hcl)
		}
	}

	// Not on a client, and no block without settings.
	client := &plan.Inventory.Clients[0]
	if hcl := GenerateNorcaConfig(client, plan, storage.ResolveNodePaths(client, plan), false, GenOptions{}); strings.Contains(hcl, "metrics_store") {
		t.Errorf("a client has a metrics_store block:\n%s", hcl)
	}
	for _, m := range []*config.MetricsStoreConfig{nil, {}} {
		plan.MetricsStore = m
		node := &plan.Inventory.Masters[0]
		if hcl := GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), true, GenOptions{}); strings.Contains(hcl, "metrics_store") {
			t.Errorf("%+v: unexpected metrics_store block:\n%s", m, hcl)
		}
	}
	plan.MetricsStore = &config.MetricsStoreConfig{Retention: "48h"}
	node := &plan.Inventory.Masters[0]
	hcl := GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), true, GenOptions{})
	if !strings.Contains(hcl, "\n  metrics_store {\n    retention     = \"48h\"\n  }\n") {
		t.Errorf("the retention alone is not written:\n%s", hcl)
	}

	// The settings of the hosts store, alone and with the others.
	plan.MetricsStore = &config.MetricsStoreConfig{HostRetention: "3d"}
	hcl = GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), true, GenOptions{})
	if !strings.Contains(hcl, "\n  metrics_store {\n    host_retention = \"3d\"\n  }\n") {
		t.Errorf("host_retention alone is not written:\n%s", hcl)
	}
	plan.MetricsStore = &config.MetricsStoreConfig{Retention: "30d", MaxDiskSize: "4GiB", HostRetention: "7d", HostMaxDiskSize: "1GiB"}
	hcl = GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), true, GenOptions{})
	want = "\n  metrics_store {\n" +
		"    retention          = \"30d\"\n" +
		"    max_disk_size      = \"4GiB\"\n" +
		"    host_retention     = \"7d\"\n" +
		"    host_max_disk_size = \"1GiB\"\n" +
		"  }\n"
	if !strings.Contains(hcl, want) {
		t.Errorf("the four settings are not written:\n%s", hcl)
	}
}

func TestGenerateBindAddresses(t *testing.T) {
	gen := func(net config.NetworkConfig) string {
		plan := &config.DeploymentPlan{
			Network:   net,
			Inventory: config.InventoryConfig{Masters: []config.NodeConfig{{Host: "203.0.113.10", ClusterAddress: "10.8.0.10", Hostname: "m1"}}},
		}
		plan.SetDefaults()
		node := &plan.Inventory.Masters[0]
		return GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), true, GenOptions{})
	}

	// Default: cluster address only, HTTP also on loopback.
	hcl := gen(config.NetworkConfig{})
	for _, want := range []string{`http = "127.0.0.1 10.8.0.10"`, `rpc  = "10.8.0.10"`, `serf = "10.8.0.10"`} {
		if !strings.Contains(hcl, want) {
			t.Errorf("default bind lacks %q:\n%s", want, hcl)
		}
	}
	if strings.Contains(hcl, "bind_addr") {
		t.Errorf("default bind must not set bind_addr:\n%s", hcl)
	}

	// Interface match: the same template as the advertise address.
	hcl = gen(config.NetworkConfig{InterfacePrefix: "wg"})
	if !strings.Contains(hcl, `http = "127.0.0.1 {{ GetAllInterfaces | include \"name\" \"^wg\"`) {
		t.Errorf("interface bind missing:\n%s", hcl)
	}

	// A wildcard or loopback bind_address reaches loopback already.
	for _, bind := range []string{"0.0.0.0", "::", "127.0.0.1"} {
		hcl = gen(config.NetworkConfig{BindAddress: bind})
		if !strings.Contains(hcl, `bind_addr  = "`+bind+`"`) || strings.Contains(hcl, "addresses {") {
			t.Errorf("bind_address %s:\n%s", bind, hcl)
		}
	}

	// Any other bind_address: HTTP also on loopback, which the deployer's
	// CLI calls on the node use (doc/errors.md 1.2).
	for _, bind := range []string{"10.0.0.5", "{{ GetPrivateIP }}"} {
		hcl = gen(config.NetworkConfig{BindAddress: bind})
		if !strings.Contains(hcl, `bind_addr  = "`+bind+`"`) || !strings.Contains(hcl, "addresses {\n  http = \"127.0.0.1 "+bind+"\"\n}") {
			t.Errorf("bind_address %s does not listen on loopback:\n%s", bind, hcl)
		}
	}
}

func TestGenerateClientLabels(t *testing.T) {
	plan := &config.DeploymentPlan{
		Network: config.NetworkConfig{BindAddress: "0.0.0.0", DynamicPorts: &config.PortRange{Min: 21000, Max: 29000}},
		ClientDefaults: &config.ClientSettings{
			Meta:     map[string]string{"zone": "a", "rack": "r1"},
			NodePool: "apps",
		},
		Inventory: config.InventoryConfig{
			Masters: []config.NodeConfig{{Host: "10.0.0.1", Hostname: "s1", ServerSettings: &config.ServerSettings{Extra: "num_schedulers = 2"}}},
			Clients: []config.NodeConfig{{Host: "10.0.1.1", Hostname: "w1", ClientSettings: &config.ClientSettings{
				NodeClass:       "gpu",
				HostNetworks:    []config.HostNetworkConfig{{Name: "public", Interface: "eth0", ReservedPorts: "22"}},
				Reserved:        &config.ReservedConfig{CPU: 200, Memory: 256, ReservedPorts: "22"},
				DrainOnShutdown: &config.DrainOnShutdownConfig{Force: true},
				Extra:           "max_kill_timeout = \"60s\"",
			}}},
		},
	}
	plan.SetDefaults()
	node := &plan.Inventory.Clients[0]
	hcl := GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), false, GenOptions{})
	for _, want := range []string{
		`node_class = "gpu"`,
		`node_pool  = "apps"`,
		"min_dynamic_port = 21000",
		"max_dynamic_port = 29000",
		"meta {\n    \"rack\" = \"r1\"\n    \"zone\" = \"a\"\n  }",
		"host_network \"public\" {\n    interface = \"eth0\"\n    reserved_ports = \"22\"\n  }",
		"reserved {\n    cpu = 200\n    memory = 256\n    reserved_ports = \"22\"\n  }",
		`deadline           = "1h"`,
		`force              = true`,
		`  max_kill_timeout = "60s"`,
	} {
		if !strings.Contains(hcl, want) {
			t.Errorf("client config lacks %q:\n%s", want, hcl)
		}
	}

	server := &plan.Inventory.Masters[0]
	hcl = GenerateNorcaConfig(server, plan, storage.ResolveNodePaths(server, plan), true, GenOptions{})
	if !strings.Contains(hcl, "  num_schedulers = 2") || strings.Contains(hcl, "client {") {
		t.Errorf("server config: extra missing or a client block on a server only node:\n%s", hcl)
	}

	// Without network.dynamic_ports the agent default stays (no restart of
	// existing clusters).
	plan.Network.DynamicPorts = nil
	hcl = GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), false, GenOptions{})
	if strings.Contains(hcl, "dynamic_port") {
		t.Errorf("dynamic ports written without a configured range")
	}
}

func TestGenerateConsulBlock(t *testing.T) {
	gen := func(c *config.ConsulConfig) string {
		plan := &config.DeploymentPlan{
			Consul:    c,
			Inventory: config.InventoryConfig{Masters: []config.NodeConfig{{Host: "10.0.0.1", Hostname: "m1"}}},
		}
		plan.SetDefaults()
		node := &plan.Inventory.Masters[0]
		return GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), true, GenOptions{})
	}
	check := func(hcl string, want, unwanted []string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(hcl, w) {
				t.Errorf("generated config lacks %q:\n%s", w, hcl)
			}
		}
		for _, u := range unwanted {
			if strings.Contains(hcl, u) {
				t.Errorf("generated config has %q:\n%s", u, hcl)
			}
		}
	}

	// Without Consul in the plan the agents neither advertise nor join
	// through it.
	check(gen(nil), []string{
		"auto_advertise   = false",
		"server_auto_join = false",
		"client_auto_join = false",
	}, []string{"address          ="})

	// With it they advertise to the given agent; the plan still joins them.
	check(gen(&config.ConsulConfig{Address: "127.0.0.1:18500"}), []string{
		`address          = "127.0.0.1:18500"`,
		"auto_advertise   = true",
		"server_auto_join = false",
	}, nil)
	off := false
	check(gen(&config.ConsulConfig{AutoAdvertise: &off}), []string{"auto_advertise   = false"}, []string{"address          =", "token"})
}

func TestWriteConsulToken(t *testing.T) {
	var sb strings.Builder
	writeConsul(&sb, &config.ConsulConfig{}, "c0ffee")
	if !strings.Contains(sb.String(), `token            = "c0ffee"`) {
		t.Errorf("consul block lacks the token:\n%s", sb.String())
	}
	sb.Reset()
	writeConsul(&sb, nil, "c0ffee")
	if strings.Contains(sb.String(), "token") {
		t.Errorf("consul block without plan.consul has a token:\n%s", sb.String())
	}
}

// genPlan is a plan of the region us with a server and a client, and the
// federation block f.
func genPlan(f *config.Federation) *config.DeploymentPlan {
	plan := &config.DeploymentPlan{
		Metadata: config.MetadataConfig{Name: "prod", Region: "us"},
		Inventory: config.InventoryConfig{
			Masters: []config.NodeConfig{{Host: "10.0.0.1", Hostname: "m1"}},
			Clients: []config.NodeConfig{{Host: "10.0.0.3", Hostname: "c1"}},
		},
		Federation: f,
	}
	plan.SetDefaults()
	return plan
}

// fedGenPlan is genPlan in the regional mode.
func fedGenPlan() *config.DeploymentPlan {
	return genPlan(&config.Federation{
		Origin:       "eu",
		Regions:      []string{"eu", "us", "ap"},
		Labels:       map[string]string{"zone.name": "a", "tier": "gold"},
		Weight:       100,
		AllowedKinds: []string{"Custom", "Other"},
		CIDRs:        []string{"10.9.0.0/16"},
	})
}

// agentFederation is the federation block of the server block as the agent
// decodes it (HCL 1, the keys of Norca's FederationConfig).
type agentFederation struct {
	Origin       string            `hcl:"origin"`
	Regions      []string          `hcl:"regions"`
	Labels       map[string]string `hcl:"labels"`
	Weight       int               `hcl:"weight"`
	AllowedKinds []string          `hcl:"allowed_kinds"`
}

// decodeAgentFederation decodes the federation block of the server block of
// a generated configuration; nil when there is none.
func decodeAgentFederation(t *testing.T, text string) *agentFederation {
	t.Helper()
	var parsed struct {
		Server *struct {
			Federation *agentFederation `hcl:"federation"`
		} `hcl:"server"`
	}
	if err := hclv1.Decode(&parsed, text); err != nil {
		t.Fatalf("the agent can't parse the configuration: %v\n%s", err, text)
	}
	if parsed.Server == nil {
		return nil
	}
	return parsed.Server.Federation
}

// A server of the regional mode gets the federation block with each key and
// no authoritative_region; its bus leaf port is written, as the federation
// listens on it. A client gets no federation block.
func TestGenerateFederationBlock(t *testing.T) {
	plan := fedGenPlan()
	node := &plan.Inventory.Masters[0]
	gen := func() string {
		return GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), true, GenOptions{})
	}

	hcl := gen()
	want := "\n  federation {\n" +
		"    origin        = \"eu\"\n" +
		"    regions       = [\"eu\", \"us\", \"ap\"]\n" +
		"    labels        = {\n" +
		"      \"tier\"      = \"gold\"\n" +
		"      \"zone.name\" = \"a\"\n" +
		"    }\n" +
		"    weight        = 100\n" +
		"    allowed_kinds = [\"Custom\", \"Other\"]\n" +
		"  }\n"
	server := hcl[strings.Index(hcl, "server {"):]
	server = server[:strings.Index(server, "\n}\n")+1]
	if !strings.Contains(server, want) {
		t.Errorf("the server block lacks the federation block %q:\n%s", want, hcl)
	}
	for _, unwanted := range []string{"authoritative_region", "cidrs"} {
		if strings.Contains(hcl, unwanted) {
			t.Errorf("the server configuration has %q in the regional mode:\n%s", unwanted, hcl)
		}
	}
	if !strings.Contains(hcl, "  bus_leafnode = 4652\n") {
		t.Errorf("the server configuration lacks the bus leaf port:\n%s", hcl)
	}
	got := decodeAgentFederation(t, hcl)
	wantDecoded := &agentFederation{
		Origin: "eu", Regions: []string{"eu", "us", "ap"}, Labels: map[string]string{"tier": "gold", "zone.name": "a"},
		Weight: 100, AllowedKinds: []string{"Custom", "Other"},
	}
	if !reflect.DeepEqual(got, wantDecoded) {
		t.Errorf("the agent reads the block as %+v, want %+v", got, wantDecoded)
	}

	// The own region as authoritative_region is valid in the mode, and
	// still not written: the regions do not replicate ACLs.
	plan.Federation.AuthoritativeRegion = "us"
	if hcl := gen(); strings.Contains(hcl, "authoritative_region") {
		t.Errorf("authoritative_region written in the regional mode:\n%s", hcl)
	}

	// Without labels, weight and allowed kinds every key is still written,
	// empty.
	plan.Federation.Labels, plan.Federation.Weight, plan.Federation.AllowedKinds = nil, 0, nil
	hcl = gen()
	for _, line := range []string{"    labels        = {}\n", "    weight        = 0\n", "    allowed_kinds = []\n"} {
		if !strings.Contains(hcl, line) {
			t.Errorf("the federation block lacks %q:\n%s", line, hcl)
		}
	}
	got = decodeAgentFederation(t, hcl)
	if got == nil || got.Origin != "eu" || len(got.Labels) != 0 || got.Weight != 0 || len(got.AllowedKinds) != 0 {
		t.Errorf("the agent reads the empty keys as %+v", got)
	}

	client := &plan.Inventory.Clients[0]
	hcl = GenerateNorcaConfig(client, plan, storage.ResolveNodePaths(client, plan), false, GenOptions{})
	if strings.Contains(hcl, "federation") {
		t.Errorf("the client configuration has a federation block:\n%s", hcl)
	}
}

// goldenUpdate rewrites the golden files of the generator from the current
// output (NORCA_DEPLOYER_UPDATE_GOLDEN=1).
var goldenUpdate = os.Getenv("NORCA_DEPLOYER_UPDATE_GOLDEN") == "1"

// A plan outside the regional mode renders exactly as before the mode: the
// older federation (authoritative_region) and a plan without federation,
// for a server and a client.
func TestGenerateOutsideFederationModeUnchanged(t *testing.T) {
	older := func() *config.DeploymentPlan {
		plan := genPlan(&config.Federation{AuthoritativeRegion: "eu", Join: []string{"10.1.0.5"}})
		plan.Security.ACL = &config.ACLConfig{Enabled: true}
		return plan
	}
	plain := func() *config.DeploymentPlan { return genPlan(nil) }
	for name, mk := range map[string]func() *config.DeploymentPlan{"older-federation": older, "no-federation": plain} {
		for _, master := range []bool{true, false} {
			file := name + "-client.hcl"
			if master {
				file = name + "-server.hcl"
			}
			t.Run(file, func(t *testing.T) {
				plan := mk()
				node := &plan.Inventory.Clients[0]
				if master {
					node = &plan.Inventory.Masters[0]
				}
				got := GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), master, GenOptions{ReplicationToken: "repl"})
				path := filepath.Join("testdata", "generator", file)
				if goldenUpdate {
					if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				want, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if got != string(want) {
					t.Errorf("the configuration changed:\n--- got\n%s\n--- want\n%s", got, want)
				}
			})
		}
	}
}

func TestGenerateBusPorts(t *testing.T) {
	gen := func(ports config.PortsConfig) string {
		plan := &config.DeploymentPlan{
			Network:   config.NetworkConfig{Ports: ports},
			Inventory: config.InventoryConfig{Masters: []config.NodeConfig{{Host: "203.0.113.10", ClusterAddress: "10.8.0.10", Hostname: "m1"}}},
		}
		plan.SetDefaults()
		node := &plan.Inventory.Masters[0]
		return GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), true, GenOptions{})
	}

	if hcl := gen(config.PortsConfig{}); !strings.Contains(hcl, "bus  = 4649") || !strings.Contains(hcl, "bus_cluster = 4650") {
		t.Errorf("default bus ports missing:\n%s", hcl)
	}
	hcl := gen(config.PortsConfig{Bus: 5649, BusCluster: 5650})
	for _, want := range []string{"bus  = 5649", "bus_cluster = 5650"} {
		if !strings.Contains(hcl, want) {
			t.Errorf("norca.hcl lacks %q:\n%s", want, hcl)
		}
	}
}

func TestGenerateServerRole(t *testing.T) {
	plan := &config.DeploymentPlan{
		Inventory: config.InventoryConfig{Masters: []config.NodeConfig{
			{Host: "10.0.0.1", Hostname: "m1"},
			{Host: "10.0.0.2", Hostname: "m2", ServerSettings: &config.ServerSettings{Role: "voter"}},
			{Host: "10.0.0.3", Hostname: "m3", ServerSettings: &config.ServerSettings{Role: "standby"}},
		}},
	}
	plan.SetDefaults()
	for i, want := range []string{"", "", `role             = "standby"`} {
		node := &plan.Inventory.Masters[i]
		hcl := GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), true, GenOptions{})
		if want == "" && !strings.Contains(hcl, "bootstrap_expect = 2") {
			t.Errorf("%s: bootstrap_expect is not the 2 voter-role masters:\n%s", node.Hostname, hcl)
		}
		// A server that does not vote only joins: Norca refuses one that
		// expects to bootstrap alone, and counts only the voters.
		if want != "" && strings.Contains(hcl, "bootstrap_expect") {
			t.Errorf("%s: a non-voter has bootstrap_expect:\n%s", node.Hostname, hcl)
		}
		if want == "" && strings.Contains(hcl, "role ") {
			t.Errorf("%s: a voter has a role line:\n%s", node.Hostname, hcl)
		}
		if want != "" && !strings.Contains(hcl, want) {
			t.Errorf("%s: generated config lacks %q:\n%s", node.Hostname, want, hcl)
		}
	}
}

func TestGenerateBackupPreferObserver(t *testing.T) {
	plan := &config.DeploymentPlan{
		Inventory: config.InventoryConfig{Masters: []config.NodeConfig{{Host: "10.0.0.1", Hostname: "m1"}}},
		Backup: &config.BackupConfig{
			Enabled:     true,
			Schedule:    "0 * * * *",
			Destination: config.BackupDestinationConfig{Name: "local", Type: "directory", Path: "/srv/backups"},
			Encryption:  config.BackupEncryptionConfig{Recipients: []string{"age1abc"}},
		},
	}
	plan.SetDefaults()
	node := &plan.Inventory.Masters[0]
	gen := func() string {
		return GenerateNorcaConfig(node, plan, storage.ResolveNodePaths(node, plan), true, GenOptions{})
	}
	if strings.Contains(gen(), "prefer_observer") {
		t.Errorf("prefer_observer written without the plan setting it")
	}
	plan.Backup.PreferObserver = true
	if hcl := gen(); !strings.Contains(hcl, "prefer_observer = true") {
		t.Errorf("generated config lacks prefer_observer:\n%s", hcl)
	}
}

// One voter and an observer: the voter bootstraps alone (bootstrap_expect
// = 1), the observer has no bootstrap_expect, which Norca would refuse with
// a non-voting role and 1 (doc/errors.md 1.1).
func TestGenerateOneVoterAndAnObserver(t *testing.T) {
	plan := &config.DeploymentPlan{
		Inventory: config.InventoryConfig{Masters: []config.NodeConfig{
			{Host: "10.0.0.1", Hostname: "m1"},
			{Host: "10.0.0.2", Hostname: "m2", ServerSettings: &config.ServerSettings{Role: config.ServerRoleObserver}},
		}},
	}
	plan.SetDefaults()
	if err := plan.Validate(); err != nil {
		t.Fatal(err)
	}
	voter, observer := &plan.Inventory.Masters[0], &plan.Inventory.Masters[1]
	if hcl := GenerateNorcaConfig(voter, plan, storage.ResolveNodePaths(voter, plan), true, GenOptions{}); !strings.Contains(hcl, "bootstrap_expect = 1") {
		t.Errorf("the voter:\n%s", hcl)
	}
	if hcl := GenerateNorcaConfig(observer, plan, storage.ResolveNodePaths(observer, plan), true, GenOptions{}); strings.Contains(hcl, "bootstrap_expect") {
		t.Errorf("the observer:\n%s", hcl)
	}
}
