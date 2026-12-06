// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/hosts"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// hostsNode answers the check of the hosts step with answer (norca-step
// yes: the file is as it should be).
func hostsNode(answer string) *connector.FakeConnector {
	f := connector.NewFakeConnector()
	f.Handler = func(cmd string) (string, error, bool) {
		if strings.HasPrefix(cmd, "# check: "+hosts.StepName+"\n") {
			return answer + "\n", nil, true
		}
		return "", nil, true
	}
	return f
}

func hostsRunner(h *config.HostsConfig, platform string) (*Runner, *target) {
	plan := &config.DeploymentPlan{Inventory: config.InventoryConfig{Masters: []config.NodeConfig{
		{Host: "10.0.0.1", Hostname: "server-1", Platform: platform},
	}}}
	plan.Hosts = h
	plan.SetDefaults()
	r := NewRunner(plan, nil)
	return r, &target{node: &r.plan.Inventory.Masters[0], isMaster: true}
}

func TestConfigureHosts(t *testing.T) {
	section := &config.HostsConfig{Servers: true, Entries: []config.HostsEntry{{Address: "10.0.5.20", Names: []string{"db-1"}}}}

	t.Run("a section that differs is written", func(t *testing.T) {
		r, tg := hostsRunner(section, "linux")
		conn := hostsNode("norca-step no")
		tg.conn = conn
		if err := r.configureHosts(tg); err != nil {
			t.Fatal(err)
		}
		applies := conn.CommandsWithPrefix("# apply: " + hosts.StepName + "\n")
		if len(applies) != 1 || !strings.Contains(applies[0], "10.0.0.1 server-1\n10.0.5.20 db-1\n") {
			t.Fatalf("applies %q", applies)
		}
		if !tg.wrote || tg.changed {
			t.Fatalf("wrote %t, restart %t: the step changes the node and needs no restart", tg.wrote, tg.changed)
		}
	})

	t.Run("a section as the plan says is left", func(t *testing.T) {
		r, tg := hostsRunner(section, "linux")
		conn := hostsNode("norca-step yes")
		tg.conn = conn
		if err := r.configureHosts(tg); err != nil {
			t.Fatal(err)
		}
		if len(conn.CommandsWithPrefix("# apply: ")) != 0 || tg.wrote {
			t.Fatalf("commands %q", conn.Commands)
		}
	})

	t.Run("a plan without the section removes one", func(t *testing.T) {
		r, tg := hostsRunner(nil, "linux")
		conn := hostsNode("norca-step no")
		tg.conn = conn
		if err := r.configureHosts(tg); err != nil {
			t.Fatal(err)
		}
		checks := conn.CommandsWithPrefix("# check: " + hosts.StepName + "\n")
		applies := conn.CommandsWithPrefix("# apply: " + hosts.StepName + "\n")
		if len(checks) != 1 || !strings.Contains(checks[0], "! hosts_has '/etc/hosts'") || len(applies) != 1 {
			t.Fatalf("checks %q, applies %q", checks, applies)
		}
	})

	t.Run("a Windows node is left out", func(t *testing.T) {
		r, tg := hostsRunner(section, "windows")
		conn := hostsNode("norca-step no")
		tg.conn = conn
		if err := r.configureHosts(tg); err != nil {
			t.Fatal(err)
		}
		if len(conn.Commands) != 0 {
			t.Fatalf("commands on a Windows node: %q", conn.Commands)
		}
	})
}

func TestInstallScriptHosts(t *testing.T) {
	plain := generate(t, loadPlan(t, machinePlan(officialRelease, "")), MachineScriptOptions{})
	if strings.Contains(plain, "hosts_write") {
		t.Fatal("a plan without the hosts section writes /etc/hosts")
	}

	text := strings.Replace(machinePlan(officialRelease, ""), "node_scaling:",
		"hosts:\n  servers: true\n  entries:\n    - {address: 10.0.5.20, names: [db-1]}\nnode_scaling:", 1)
	script := generate(t, loadPlan(t, text), MachineScriptOptions{})
	write := strings.Index(script, "hosts_write '/etc/hosts' '"+hosts.Begin)
	packages := strings.Index(script, "log \"host packages\"")
	if write < 0 || packages < 0 || write > packages {
		t.Fatalf("hosts %d, host packages %d: the names come first:\n%s", write, packages, script)
	}
	if !strings.Contains(script, "10.0.0.1 s1\n10.0.5.20 db-1\n") {
		t.Fatalf("the script lacks the lines:\n%s", script)
	}
}
