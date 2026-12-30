// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// firstServers are the servers of a first installation. They reach each other only with their addresses in
// 10.8.0.0/16, and the first apply gave them others. They make a cluster when all of them run with the right
// ones.
type firstServers struct {
	mu     sync.Mutex
	runs   map[string]bool
	right  map[string]bool // the agent started with an address at which the others reach it
	silent string          // the host of a server whose agent gives no answer
	// events are the stops and starts of the agents.
	events []string
}

func (f *firstServers) formed() bool {
	all := func(m map[string]bool) bool {
		return !slices.Contains(slices.Collect(maps.Values(m)), false)
	}
	return all(f.runs) && all(f.right)
}

func (f *firstServers) answer(host string, h *previewHost, cmd string) (string, error, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fails := func(text string) (string, error, bool) { return text, errors.New("exit status 1"), true }
	switch {
	case strings.Contains(cmd, "systemctl restart norca"):
		file, _ := h.file(agentConfig)
		f.runs[host], f.right[host] = true, strings.Contains(string(file), "wg0") || strings.Contains(string(file), "10.8.0.") ||
			strings.Contains(string(file), `10\\.8\\.`)
		f.events = append(f.events, "start "+host)
	case strings.Contains(cmd, "systemctl stop norca"):
		f.runs[host] = false
		f.events = append(f.events, "stop "+host)
	case strings.HasPrefix(cmd, "systemctl is-active --quiet norca") && !f.runs[host]:
		return fails("")
	case strings.Contains(cmd, "/v1/") && (!f.runs[host] || f.silent == host):
		return fails("connection refused")
	case strings.Contains(cmd, "/v1/status/peers") && !f.formed():
		return answer200 + "[]", nil, true
	case strings.Contains(cmd, "/v1/status/leader?stale") && !f.formed():
		return answer200 + `""`, nil, true
	case strings.Contains(cmd, "/v1/agent/health") && !f.formed():
		return fails("< HTTP/1.1 500 Internal Server Error\n" + `{"server":{"ok":false,"message":"No cluster leader"}}`)
	}
	return "", nil, false
}

// wrongFirstApply has the servers after a first apply that gave them addresses at which they do not reach each
// other: on eth0, or in the plan if the plan has no card.
func wrongFirstApply(t *testing.T, card bool) (*readCluster, *firstServers) {
	t.Helper()
	fastPolls(t)
	plan := strings.ReplaceAll(serversPlan(3), "cluster_interface: wg0", "cluster_interface: eth0")
	if !card {
		plan = strings.ReplaceAll(plan, ", cluster_interface: eth0", "")
	}
	c := cardCluster(t, "yaml", plan)
	f := &firstServers{runs: map[string]bool{}, right: map[string]bool{}}
	for _, m := range c.plan.Inventory.Masters {
		h := c.hosts[m.Host]
		f.runs[m.Host], f.right[m.Host] = false, false
		answerFirst(h, func(cmd string) (string, error, bool) { return f.answer(m.Host, h, cmd) })
	}
	noPatience(t, c)
	if run := c.limitedApply(t, nil); run.err == nil || !strings.Contains(run.out, "New cluster: starting all 3 servers") {
		t.Fatalf("the first apply: err = %v\n%s", run.err, run.out)
	}
	c.noLongerNew()
	f.events = nil
	return c, f
}

// onRightCard corrects the plan of wrongFirstApply.
func (c *readCluster) onRightCard() {
	for _, nodes := range [][]config.NodeConfig{c.plan.Inventory.Masters, c.plan.Inventory.Clients} {
		for i := range nodes {
			nodes[i].ClusterInterface = "wg0"
		}
	}
}

var newClusterEvents = []string{"stop 10.0.0.1", "stop 10.0.0.2", "stop 10.0.0.3", "start 10.0.0.1", "start 10.0.0.2", "start 10.0.0.3"}

// The first plan gives the servers addresses at which they do not reach each other, so they never have a
// leader. There is no old address to go back to. The next apply with a corrected plan starts all of them
// together as a new cluster, and a plan says so.
func TestApply_FirstInstallCorrected(t *testing.T) {
	addresses := func(c *readCluster) {
		for i := range c.plan.Inventory.Masters {
			c.plan.Inventory.Masters[i].ClusterInterface = ""
			c.plan.Inventory.Masters[i].ClusterAddress = fmt.Sprintf("10.8.0.%d", i+1)
		}
	}
	for _, tt := range []struct {
		name    string
		card    bool // the first plan names one
		correct func(c *readCluster)
	}{
		{"card", true, (*readCluster).onRightCard},
		{"range", true, func(c *readCluster) {
			for i := range c.plan.Inventory.Masters {
				c.plan.Inventory.Masters[i].ClusterInterface = ""
			}
			c.plan.Network.ClusterNetwork = "10.8.0.0/16"
		}},
		{"address in place of a card", true, addresses},
		{"address in place of the host", false, addresses},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := wrongFirstApply(t, tt.card)
			tt.correct(c)
			const want = "s1, s2, s3 run, and none of them belongs to a cluster: the apply stops their agents and starts them together as a new cluster"
			r := c.runner()
			if _, err := c.previewWith(t, r); err != nil {
				t.Fatal(err)
			}
			if n := r.Notes(); len(n.Refusals) > 0 || !slices.Contains(n.Warnings, want) || len(f.events) > 0 {
				t.Errorf("the plan refuses %v and warns\n%q\nevents %q", n.Refusals, n.Warnings, f.events)
			}

			run := c.limitedApply(t, nil)
			if run.err != nil || !slices.Equal(f.events, newClusterEvents) {
				t.Errorf("err = %v, events %q", run.err, f.events)
			}
			has(t, "the output", run.out, []string{want, "New cluster: starting all 3 servers"}, nil)
			f.events = nil
			if run := c.limitedApply(t, nil); run.err != nil || len(f.events) > 0 || strings.Contains(run.out, "new cluster") {
				t.Errorf("the next apply: err = %v, events %q\n%s", run.err, f.events, run.out)
			}
		})
	}
}

// Only one server got a wrong address, and the servers miss their leader all the same.
func TestApply_FirstInstallOneCorrected(t *testing.T) {
	c, f := wrongFirstApply(t, true)
	f.right["10.0.0.2"], f.right["10.0.0.3"] = true, true
	c.changeList(t, func(nodes map[string]*state.InstalledNode) {
		nodes["s2"].AgentAddress, nodes["s3"].AgentAddress = "10.8.0.2", "10.8.0.3"
	})
	c.onRightCard()
	if run := c.limitedApply(t, nil); run.err != nil || !slices.Equal(f.events, newClusterEvents) {
		t.Errorf("err = %v, events %q", run.err, f.events)
	}
}

// One of the servers cannot say that it belongs to no cluster, or the run may not start one. It stops before
// its first change and says what to do.
func TestApply_FirstInstallNotSure(t *testing.T) {
	const text = "these servers never had a leader, and their agents have other addresses than the plan: s1 (10.0.0.1, and 10.8.0.1 now), " +
		"s2 (10.0.0.2, and 10.8.0.2 now)%s (nothing was changed).\n  Stop the agents on %s and apply again%s: all servers start together with the right addresses"
	s3 := ", s3 (10.0.0.3, and 10.8.0.3 now)"
	for _, tt := range []struct {
		name  string
		set   func(f *firstServers)
		limit []string
		want  string
	}{
		{"no answer", func(f *firstServers) { f.silent = "10.0.0.3" }, nil, fmt.Sprintf(text, s3, "s1, s2, s3", "")},
		{"does not run", func(f *firstServers) { f.runs["10.0.0.3"] = false }, nil, fmt.Sprintf(text, "", "s1, s2", "")},
		{"limited run", func(*firstServers) {}, []string{"s1", "s2", "s3"}, fmt.Sprintf(text, s3, "s1, s2, s3", " without --limit")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := wrongFirstApply(t, true)
			c.onRightCard()
			tt.set(f)
			r := c.runner()
			if len(tt.limit) > 0 {
				r.Selection = selected(t, c.plan, tt.limit...)
			}
			if _, err := c.previewWith(t, r); err != nil {
				t.Fatal(err)
			}
			if got := r.Notes().Refusals; !slices.Equal(got, []Refusal{{tt.want}}) {
				t.Errorf("the plan refuses with\n%v\nwant\n%s", got, tt.want)
			}
			run := c.limitedApply(t, nil, tt.limit...)
			if run.err == nil || run.err.Error() != tt.want || len(f.events) > 0 {
				t.Errorf("err = %v\nwant  %s\nevents %q", run.err, tt.want, f.events)
			}
			for host := range c.hosts {
				if changes := run.logs[host].changesBesideCalls(); len(changes) > 0 {
					t.Errorf("%s was changed: %q", host, changes)
				}
			}

			clear(f.runs) // as the text says
			for _, m := range c.plan.Inventory.Masters {
				f.runs[m.Host] = false
			}
			f.silent = ""
			if run := c.limitedApply(t, nil); run.err != nil || !slices.Equal(f.events, newClusterEvents[3:]) {
				t.Errorf("after the stop by hand: err = %v, events %q", run.err, f.events)
			}
		})
	}
}

// The servers made their cluster while the run wrote their files: no agent stops for a new one.
func TestApply_FirstInstallFormsCluster(t *testing.T) {
	c, f := wrongFirstApply(t, true)
	c.onRightCard()
	asked := 0
	for _, m := range c.plan.Inventory.Masters {
		answerFirst(c.hosts[m.Host], func(cmd string) (string, error, bool) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if strings.Contains(cmd, "/v1/status/peers") {
				asked++
			}
			if asked > len(f.right) { // the second question to one of them
				for host := range f.right {
					f.right[host] = true
				}
			}
			return "", nil, false
		})
	}
	run := c.limitedApply(t, nil)
	if strings.Contains(run.out, "New cluster") || !strings.Contains(run.out, "together as a new cluster") || slices.Equal(f.events[:min(3, len(f.events))], newClusterEvents[:3]) {
		t.Errorf("err = %v, events %q\n%s", run.err, f.events, run.out)
	}
}

// Servers that had a leader, or that shall join the one of others, are no first installation. No agent stops for a
// new cluster.
func TestApply_NoFirstInstall(t *testing.T) {
	for _, tt := range []struct {
		name string
		set  func(t *testing.T, c *readCluster)
	}{
		{"one was healthy", func(t *testing.T, c *readCluster) {
			c.changeList(t, func(nodes map[string]*state.InstalledNode) { nodes["s2"].State = state.StateInstalled })
		}},
		{"they replace a server", func(t *testing.T, c *readCluster) {
			old := config.NodeConfig{Host: "10.0.0.8", Hostname: "s0"}
			c.plan.Inventory.Decommission = []config.DecommissionNode{{NodeConfig: old, Role: config.RoleMaster}}
			c.changeList(t, func(nodes map[string]*state.InstalledNode) {
				nodes["s0"] = &state.InstalledNode{Role: config.RoleMaster, Node: old, State: state.StateInstalled}
			})
		}},
		{"one belongs to a cluster", func(_ *testing.T, c *readCluster) {
			answerFirst(c.hosts["10.0.0.3"], func(cmd string) (string, error, bool) {
				return answer200 + `["10.0.0.7:4647"]`, nil, strings.Contains(cmd, "/v1/status/peers")
			})
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := wrongFirstApply(t, true)
			c.onRightCard()
			tt.set(t, c)
			run := c.limitedApply(t, nil)
			if run.err == nil || !strings.Contains(run.err.Error(), "most servers have another address") || len(f.events) > 0 {
				t.Errorf("err = %v, events %q", run.err, f.events)
			}
		})
	}
}

// One agent does not stop. The run ends there, and the next one says what is left to do.
func TestApply_FirstInstallStopFails(t *testing.T) {
	c, f := wrongFirstApply(t, true)
	c.onRightCard()
	fails := true
	answerFirst(c.hosts["10.0.0.2"], func(cmd string) (string, error, bool) {
		return "", errors.New("exit status 1"), fails && strings.Contains(cmd, "systemctl stop norca")
	})
	run := c.limitedApply(t, nil)
	if run.err == nil || !strings.Contains(run.err.Error(), "The agents of some servers can stand still now. Apply again") || !slices.Equal(f.events, newClusterEvents[:1]) {
		t.Errorf("err = %v, events %q", run.err, f.events)
	}
	run = c.limitedApply(t, nil)
	if run.err == nil || !strings.Contains(run.err.Error(), "Stop the agents on s2, s3 and apply again") {
		t.Errorf("the next apply: err = %v", run.err)
	}
}

// The usual ways stay as they were: a server that does not run starts beside others whose addresses are right, and
// servers of which none answers are not told to be without a leader.
func TestApply_FirstInstallGoesOn(t *testing.T) {
	t.Run("one does not run", func(t *testing.T) {
		c, f := wrongFirstApply(t, true)
		f.runs["10.0.0.3"], f.right["10.0.0.1"], f.right["10.0.0.2"] = false, true, true
		c.changeList(t, func(nodes map[string]*state.InstalledNode) {
			nodes["s1"].AgentAddress, nodes["s2"].AgentAddress = "10.8.0.1", "10.8.0.2"
		})
		c.onRightCard()
		run := c.limitedApply(t, nil)
		if run.err != nil || len(f.events) == 0 || f.events[0] != "start 10.0.0.3" || strings.Contains(run.out, "New cluster") {
			t.Errorf("err = %v, events %q\n%s", run.err, f.events, run.out)
		}
	})
	t.Run("none answers", func(t *testing.T) {
		c, f := wrongFirstApply(t, true)
		c.onRightCard()
		for _, m := range c.plan.Inventory.Masters {
			answerFirst(c.hosts[m.Host], func(cmd string) (string, error, bool) {
				return "connection refused", errors.New("exit status 1"), strings.Contains(cmd, "/v1/")
			})
		}
		if run := c.limitedApply(t, nil); run.err == nil || strings.Contains(run.err.Error(), "never had a leader") || len(f.events) > 0 {
			t.Errorf("err = %v, events %q", run.err, f.events)
		}
	})
}
