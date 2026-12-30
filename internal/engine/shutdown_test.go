// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// drainPlan is a plan with a master, a Linux client and a Windows client;
// edit sets the settings of a case.
func drainPlan(t *testing.T, edit func(p *config.DeploymentPlan)) *config.DeploymentPlan {
	t.Helper()
	p := &config.DeploymentPlan{
		Network: config.NetworkConfig{BindAddress: "0.0.0.0"},
		Inventory: config.InventoryConfig{
			Masters: []config.NodeConfig{{Host: "10.0.0.1", Hostname: "s1", ClientSettings: &config.ClientSettings{}}},
			Clients: []config.NodeConfig{
				{Host: "10.0.1.1", Hostname: "w1", ClientSettings: &config.ClientSettings{}},
				{Host: "10.0.1.2", Hostname: "win1", Platform: "windows", ClientSettings: &config.ClientSettings{}},
			},
		},
	}
	if edit != nil {
		edit(p)
	}
	p.SetDefaults()
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	return p
}

// topLevelLeaveOnInterrupt parses a norca.hcl and returns its top-level
// leave_on_interrupt, "" when it has none.
func topLevelLeaveOnInterrupt(t *testing.T, src string) string {
	t.Helper()
	file, diags := hclsyntax.ParseConfig([]byte(src), "norca.hcl", hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatalf("norca.hcl does not parse: %v\n%s", diags, src)
	}
	attr, ok := file.Body.(*hclsyntax.Body).Attributes["leave_on_interrupt"]
	if !ok {
		return ""
	}
	v, diags := attr.Expr.Value(nil)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	return v.GoString()
}

// A client of Linux with drain_on_shutdown gets leave_on_interrupt at the
// top level of norca.hcl, so that SIGINT drains it; never
// leave_on_terminate, which would make the SIGTERM of an apply restart
// drain it too. A client without the block, a master and a Windows client
// get none.
func TestGenerateLeaveOnInterrupt(t *testing.T) {
	p := drainPlan(t, func(p *config.DeploymentPlan) {
		p.ClientDefaults = &config.ClientSettings{DrainOnShutdown: &config.DrainOnShutdownConfig{Deadline: "2m"}}
	})
	gen := func(n *config.NodeConfig, isMaster bool) string {
		return GenerateNorcaConfig(n, p, storage.ResolveNodePaths(n, p), isMaster, GenOptions{})
	}

	client := gen(&p.Inventory.Clients[0], false)
	if got := topLevelLeaveOnInterrupt(t, client); got != "cty.True" {
		t.Fatalf("client leave_on_interrupt = %q, want true:\n%s", got, client)
	}
	if strings.Count(client, "leave_on_interrupt") != 1 || strings.Contains(client, "leave_on_terminate") {
		t.Fatalf("client norca.hcl:\n%s", client)
	}
	if !strings.Contains(client, "drain_on_shutdown {\n    deadline           = \"2m\"") {
		t.Fatalf("client lacks its drain_on_shutdown block:\n%s", client)
	}
	if !hasLeaveOnInterrupt([]byte(client)) {
		t.Fatal("the decommission would not find the line of the generator and would write it again")
	}

	for name, hcl := range map[string]string{
		"master":         gen(&p.Inventory.Masters[0], true),
		"windows client": gen(&p.Inventory.Clients[1], false),
	} {
		if got := topLevelLeaveOnInterrupt(t, hcl); got != "" {
			t.Errorf("%s: leave_on_interrupt = %s:\n%s", name, got, hcl)
		}
	}

	none := drainPlan(t, nil)
	if hcl := GenerateNorcaConfig(&none.Inventory.Clients[0], none, storage.ResolveNodePaths(&none.Inventory.Clients[0], none), false, GenOptions{}); strings.Contains(hcl, "leave_on_interrupt") {
		t.Fatalf("a client without drain_on_shutdown got leave_on_interrupt:\n%s", hcl)
	}
}

// The decommission finds a top-level leave_on_interrupt however it is
// spaced, and only at the top level.
func TestHasLeaveOnInterrupt(t *testing.T) {
	for name, tc := range map[string]struct {
		hcl  string
		want bool
	}{
		"generator":    {"log_level  = \"INFO\"\n\n# drain\nleave_on_interrupt = true\n\nports {\n}\n", true},
		"decommission": {"server {\n  enabled = true\n}\n" + leaveOnInterrupt, true},
		"spaced":       {"leave_on_interrupt   =   true  \n", true},
		"crlf":         {"name = \"w1\"\r\nleave_on_interrupt = true\r\n", true},
		"last line":    {"name = \"w1\"\nleave_on_interrupt = true", true},
		"false":        {"leave_on_interrupt = false\n", false},
		"in a block":   {"client {\n  leave_on_interrupt = true\n}\n", false},
		"commented":    {"# leave_on_interrupt = true\n", false},
		"none":         {"server {\n  enabled = true\n}\n", false},
	} {
		if got := hasLeaveOnInterrupt([]byte(tc.hcl)); got != tc.want {
			t.Errorf("%s: hasLeaveOnInterrupt = %t, want %t", name, got, tc.want)
		}
	}
}

// The stop timeout of a node's service covers its drain on shutdown, and a
// server's worker_shutdown_timeout; every other node gets 90 seconds.
func TestAgentUnit(t *testing.T) {
	drain := func(d *config.DrainOnShutdownConfig, extra string) func(p *config.DeploymentPlan) {
		return func(p *config.DeploymentPlan) {
			p.Inventory.Clients[0].ClientSettings = &config.ClientSettings{DrainOnShutdown: d, Extra: extra}
			p.Inventory.Clients[1].ClientSettings = &config.ClientSettings{DrainOnShutdown: d, Extra: extra}
		}
	}
	for name, tc := range map[string]struct {
		edit        func(p *config.DeploymentPlan)
		node        func(p *config.DeploymentPlan) (*config.NodeConfig, bool)
		wantTimeout time.Duration
		wantNone    bool
	}{
		"client without drain": {
			wantTimeout: 90 * time.Second,
		},
		"default deadline": {
			edit:        drain(&config.DrainOnShutdownConfig{}, ""),
			wantTimeout: time.Hour + 2*time.Minute,
		},
		"deadline": {
			edit:        drain(&config.DrainOnShutdownConfig{Deadline: "2m"}, ""),
			wantTimeout: 4 * time.Minute,
		},
		"force": {
			edit:        drain(&config.DrainOnShutdownConfig{Deadline: "1h", Force: true}, ""),
			wantTimeout: 2*time.Minute + 30*time.Second,
		},
		"force with the max_kill_timeout of extra": {
			edit:        drain(&config.DrainOnShutdownConfig{Force: true}, "max_kill_timeout = \"60s\"\n"),
			wantTimeout: 3 * time.Minute,
		},
		"force with max_kill_timeout": {
			edit: func(p *config.DeploymentPlan) {
				p.ClientDefaults = &config.ClientSettings{MaxKillTimeout: "90s"}
				p.Inventory.Clients[0].ClientSettings = &config.ClientSettings{DrainOnShutdown: &config.DrainOnShutdownConfig{Force: true}}
			},
			wantTimeout: 3*time.Minute + 30*time.Second,
		},
		"force on a VM host": {
			edit: func(p *config.DeploymentPlan) {
				drain(&config.DrainOnShutdownConfig{Force: true}, "")(p)
				p.Libvirt = &config.LibvirtConfig{}
				p.VM = &config.VMConfig{Pools: []config.VMPool{{Name: "local", Path: "/srv/vms"}}}
			},
			wantTimeout: 7 * time.Minute,
		},
		"no deadline": {
			edit:     drain(&config.DrainOnShutdownConfig{Deadline: "0"}, ""),
			wantNone: true,
		},
		"windows client": {
			edit:        drain(&config.DrainOnShutdownConfig{Deadline: "0"}, ""),
			node:        func(p *config.DeploymentPlan) (*config.NodeConfig, bool) { return &p.Inventory.Clients[1], false },
			wantTimeout: 90 * time.Second,
		},
		"master": {
			node:        func(p *config.DeploymentPlan) (*config.NodeConfig, bool) { return &p.Inventory.Masters[0], true },
			wantTimeout: 90 * time.Second,
		},
		"master with a short worker wait": {
			edit: func(p *config.DeploymentPlan) {
				p.Inventory.Masters[0].ServerSettings = &config.ServerSettings{WorkerShutdownTimeout: "10s"}
			},
			node:        func(p *config.DeploymentPlan) (*config.NodeConfig, bool) { return &p.Inventory.Masters[0], true },
			wantTimeout: 90 * time.Second,
		},
		"master with a long worker wait": {
			edit: func(p *config.DeploymentPlan) {
				p.Inventory.Masters[0].ServerSettings = &config.ServerSettings{WorkerShutdownTimeout: "5m"}
			},
			node:        func(p *config.DeploymentPlan) (*config.NodeConfig, bool) { return &p.Inventory.Masters[0], true },
			wantTimeout: 6 * time.Minute,
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := drainPlan(t, tc.edit)
			node, isMaster := &p.Inventory.Clients[0], false
			if tc.node != nil {
				node, isMaster = tc.node(p)
			}
			unit := agentUnit(p, node, isMaster)
			if unit.NoStopTimeout != tc.wantNone {
				t.Fatalf("NoStopTimeout = %t, want %t", unit.NoStopTimeout, tc.wantNone)
			}
			if !tc.wantNone && unit.StopTimeout != tc.wantTimeout {
				t.Fatalf("StopTimeout = %s, want %s", unit.StopTimeout, tc.wantTimeout)
			}
			if unit.FDLimit != p.Tuning.FileDescriptorLimit {
				t.Fatalf("FDLimit = %d, want the plan's %d", unit.FDLimit, p.Tuning.FileDescriptorLimit)
			}
		})
	}
}

// The unit the apply installs on a node is rendered with its stop timeout.
func TestInstalledUnitHasTheStopTimeout(t *testing.T) {
	p := drainPlan(t, func(p *config.DeploymentPlan) {
		p.Inventory.Clients[0].ClientSettings = &config.ClientSettings{DrainOnShutdown: &config.DrainOnShutdownConfig{Deadline: "2m"}}
	})
	node := &p.Inventory.Clients[0]
	steps := service.Systemd{}.InstallSteps(storage.ResolveNodePaths(node, p), agentUnit(p, node, false))
	unit := string(steps[0].Files[0].Content)
	if !strings.Contains(unit, "\nTimeoutStopSec=240s\n") {
		t.Fatalf("unit:\n%s", unit)
	}
}

// max_kill_timeout is read from a literal of the client's extra; anything
// else is the agent's default.
func TestClientMaxKillTimeout(t *testing.T) {
	for extra, want := range map[string]time.Duration{
		"":                              30 * time.Second,
		"max_kill_timeout = \"2m\"\n":   2 * time.Minute,
		"gc_interval = \"1m\"\n":        30 * time.Second,
		"max_kill_timeout = var.x\n":    30 * time.Second,
		"max_kill_timeout = \"soon\"\n": 30 * time.Second,
		"max_kill_timeout = 5\n":        30 * time.Second,
		"options {\n  a = \"b\"\n}\nmax_kill_timeout = \"45s\"\n": 45 * time.Second,
		"not hcl {": 30 * time.Second,
	} {
		if got := clientMaxKillTimeout(&config.ClientSettings{Extra: extra}); got != want {
			t.Errorf("extra %q: %s, want %s", extra, got, want)
		}
	}
	// The typed key comes first; validate refuses it with a max_kill_timeout
	// in extra, and a value that is no duration.
	for _, tc := range []struct {
		cs   config.ClientSettings
		want time.Duration
	}{
		{config.ClientSettings{MaxKillTimeout: "2m"}, 2 * time.Minute},
		{config.ClientSettings{MaxKillTimeout: "0"}, 0},
		{config.ClientSettings{MaxKillTimeout: "-5s"}, 30 * time.Second},
		{config.ClientSettings{MaxKillTimeout: "45s", Extra: "max_kill_timeout = \"2m\"\n"}, 45 * time.Second},
		{config.ClientSettings{MaxKillTimeout: "45s", Extra: "gc_interval = \"1m\"\n"}, 45 * time.Second},
	} {
		if got := clientMaxKillTimeout(&tc.cs); got != tc.want {
			t.Errorf("%+v: %s, want %s", tc.cs, got, tc.want)
		}
	}
	if got := clientMaxKillTimeout(nil); got != 30*time.Second {
		t.Errorf("no settings: %s, want 30s", got)
	}
}

// clientBlockMaxKillTimeout parses a norca.hcl and returns max_kill_timeout
// of its client block, "" when it has none.
func clientBlockMaxKillTimeout(t *testing.T, src string) string {
	t.Helper()
	file, diags := hclsyntax.ParseConfig([]byte(src), "norca.hcl", hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatalf("norca.hcl does not parse: %v\n%s", diags, src)
	}
	got := ""
	for _, b := range file.Body.(*hclsyntax.Body).Blocks {
		if b.Type != "client" {
			continue
		}
		if attr, ok := b.Body.Attributes["max_kill_timeout"]; ok {
			v, diags := attr.Expr.Value(nil)
			if diags.HasErrors() {
				t.Fatal(diags)
			}
			got = v.AsString()
		}
	}
	return got
}

// The generator writes max_kill_timeout into the client block of an
// inventory client and of the template of a scaled node when the plan sets
// it, and nothing otherwise.
func TestGenerateMaxKillTimeout(t *testing.T) {
	gen := func(p *config.DeploymentPlan) string {
		n := &p.Inventory.Clients[0]
		return GenerateNorcaConfig(n, p, storage.ResolveNodePaths(n, p), false, GenOptions{})
	}
	set := drainPlan(t, func(p *config.DeploymentPlan) {
		p.ClientDefaults = &config.ClientSettings{MaxKillTimeout: "45s"}
	})
	if got := clientBlockMaxKillTimeout(t, gen(set)); got != "45s" {
		t.Fatalf("client max_kill_timeout = %q, want 45s:\n%s", got, gen(set))
	}
	if hcl := gen(drainPlan(t, nil)); strings.Contains(hcl, "max_kill_timeout") {
		t.Fatalf("max_kill_timeout written without a plan value:\n%s", hcl)
	}

	scaled := strings.Replace(nodeScalingPlan, "client_defaults:\n", "client_defaults:\n  max_kill_timeout: 2m\n", 1)
	cfg := renderTemplate(t, GenerateNodeTemplate(loadPlan(t, scaled)), nodeData(""))
	// The template quotes its meta keys, which only HCL 1 parses: the line
	// is checked, at the indentation of the client block.
	if strings.Count(cfg, "max_kill_timeout") != 1 || !strings.Contains(cfg, "\n  max_kill_timeout = \"2m\"\n") {
		t.Fatalf("scaled node lacks max_kill_timeout = 2m:\n%s", cfg)
	}
	if cfg := renderTemplate(t, GenerateNodeTemplate(loadPlan(t, nodeScalingPlan)), nodeData("")); strings.Contains(cfg, "max_kill_timeout") {
		t.Fatalf("max_kill_timeout written without a plan value:\n%s", cfg)
	}
}

// A scaled machine runs the service of an inventory client, whose stop sends
// SIGINT: its template has leave_on_interrupt with drain_on_shutdown, so
// that the stop drains the node, and its unit the stop timeout of the drain.
func TestScaledNodeDrainOnShutdown(t *testing.T) {
	drained := strings.Replace(nodeScalingPlan, "client_defaults:\n",
		"client_defaults:\n  drain_on_shutdown: {deadline: 2m}\n", 1)
	cfg := renderTemplate(t, GenerateNodeTemplate(loadPlan(t, drained)), nodeData(""))
	if !hasLeaveOnInterrupt([]byte(cfg)) {
		t.Fatalf("no top-level leave_on_interrupt = true:\n%s", cfg)
	}
	if strings.Count(cfg, "leave_on_interrupt") != 1 || strings.Contains(cfg, "leave_on_terminate") ||
		!strings.Contains(cfg, "drain_on_shutdown {\n    deadline           = \"2m\"") {
		t.Fatalf("the template:\n%s", cfg)
	}
	if cfg := renderTemplate(t, GenerateNodeTemplate(loadPlan(t, nodeScalingPlan)), nodeData("")); strings.Contains(cfg, "leave_on_interrupt") {
		t.Fatalf("a scaled node without drain_on_shutdown got leave_on_interrupt:\n%s", cfg)
	}

	withDrain := func(plan string) string {
		return strings.Replace(plan, "node_scaling:", "client_defaults:\n  drain_on_shutdown: {deadline: 2m}\nnode_scaling:", 1)
	}
	for name, tc := range map[string]struct {
		plan string
		want string
	}{
		"systemd":               {withDrain(machinePlan(officialRelease, joinMachine)), "\nTimeoutStopSec=240s\n"},
		"systemd without drain": {machinePlan(officialRelease, joinMachine), "\nTimeoutStopSec=90s\n"},
		"openrc":                {withDrain(alpineMachinePlan()), `retry="SIGINT/240/SIGKILL/5"`},
		"openrc without drain":  {alpineMachinePlan(), `retry="SIGINT/90/SIGKILL/5"`},
	} {
		t.Run(name, func(t *testing.T) {
			if script := generate(t, loadPlan(t, tc.plan), MachineScriptOptions{}); !strings.Contains(script, tc.want) {
				t.Fatalf("the install script has no %q", tc.want)
			}
		})
	}
}
