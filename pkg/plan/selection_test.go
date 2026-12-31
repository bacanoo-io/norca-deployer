// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// poolPlan has a server that runs a client in the pool kvm, a server without a client,
// and clients in the pools kvm, web and default. The names say what a node is.
func poolPlan() *DeploymentPlan {
	client := func(i int, name, pool string) NodeConfig {
		return NodeConfig{Host: fmt.Sprintf("10.0.0.%d", i), Hostname: name, ClientSettings: &ClientSettings{NodePool: pool}}
	}
	p := &DeploymentPlan{Inventory: InventoryConfig{
		Masters: []NodeConfig{{Host: "10.0.0.1", Hostname: "m-01"}, client(2, "m-kvm", "kvm"), {Host: "10.0.0.3", Hostname: "m-03"}},
		Clients: []NodeConfig{
			client(11, "kvm-01", "kvm"), client(12, "kvm-02", "kvm"), client(13, "web-01", "web"),
			{Host: "10.0.0.14", Hostname: "plain"}, client(15, "win-kvm", "kvm"), client(16, "win", "windows"), client(17, "arm-kvm", "kvm"), client(18, "arm", "arm"),
		},
	}}
	p.Inventory.Clients[4].Platform = "windows"
	p.Inventory.Clients[5].Platform = "windows"
	p.Inventory.Clients[6].Arch = "arm64"
	p.Inventory.Clients[7].Arch = "arm64"
	p.SetDefaults()
	return p
}

// nodesOf are the nodes that a block selects, by SelectedNodes.
func nodesOf(p *DeploymentPlan, block string) []string {
	for _, s := range p.SelectedNodes() {
		if s.Block == block {
			return s.Nodes
		}
	}
	return nil
}

func TestNodePools(t *testing.T) {
	block := func(hosts, pools []string) func(*DeploymentPlan) {
		return func(p *DeploymentPlan) {
			p.Libvirt = &LibvirtConfig{}
			p.VM = &VMConfig{Hosts: hosts, NodePools: pools, Pools: []VMPool{{Name: "local", Path: "/srv/vms"}}}
			p.Storage = []StorageConfig{{Name: "data", Hosts: hosts, NodePools: pools, Device: testDisk, Mount: "/srv"}}
			p.Libvirt.Hosts, p.Libvirt.NodePools = hosts, pools
		}
	}
	for name, tc := range map[string]struct {
		change               func(*DeploymentPlan)
		libvirt, vm, storage []string
	}{
		"a pool": {block(nil, []string{"kvm"}),
			[]string{"m-kvm", "kvm-01", "kvm-02", "arm-kvm"}, []string{"m-kvm", "kvm-01", "kvm-02"}, []string{"m-kvm", "kvm-01", "kvm-02", "arm-kvm"}},
		"two pools": {block(nil, []string{"web", "kvm"}),
			[]string{"m-kvm", "kvm-01", "kvm-02", "web-01", "arm-kvm"}, []string{"m-kvm", "kvm-01", "kvm-02", "web-01"}, []string{"m-kvm", "kvm-01", "kvm-02", "web-01", "arm-kvm"}},
		"a host or a pool": {block([]string{"kvm-01", "10.0.0.14"}, []string{"web"}),
			[]string{"kvm-01", "web-01", "plain"}, []string{"kvm-01", "web-01", "plain"}, []string{"kvm-01", "web-01", "plain"}},
		"hosts alone": {block([]string{"kvm-01"}, nil), []string{"kvm-01"}, []string{"kvm-01"}, []string{"kvm-01"}},
		// The client without a pool is there, and no server that runs no client.
		"the pool default": {block(nil, []string{"default"}), []string{"plain"}, []string{"plain"}, []string{"plain"}},
		"the pool of client_defaults": {func(p *DeploymentPlan) {
			block(nil, []string{"rest"})(p)
			p.ClientDefaults = &ClientSettings{NodePool: "rest"}
		}, []string{"plain"}, []string{"plain"}, []string{"plain"}},
		"libvirt for servers": {func(p *DeploymentPlan) {
			block(nil, []string{"kvm"})(p)
			p.Libvirt.Roles, p.VM = []string{RoleMaster}, nil
		}, []string{"m-kvm"}, nil, []string{"m-kvm", "kvm-01", "kvm-02", "arm-kvm"}},
		"vm has all of libvirt": {func(p *DeploymentPlan) {
			block(nil, []string{"web"})(p)
			p.VM.NodePools = nil
		}, []string{"web-01"}, []string{"web-01"}, []string{"web-01"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := poolPlan()
			tc.change(p)
			p.SetDefaults()
			if err := p.Validate(); err != nil {
				t.Fatal(err)
			}
			for block, want := range map[string][]string{"libvirt": tc.libvirt, "vm": tc.vm, "storage[data]": tc.storage} {
				if got := nodesOf(p, block); !slices.Equal(got, want) {
					t.Errorf("%s selects %v, want %v", block, got, want)
				}
			}
			// What the engine asks says the same.
			var libvirt, vm, storage []string
			for _, n := range p.libvirtInventory() {
				key := NodeKey(n.Node)
				if p.LibvirtSelects(n.Node, n.IsMaster) {
					libvirt = append(libvirt, key)
				}
				if p.VMSelects(n.Node, n.IsMaster) {
					vm = append(vm, key)
				}
				if len(p.StorageOf(n.Node, n.IsMaster)) > 0 {
					storage = append(storage, key)
				}
			}
			if !slices.Equal(libvirt, tc.libvirt) || !slices.Equal(vm, tc.vm) || !slices.Equal(storage, tc.storage) {
				t.Errorf("the engine gets %v, %v and %v", libvirt, vm, storage)
			}
		})
	}
}

// A node that the block cannot take is left out of a pool, and the plan says how many.
func TestNodePools_LeftOut(t *testing.T) {
	p := poolPlan()
	p.Libvirt = &LibvirtConfig{NodePools: []string{"kvm"}, Roles: []string{RoleClient}}
	p.VM = &VMConfig{NodePools: []string{"kvm"}, Pools: []VMPool{{Name: "local", Path: "/srv/vms"}}}
	p.Storage = []StorageConfig{
		{Name: "a", NodePools: []string{"kvm"}, Device: testDisk, Mount: "/srv/a"},
		{Name: "b", Hosts: []string{"kvm-01"}, Device: testDisk + "b", Mount: "/srv/b"},
	}
	p.SetDefaults()
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"libvirt": "1 (Windows)", "vm": "1 (Windows), 1 (not amd64)", "storage[a]": "1 (Windows)", "storage[b]": ""}
	if got := p.SelectedNodes(); len(got) != len(want) {
		t.Fatalf("the blocks are %+v", got)
	}
	for _, s := range p.SelectedNodes() {
		if got := s.LeftOut.String(); got != want[s.Block] {
			t.Errorf("%s leaves out %q, want %q", s.Block, got, want[s.Block])
		}
	}
	// A node that hosts names too is not left out: the checks of the block refuse it.
	p.VM.Hosts = []string{"arm-kvm"}
	if got := p.SelectedNodes()[1]; got.LeftOut.String() != "1 (Windows)" || !slices.Contains(got.Nodes, "arm-kvm") {
		t.Errorf("vm has %+v", got)
	}
	// The roles of libvirt count for hosts as well.
	p.Libvirt.Hosts = []string{"kvm-01"}
	p.Libvirt.Roles, p.VM = []string{RoleMaster}, nil
	if got := p.SelectedNodes()[0].LeftOut.String(); got != "1 (Windows), 3 (not in roles)" {
		t.Errorf("libvirt for servers leaves out %q", got)
	}
}

func TestNodePools_Refused(t *testing.T) {
	pool := func(names ...string) func(*DeploymentPlan) {
		return func(p *DeploymentPlan) { p.Storage[0].NodePools = names }
	}
	vm := func(libvirt *LibvirtConfig, pools ...string) func(*DeploymentPlan) {
		return func(p *DeploymentPlan) {
			p.Libvirt = libvirt
			p.VM = &VMConfig{NodePools: pools, Pools: []VMPool{{Name: "local", Path: "/srv/vms"}}}
		}
	}
	for name, tc := range map[string]struct {
		change func(*DeploymentPlan)
		want   []string // all of them in the error
		not    string
	}{
		"no such pool": {pool("web", "kvn"), []string{`storage[data]: node_pools[1]: no node of the inventory is in the pool "kvn"`,
			`"arm", "default", "kvm", "web", "windows"`}, "node scaling"},
		"an empty name": {pool(""), []string{`storage[data]: node_pools[0]: no node`, `""`}, ""},
		// Norca has a pool of this name with all nodes, and no node names it.
		"all":                               {pool("all"), []string{`storage[data]: node_pools[0]`, `"all"`}, ""},
		"a password in the place of a name": {pool("p$ssw0rd!"), []string{`storage[data]: node_pools[0]`}, "ssw0rd"},
		"a pool of node scaling": {func(p *DeploymentPlan) {
			pool("scaled")(p)
			p.NodeScaling = &NodeScalingConfig{Enabled: true}
			p.Security.TLSEnabled = true
		}, []string{`storage[data]: node_pools[0]`, `"scaled"`, "The machines of node scaling are not in the inventory, so they do not count"}, ""},
		"only Windows": {pool("kvm", "windows"), []string{`storage[data]: node_pools[1]: the block can take no node of the pool "windows"`, "1 (Windows)"}, ""},
		"libvirt": {func(p *DeploymentPlan) { p.Libvirt = &LibvirtConfig{NodePools: []string{"none"}} },
			[]string{`libvirt: node_pools[0]: no node of the inventory is in the pool "none"`}, ""},
		"libvirt, only Windows": {func(p *DeploymentPlan) { p.Libvirt = &LibvirtConfig{NodePools: []string{"windows"}} },
			[]string{`libvirt: node_pools[0]: the block can take no node of the pool "windows"`, "1 (Windows)"}, ""},
		"libvirt, no role": {func(p *DeploymentPlan) {
			p.Libvirt = &LibvirtConfig{Roles: []string{RoleMaster}, NodePools: []string{"web"}}
		}, []string{`libvirt: node_pools[0]: the block can take no node of the pool "web"`, "1 (not in roles)"}, ""},
		"vm":             {vm(&LibvirtConfig{}, "none"), []string{`vm: node_pools[0]: no node of the inventory is in the pool "none"`}, ""},
		"vm, only arm64": {vm(&LibvirtConfig{}, "arm"), []string{`vm: node_pools[0]: the block can take no node of the pool "arm"`, "1 (not amd64)"}, ""},
		"vm without libvirt": {vm(&LibvirtConfig{Hosts: []string{"kvm-01"}}, "kvm"),
			[]string{"vm.node_pools: the libvirt block does not select 2 of the nodes in these pools (m-kvm, kvm-02)"}, "kvm-01"},
		"a Windows host beside a pool": {func(p *DeploymentPlan) {
			pool("kvm")(p)
			p.Storage[0].Hosts = []string{"win-kvm"}
		}, []string{"storage[data]", "win-kvm", "Windows"}, ""},
		"a Windows host beside a pool, vm": {func(p *DeploymentPlan) {
			vm(&LibvirtConfig{}, "kvm")(p)
			p.VM.Hosts = []string{"win-kvm"}
		}, []string{"vm.hosts", "win-kvm", "Windows"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			p := poolPlan()
			p.Storage = []StorageConfig{{Name: "data", NodePools: []string{"web"}, Device: testDisk, Mount: "/srv/data"}}
			tc.change(p)
			p.SetDefaults()
			err := p.Validate()
			if err == nil {
				t.Fatal("no error")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("the error does not say %q: %v", w, err)
				}
			}
			if tc.not != "" && strings.Contains(err.Error(), tc.not) {
				t.Errorf("the error says %q: %v", tc.not, err)
			}
		})
	}
}

// An entry with pools is not for all nodes, so node scaling can be beside it, and a machine of
// node scaling in this pool is no node of the block.
func TestNodePools_NodeScaling(t *testing.T) {
	p := poolPlan()
	p.NodeScaling = &NodeScalingConfig{Enabled: true, Client: &ClientSettings{NodePool: "kvm"}}
	p.Security.TLSEnabled = true
	p.Libvirt = &LibvirtConfig{NodePools: []string{"kvm"}}
	p.VM = &VMConfig{NodePools: []string{"kvm"}, Pools: []VMPool{{Name: "local", Path: "/srv/vms"}}}
	p.Storage = []StorageConfig{{Name: "data", NodePools: []string{"kvm"}, Device: testDisk, Mount: "/srv/data"}}
	p.SetDefaults()
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	machine := &NodeConfig{Platform: "linux", Arch: "amd64", ClientSettings: &ClientSettings{NodePool: "kvm"}}
	if p.LibvirtSelects(machine, false) || p.VMSelects(machine, false) || len(p.StorageOf(machine, false)) > 0 {
		t.Error("a machine of node scaling is selected")
	}
}

// With many pools or nodes the errors stay short.
func TestNodePools_ManyInAnError(t *testing.T) {
	p := poolPlan()
	for i := range 1000 {
		p.Inventory.Clients = append(p.Inventory.Clients, NodeConfig{Host: fmt.Sprintf("10.1.%d.%d", i/250, i%250+1), ClientSettings: &ClientSettings{NodePool: fmt.Sprintf("p-%03d", i%500)}})
	}
	p.Storage = []StorageConfig{{Name: "data", NodePools: []string{"none"}, Device: testDisk, Mount: "/srv/data"}}
	p.SetDefaults()
	err := p.Validate()
	if err == nil || !strings.Contains(err.Error(), " and 500 more") || len(err.Error()) > 400 {
		t.Errorf("the error: %v", err)
	}
}

// The pools of an inventory directory count: those of a node, of the defaults, and of
// client_defaults.
func TestNodePools_InventoryDir(t *testing.T) {
	files := map[string]string{
		"plan.yaml": "metadata: {region: eu}\nclient_defaults: {node_pool: rest}\nlibvirt: {node_pools: [kvm]}\n" +
			"vm: {node_pools: [kvm], pools: [{name: local, path: /srv/vms}]}\n" +
			"storage: [{name: data, node_pools: [rest], device: " + testDisk + ", mount: /srv/data}]\ninventory: {dir: inv}\n",
		"plan.hcl": "metadata {\n region = \"eu\"\n}\nclient_defaults {\n node_pool = \"rest\"\n}\nlibvirt {\n node_pools = [\"kvm\"]\n}\n" +
			"vm {\n node_pools = [\"kvm\"]\n pools \"local\" {\n path = \"/srv/vms\"\n }\n}\n" +
			"storage \"data\" {\n node_pools = [\"rest\"]\n device = \"" + testDisk + "\"\n mount = \"/srv/data\"\n}\ninventory {\n dir = \"inv\"\n}\n",
		"inv/eu/masters.yaml": "masters: [{host: 10.0.0.1, hostname: a}]\n",
	}
	kvm := ", client_settings: {node_pool: kvm}}"
	rest := ", client_settings: {node_pool: rest}}"
	for name, clients := range map[string]map[string]string{
		"client_defaults": {
			"inv/eu/rack1.yaml": "clients: [{host: 10.0.1.1, hostname: kvm-01" + kvm + "]\n",
			"inv/eu/rack2.yaml": "clients: [{host: 10.0.1.2, hostname: kvm-02" + kvm + ", {host: 10.0.2.1, hostname: other}]\n",
		},
		"defaults of the region": {
			"inv/eu/defaults.yaml": "clients: {client_settings: {node_pool: kvm}}\n",
			"inv/eu/rack1.yaml":    "clients: [{host: 10.0.1.1, hostname: kvm-01}, {host: 10.0.1.2, hostname: kvm-02}]\n",
			"inv/eu/rack2.yaml":    "clients: [{host: 10.0.2.1, hostname: other" + rest + "]\n",
		},
	} {
		for _, format := range []string{"yaml", "hcl"} {
			t.Run(name+"/"+format, func(t *testing.T) {
				all := maps.Clone(files)
				maps.Copy(all, clients)
				p, err := LoadFromFile(filepath.Join(writeFiles(t, all), "plan."+format))
				if err != nil {
					t.Fatal(err)
				}
				for block, want := range map[string][]string{"libvirt": {"kvm-01", "kvm-02"}, "vm": {"kvm-01", "kvm-02"}, "storage[data]": {"other"}} {
					if got := nodesOf(p, block); !slices.Equal(got, want) {
						t.Errorf("%s selects %v, want %v", block, got, want)
					}
				}
			})
		}
	}
}

// largePlan has 1000 clients in 50 pools and 50 entries of storage, each for one of the
// pools, or for all of the clients by their names.
func largePlan(byName bool) *DeploymentPlan {
	p := &DeploymentPlan{Inventory: InventoryConfig{Masters: []NodeConfig{{Host: "10.0.0.1", Hostname: "m-01"}}}}
	var names []string
	for i := range 1000 {
		name := fmt.Sprintf("client-%04d", i)
		names = append(names, name)
		p.Inventory.Clients = append(p.Inventory.Clients, NodeConfig{Host: fmt.Sprintf("10.1.%d.%d", i/250, i%250+1), Hostname: name,
			ClientSettings: &ClientSettings{NodePool: fmt.Sprintf("pool-%02d", i%50)}})
	}
	p.Libvirt = &LibvirtConfig{}
	p.VM = &VMConfig{Pools: []VMPool{{Name: "local", Path: "/var/lib/norca-vms"}}}
	for i := range 50 {
		c := StorageConfig{Name: fmt.Sprintf("disk-%02d", i), Device: fmt.Sprintf("%s-%02d", testDisk, i), Mount: fmt.Sprintf("/srv/disk-%02d", i)}
		if byName {
			c.Hosts = names
		} else {
			c.NodePools = []string{fmt.Sprintf("pool-%02d", i)}
		}
		p.Storage = append(p.Storage, c)
		if !byName {
			p.Libvirt.NodePools = append(p.Libvirt.NodePools, c.NodePools[0])
			p.VM.NodePools = p.Libvirt.NodePools
		}
	}
	if byName {
		p.Libvirt.Hosts, p.VM.Hosts = names, names
	}
	p.SetDefaults()
	return p
}

func TestNodePools_Large(t *testing.T) {
	p := largePlan(false)
	begin := time.Now()
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := len(nodesOf(p, "vm")); got != 1000 {
		t.Errorf("vm selects %d nodes", got)
	}
	if got := len(nodesOf(p, "storage[disk-07]")); got != 20 {
		t.Errorf("the entry of one pool selects %d nodes", got)
	}
	t.Logf("%s", time.Since(begin))
}

func BenchmarkSelection(b *testing.B) {
	for _, byName := range []bool{false, true} {
		p := largePlan(byName)
		b.Run(fmt.Sprintf("byName=%t", byName), func(b *testing.B) {
			for b.Loop() {
				if err := p.Validate(); err != nil {
					b.Fatal(err)
				}
				p.SelectedNodes()
			}
		})
	}
}
