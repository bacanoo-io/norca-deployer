// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"reflect"
	"strings"
	"testing"
)

func TestClientDefaultsMerge(t *testing.T) {
	p := &DeploymentPlan{
		ClientDefaults: &ClientSettings{
			NodeClass:       "general",
			NodePool:        "apps",
			Drivers:         []string{"docker", "exec"},
			Meta:            map[string]string{"zone": "a", "storage": "hdd"},
			Reserved:        &ReservedConfig{CPU: 200, Memory: 256},
			DrainOnShutdown: &DrainOnShutdownConfig{Deadline: "30m"},
		},
		Inventory: InventoryConfig{
			Masters: []NodeConfig{
				{Host: "10.0.0.1"}, // server only: no client settings
				{Host: "10.0.0.2", ClientSettings: &ClientSettings{}}, // server with client
			},
			Clients: []NodeConfig{
				{Host: "10.0.1.1"},
				{Host: "10.0.1.2", ClientSettings: &ClientSettings{
					NodeClass: "gpu",
					Drivers:   []string{"exec"},
					Meta:      map[string]string{"storage": "ssd", "gpu": "a100"},
				}},
			},
		},
	}
	p.SetDefaults()

	if p.Inventory.Masters[0].ClientSettings != nil {
		t.Fatal("a server without client_settings got a client")
	}
	if cs := p.Inventory.Masters[1].ClientSettings; cs.NodePool != "apps" || cs.Reserved == nil {
		t.Fatalf("server with client: %+v", cs)
	}
	plain := p.Inventory.Clients[0].ClientSettings
	if plain.NodeClass != "general" || !reflect.DeepEqual(plain.Drivers, []string{"docker", "exec"}) ||
		plain.Meta["zone"] != "a" || plain.DrainOnShutdown.Deadline != "30m" {
		t.Fatalf("defaults not applied: %+v", plain)
	}
	gpu := p.Inventory.Clients[1].ClientSettings
	want := map[string]string{"zone": "a", "storage": "ssd", "gpu": "a100"}
	if gpu.NodeClass != "gpu" || gpu.NodePool != "apps" || !reflect.DeepEqual(gpu.Drivers, []string{"exec"}) || !reflect.DeepEqual(gpu.Meta, want) {
		t.Fatalf("node values must win, meta merged: %+v", gpu)
	}
	// The defaults themselves are not changed by the merge.
	if p.ClientDefaults.Meta["storage"] != "hdd" {
		t.Fatal("client_defaults.meta was modified")
	}
}

// A master does not take drain_on_shutdown from client_defaults, and
// validate warns, naming it: the drain needs leave_on_interrupt, which would
// make its server leave Raft on every stop. The clients still take it. In
// the client_settings of a master the block is refused.
func TestMasterDrainOnShutdown(t *testing.T) {
	p := &DeploymentPlan{
		ClientDefaults: &ClientSettings{NodePool: "apps", DrainOnShutdown: &DrainOnShutdownConfig{Deadline: "2m"}},
		Inventory: InventoryConfig{
			Masters: []NodeConfig{
				{Host: "10.0.0.1", Hostname: "s1"},                                    // no client
				{Host: "10.0.0.2", Hostname: "s2", ClientSettings: &ClientSettings{}}, // a client too
				{Host: "10.0.0.3", Hostname: "s3", ClientSettings: &ClientSettings{}}, // a client too
			},
			Clients: []NodeConfig{{Host: "10.0.1.1", Hostname: "w1"}},
		},
	}
	p.SetDefaults()
	if err := p.Validate(); err != nil {
		t.Fatalf("an inherited drain_on_shutdown is refused: %v", err)
	}
	for _, m := range p.Inventory.Masters[1:] {
		if m.ClientSettings.DrainOnShutdown != nil {
			t.Fatalf("master %s took drain_on_shutdown from client_defaults", m.Hostname)
		}
		if m.ClientSettings.NodePool != "apps" {
			t.Fatalf("master %s lost the other client defaults: %+v", m.Hostname, m.ClientSettings)
		}
	}
	if d := p.Inventory.Clients[0].ClientSettings.DrainOnShutdown; d == nil || d.Deadline != "2m" {
		t.Fatalf("the client did not take drain_on_shutdown: %+v", d)
	}
	var warning string
	for _, w := range p.Warnings() {
		if strings.Contains(w, "drain_on_shutdown") {
			warning = w
		}
	}
	if !strings.Contains(warning, "s2, s3") || strings.Contains(warning, "s1") {
		t.Fatalf("warning = %q, want one naming s2 and s3 (not s1, which runs no client)", warning)
	}

	// Without client_defaults.drain_on_shutdown there is nothing to warn.
	q := &DeploymentPlan{
		ClientDefaults: &ClientSettings{NodePool: "apps"},
		Inventory:      InventoryConfig{Masters: []NodeConfig{{Host: "10.0.0.2", ClientSettings: &ClientSettings{}}}},
	}
	q.SetDefaults()
	for _, w := range q.Warnings() {
		if strings.Contains(w, "drain_on_shutdown") {
			t.Fatalf("unexpected warning: %s", w)
		}
	}

	// The master's own block is refused.
	own := &DeploymentPlan{
		Inventory: InventoryConfig{Masters: []NodeConfig{{Host: "10.0.0.2", Hostname: "s2",
			ClientSettings: &ClientSettings{DrainOnShutdown: &DrainOnShutdownConfig{}}}}},
	}
	own.SetDefaults()
	err := own.Validate()
	if err == nil || !strings.Contains(err.Error(), "master s2: client_settings.drain_on_shutdown is not allowed") {
		t.Fatalf("got %v, want the refusal of drain_on_shutdown on master s2", err)
	}
}

// A Windows client with drain_on_shutdown gets no leave_on_interrupt, and
// validate says so.
func TestWindowsDrainOnShutdownWarning(t *testing.T) {
	p := &DeploymentPlan{
		Inventory: InventoryConfig{
			Masters: []NodeConfig{{Host: "10.0.0.1"}},
			Clients: []NodeConfig{
				{Host: "10.0.1.1", Hostname: "win1", Platform: "windows", ClientSettings: &ClientSettings{DrainOnShutdown: &DrainOnShutdownConfig{}}},
				{Host: "10.0.1.2", Hostname: "lin1", ClientSettings: &ClientSettings{DrainOnShutdown: &DrainOnShutdownConfig{}}},
			},
		},
	}
	p.SetDefaults()
	var warning string
	for _, w := range p.Warnings() {
		if strings.Contains(w, "Windows clients") {
			warning = w
		}
	}
	if !strings.Contains(warning, "win1") || strings.Contains(warning, "lin1") {
		t.Fatalf("warning = %q, want one naming win1 only", warning)
	}
}

// max_kill_timeout is refused when the agent would refuse it: a value that is
// no Go duration, or a client block with the key twice (the typed key and
// extra). The agent takes a negative duration and so does validate. The
// settings checked are the merged ones: a typed key of client_defaults and
// the extra of a node or of node_scaling.client meet in one client block.
func TestMaxKillTimeoutValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		defaults, client, scaling *ClientSettings
		want                      string // "" for a valid plan
	}{
		"duration":            {client: &ClientSettings{MaxKillTimeout: "45s"}},
		"negative":            {client: &ClientSettings{MaxKillTimeout: "-5s"}},
		"zero":                {client: &ClientSettings{MaxKillTimeout: "0"}},
		"extra only":          {client: &ClientSettings{Extra: "max_kill_timeout = \"45s\"\n"}},
		"no duration":         {client: &ClientSettings{MaxKillTimeout: "soon"}, want: "client 10.0.1.1: max_kill_timeout"},
		"no unit":             {client: &ClientSettings{MaxKillTimeout: "5"}, want: "max_kill_timeout"},
		"defaults":            {defaults: &ClientSettings{MaxKillTimeout: "1x"}, want: "client_defaults: max_kill_timeout"},
		"node scaling":        {scaling: &ClientSettings{MaxKillTimeout: "1x"}, want: "node_scaling.client: max_kill_timeout"},
		"twice":               {client: &ClientSettings{MaxKillTimeout: "45s", Extra: "max_kill_timeout = \"1m\"\n"}, want: "twice"},
		"twice, merged":       {defaults: &ClientSettings{MaxKillTimeout: "45s"}, client: &ClientSettings{Extra: "max_kill_timeout = \"1m\"\n"}, want: "client 10.0.1.1: max_kill_timeout is set"},
		"twice, scaled":       {defaults: &ClientSettings{MaxKillTimeout: "45s"}, scaling: &ClientSettings{Extra: "max_kill_timeout = \"1m\"\n"}, want: "node_scaling.client: max_kill_timeout is set"},
		"in a block of extra": {client: &ClientSettings{MaxKillTimeout: "45s", Extra: "host_volume \"a\" {\n  max_kill_timeout = \"1m\"\n}\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := &DeploymentPlan{
				Network:        NetworkConfig{BindAddress: "0.0.0.0"},
				ClientDefaults: tc.defaults,
				Inventory: InventoryConfig{
					Masters: []NodeConfig{{Host: "10.0.0.1"}},
					Clients: []NodeConfig{{Host: "10.0.1.1", ClientSettings: tc.client}},
				},
			}
			if tc.scaling != nil {
				p.NodeScaling = &NodeScalingConfig{Client: tc.scaling}
			}
			p.SetDefaults()
			err := p.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate = %v, want an error with %q", err, tc.want)
			}
		})
	}
}

// A client takes max_kill_timeout from client_defaults when it sets none.
func TestMaxKillTimeoutDefaults(t *testing.T) {
	d := &ClientSettings{MaxKillTimeout: "45s"}
	if got := MergeClientSettings(d, &ClientSettings{}).MaxKillTimeout; got != "45s" {
		t.Fatalf("merged = %q, want the default 45s", got)
	}
	if got := MergeClientSettings(d, &ClientSettings{MaxKillTimeout: "2m"}).MaxKillTimeout; got != "2m" {
		t.Fatalf("merged = %q, want the node's 2m", got)
	}
}

func TestNodeSettingsValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		cs   ClientSettings
		pool []NodePoolConfig
		dyn  *PortRange
		want string
	}{
		"meta key":        {cs: ClientSettings{Meta: map[string]string{"bad key": "x"}}, want: "meta key"},
		"pool all":        {cs: ClientSettings{NodePool: "all"}, want: "node_pool"},
		"host network":    {cs: ClientSettings{HostNetworks: []HostNetworkConfig{{Name: "public"}}}, want: "interface or cidr"},
		"bad cidr":        {cs: ClientSettings{HostNetworks: []HostNetworkConfig{{Name: "p", CIDR: "10.0.0.0/33"}}}, want: "host network p"},
		"reserved ports":  {cs: ClientSettings{Reserved: &ReservedConfig{ReservedPorts: "22;80"}}, want: "reserved_ports"},
		"drain deadline":  {cs: ClientSettings{DrainOnShutdown: &DrainOnShutdownConfig{Deadline: "soon"}}, want: "deadline"},
		"pool definition": {pool: []NodePoolConfig{{Name: "all"}}, want: "node_pools[0]"},
		// Norca refuses to change its built-in pools (doc/errors.md 3.5).
		"pool definition default": {pool: []NodePoolConfig{{Name: "default"}}, want: "node_pools[0]"},
		"port range":              {dyn: &PortRange{Min: 30000, Max: 20000}, want: "dynamic_ports"},
		// The agent's own ports are not for the tasks (doc/errors.md 3.9).
		"agent ports": {dyn: &PortRange{Min: 4000, Max: 5000}, want: "network.ports.http"},
	} {
		cs := tc.cs
		p := &DeploymentPlan{
			Network:   NetworkConfig{BindAddress: "0.0.0.0", DynamicPorts: tc.dyn},
			NodePools: tc.pool,
			Inventory: InventoryConfig{Masters: []NodeConfig{{Host: "10.0.0.1"}}, Clients: []NodeConfig{{Host: "10.0.1.1", ClientSettings: &cs}}},
		}
		p.SetDefaults()
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}
}

// node_scaling.client goes into the agent template of the scaled nodes: it
// is checked like client_defaults.
func TestNodeScalingClientValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		cs   ClientSettings
		want string
	}{
		"meta key":       {cs: ClientSettings{Meta: map[string]string{"bad key!": "x"}}, want: "meta key"},
		"pool all":       {cs: ClientSettings{NodePool: "all"}, want: "node_pool"},
		"reserved":       {cs: ClientSettings{Reserved: &ReservedConfig{CPU: -5}}, want: "reserved values"},
		"device":         {cs: ClientSettings{RawExecAllowedDevices: []string{"/etc/passwd"}}, want: "raw_exec_allowed_devices"},
		"drain deadline": {cs: ClientSettings{DrainOnShutdown: &DrainOnShutdownConfig{Deadline: "banana"}}, want: "deadline"},
	} {
		t.Run(name, func(t *testing.T) {
			cs := tc.cs
			p := validPlan()
			p.NodeScaling = &NodeScalingConfig{Client: &cs}
			err := p.Validate()
			if err == nil || !strings.Contains(err.Error(), "node_scaling.client") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want node_scaling.client: %q", err, tc.want)
			}
		})
	}
}

// The extra of the client is read by the agent, whose HCL takes a number that
// Go has no type for into a text, such as the meta of the client.
func TestParse_LargeNumberInExtra(t *testing.T) {
	for _, number := range []string{"12345678901234567890", "1e999"} {
		extra := "meta {\n  id = " + number + "\n}\n"
		for format, src := range map[Format]string{
			FormatYAML: "inventory: {masters: [{host: 10.0.0.1, client_settings: {extra: \"meta { id = " + number + " }\"}}]}\n",
			FormatHCL:  "inventory {\n  masters {\n    host = \"10.0.0.1\"\n    client_settings {\n      extra {\n" + extra + "      }\n    }\n  }\n}\n",
		} {
			p, err := Parse([]byte(src), format, "")
			if err != nil {
				t.Errorf("%s, %s: %v", format, number, err)
			} else if got := p.Inventory.Masters[0].ClientSettings.Extra; !strings.Contains(got, number) {
				t.Errorf("%s: the extra is %q", format, got)
			}
		}
	}
}
