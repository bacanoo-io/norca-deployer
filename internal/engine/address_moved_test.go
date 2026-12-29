// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/state"
)

// withoutVMs takes the migration of VMs out of a plan, which has addresses of its own.
func withoutVMs(plan string) string {
	return strings.Replace(plan, "libvirt: {migration: {enabled: true}}\n", "", 1)
}

// agentAddresses are the addresses with which the agents last started, by the list of installed
// nodes.
func (c *readCluster) agentAddresses(t *testing.T) map[string]string {
	t.Helper()
	inst, err := state.OpenReadOnly(c.plan, nil).LoadInstalled(c.plan.Metadata.Region)
	if err != nil {
		t.Fatal(err)
	}
	res := map[string]string{}
	for key, e := range inst.Nodes {
		res[key] = e.AgentAddress
	}
	return res
}

// restarted are the hosts whose agent an apply restarted.
func (l *limitedRun) restarted() []string {
	var res []string
	for _, host := range slices.Sorted(maps.Keys(l.logs)) {
		if l.logs[host].restarts() > 0 {
			res = append(res, host)
		}
	}
	return res
}

// restarting are the nodes of a plan whose agent restarts, with the reason.
func restarting(nodes []NodePlan) map[string]string {
	res := map[string]string{}
	for _, n := range nodes {
		if n.Restart {
			res[n.Key] = n.Reason
		}
	}
	return res
}

// noLongerNew says that the hosts were set up by an apply.
func (c *readCluster) noLongerNew() {
	for _, h := range c.hosts {
		h.fresh, h.writes = false, 0
	}
}

// The files of a client do not have its own address, so nothing else tells an apply that its
// agent has to restart after the address on the card changed: the other clients would ask the
// old address. A plan says it before, and the next apply leaves the agent alone.
func TestApply_ClientMoved(t *testing.T) {
	windows := strings.Replace(cardPlanYAML, "hostname: c1, cluster_interface: wg0", `hostname: c1, platform: windows, cluster_interface: "Ethernet 2"`, 1)
	for _, tt := range []struct{ name, plan, card string }{
		{"Linux", cardPlanYAML, "wg0"}, {"Windows", windows, "Ethernet 2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := appliedCardCluster(t, withoutVMs(tt.plan))
			want := map[string]string{"s1": "10.8.0.1", "s2": "10.8.0.2", "c1": "10.8.0.4", "c2": "10.8.0.5"}
			if got := c.agentAddresses(t); !maps.Equal(got, want) {
				t.Errorf("the list has the agents with %v, want %v", got, want)
			}
			if got := restarting(c.preview(t)); len(got) != 0 {
				t.Errorf("restarts without a change: %v", got)
			}

			hasCards(c.hosts["10.0.0.4"], "10.0.0.4 eth0", "10.8.0.24 "+tt.card)
			reasons := map[string]string{"c1": "the address on its network card changed"}
			if got := restarting(c.preview(t)); !maps.Equal(got, reasons) {
				t.Errorf("the plan restarts %v, want %v", got, reasons)
			}
			restarts := 0
			answerFirst(c.hosts["10.0.0.4"], func(cmd string) (string, error, bool) {
				if strings.Contains(cmd, "systemctl restart norca") || strings.Contains(cmd, "Start-Service -Name norca") {
					restarts++
				}
				return "", nil, false
			})
			run := c.limitedApply(t, nil)
			if run.err != nil {
				t.Fatal(run.err)
			}
			if others := slices.DeleteFunc(run.restarted(), func(host string) bool { return host == "10.0.0.4" }); restarts != 1 || len(others) != 0 {
				t.Errorf("%d restarts of the client, and restarts of %v", restarts, others)
			}
			want["c1"] = "10.8.0.24"
			if got := c.agentAddresses(t); !maps.Equal(got, want) {
				t.Errorf("the list has the agents with %v after the apply, want %v", got, want)
			}
			c.noLongerNew()
			if got := restarting(c.preview(t)); len(got) != 0 {
				t.Errorf("the next plan restarts again: %v", got)
			}
		})
	}
}

// An agent that was not healthy after its restart may still have the old address, or none. The
// next apply restarts it again, and until then a plan tells the old address: the list of the
// addresses for the others has the new one since the failed apply.
func TestApply_MovedAgentNotHealthy(t *testing.T) {
	fastPolls(t)
	c := appliedCardCluster(t, withoutVMs(cardPlanYAML))
	c.plan.Upgrade.HealthTimeout = 0
	client := c.hosts["10.0.0.4"]
	hasCards(client, "10.8.0.24 wg0")
	sick := true
	answerFirst(client, func(cmd string) (string, error, bool) {
		return "< HTTP/1.1 500 Internal Server Error\n{}", nil, sick && strings.Contains(cmd, "/v1/agent/health")
	})
	if run := c.limitedApply(t, nil); run.err == nil || !strings.Contains(run.err.Error(), "agent health 500") {
		t.Fatalf("err = %v", run.err)
	}
	if got := c.agentAddresses(t)["c1"]; got != "10.8.0.4" {
		t.Errorf("the list has the agent with %q, want the old address", got)
	}
	// Without the marker on the node too, for example after its machine was set back.
	client.remove("/var/lib/norca-deployer/restart-pending")
	c.noLongerNew()
	nodes := c.preview(t)
	if got := restarting(nodes); got["c1"] != "the address on its network card changed" {
		t.Errorf("the plan restarts %v", got)
	}
	for _, n := range nodes {
		if n.Key == "c1" && (n.Address != "10.8.0.24" || n.AddressBefore != "10.8.0.4") {
			t.Errorf("the plan has the address %s, and %q before", n.Address, n.AddressBefore)
		}
	}
	sick = false
	if run := c.limitedApply(t, nil); run.err != nil || run.logs["10.0.0.4"].restarts() != 1 {
		t.Errorf("err = %v, %d restarts", run.err, run.logs["10.0.0.4"].restarts())
	}
	if got := c.agentAddresses(t)["c1"]; got != "10.8.0.24" {
		t.Errorf("the list has the agent with %q after it", got)
	}
}

// Nobody restarts for an address that nobody kept, that was not read now, or that is another
// one only for a run which leaves the node out.
func TestApply_NoRestartForAddress(t *testing.T) {
	byPrefix := strings.Replace(strings.ReplaceAll(cardPlanYAML, ", cluster_interface: wg0", ""), "hosts: {servers: true}", "network: {interface_prefix: wg}", 1)
	for _, tt := range []struct {
		name, plan string
		cards      []string // of c1
		change     func(nodes map[string]*state.InstalledNode)
		limit      []string
		keeps      string // the address of the agent in the list after it
	}{
		{name: "a list without the field", plan: cardPlanYAML, cards: []string{"10.8.0.24 wg0"},
			change: func(nodes map[string]*state.InstalledNode) { nodes["c1"].AgentAddress = "" }, keeps: "10.8.0.24"},
		{name: "left out", plan: cardPlanYAML, cards: []string{"10.8.0.24 wg0"}, limit: []string{"c2"}, keeps: "10.8.0.4"},
		// The next apply that finds the card again compares with the address before.
		{name: "no card now", plan: byPrefix, cards: []string{"10.0.0.4 eth0"}, keeps: "10.8.0.4"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := appliedCardCluster(t, withoutVMs(tt.plan))
			hasCards(c.hosts["10.0.0.4"], tt.cards...)
			if tt.change != nil {
				c.changeList(t, tt.change)
			}
			plan, _, _ := c.limitedPreview(t, tt.limit...)
			if got := restarting(plan.Nodes); len(got) != 0 {
				t.Errorf("the plan restarts %v", got)
			}
			if run := c.limitedApply(t, nil, tt.limit...); run.err != nil || len(run.restarted()) != 0 {
				t.Errorf("err = %v, restarts of %v", run.err, run.restarted())
			}
			if got := c.agentAddresses(t)["c1"]; got != tt.keeps {
				t.Errorf("the list has the agent with %q, want %q", got, tt.keeps)
			}
		})
	}
}

// Only the selected nodes of a limited run get the new address of a server.
func TestApplyLimit_ServerMovedWarning(t *testing.T) {
	c := appliedCardCluster(t, withoutVMs(cardPlanYAML))
	hasCards(c.hosts["10.0.0.1"], "10.8.0.21 wg0")
	const says = "the server s1 had the address 10.8.0.1 before and has 10.8.0.21 (wg0) now: only the selected nodes get the new address in their lists of the servers, " +
		"and the others need an apply without --limit"
	if _, notes, _ := c.limitedPreview(t, "s1"); !slices.Contains(notes.Warnings, says) {
		t.Errorf("the plan warns %q, want %q", notes.Warnings, says)
	}
	run := c.limitedApply(t, nil, "s1")
	if run.err != nil || strings.Count(run.out, "[WARN] "+says+"\n") != 1 || strings.Contains(run.out, "change on all nodes") {
		t.Errorf("err = %v, want the line %q in\n%s", run.err, says, run.out)
	}
}

// With default_deny the servers let nobody in from outside of cluster_cidrs. The address on a card
// is known only when it was read, so nothing says that before a run.
func TestApply_CardOutsideTheRanges(t *testing.T) {
	const says = "firewall: with tuning.firewall.default_deny the servers refuse nodes whose address is in none of the cluster_cidrs: "
	const how = ". Add the network of the addresses, or name another network card"
	for _, tt := range []struct{ name, firewall, want string }{
		{"two nodes", "cluster_cidrs: [10.8.0.0/30, 10.8.0.9], default_deny: true", "c1 (10.8.0.4), c2 (10.8.0.5)"},
		{"one by its address", "cluster_cidrs: [10.8.0.0/30, 10.8.0.4], default_deny: true", "c2 (10.8.0.5)"},
		{"all in the network", "cluster_cidrs: [10.8.0.0/24], default_deny: true", ""},
		{"any address", "default_deny: true", ""},
		{"everything is open", "cluster_cidrs: [10.8.0.0/30]", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// c3 has no card, and its address is the business of the plan.
			c := cardCluster(t, "yaml", strings.Replace(withoutVMs(cardPlanYAML), "apply_firewall_rules: true", "apply_firewall_rules: true, firewall: {"+tt.firewall+"}", 1)+
				"    - {host: 10.0.0.6, hostname: c3}\n")
			r := c.runner()
			if _, err := c.previewWith(t, r); err != nil {
				t.Fatal(err)
			}
			warned := slices.DeleteFunc(slices.Clone(r.Notes().Warnings), func(w string) bool { return !strings.Contains(w, "cluster_cidrs") })
			var want []string
			if tt.want != "" {
				want = []string{says + tt.want + how}
			}
			if !slices.Equal(warned, want) {
				t.Errorf("the plan warns %q, want %q", warned, want)
			}
			if run := c.limitedApply(t, nil); run.err != nil || strings.Count(run.out, "[WARN] "+says) != len(want) {
				t.Errorf("err = %v, want %d warnings\n%s", run.err, len(want), run.out)
			}
		})
	}
}

// A plan that tells the address of a node itself has no card to compare with. What the list kept
// goes, so that it cannot restart the agent when a later plan names a card again.
func TestApply_CardLeavesThePlan(t *testing.T) {
	c := appliedCardCluster(t, withoutVMs(cardPlanYAML))
	n := &c.plan.Inventory.Clients[0]
	n.ClusterInterface, n.ClusterAddress = "", "10.8.0.4"
	if run := c.limitedApply(t, nil); run.err != nil {
		t.Fatal(run.err)
	}
	want := map[string]string{"s1": "10.8.0.1", "s2": "10.8.0.2", "c1": "", "c2": "10.8.0.5"}
	if got := c.agentAddresses(t); !maps.Equal(got, want) {
		t.Errorf("the list has the agents with %v, want %v", got, want)
	}
}
