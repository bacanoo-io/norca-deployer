// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// appliedThreeServers is threeServersPlan after an apply.
func appliedThreeServers(t *testing.T, text string) (*readCluster, *clusterAPI) {
	t.Helper()
	c, f := newThreeServers(t, text)
	f.applies = true
	c.apply(t)
	f.applies, f.calls = false, nil
	return c, f
}

// selected are the nodes of a plan that a limit has.
func selected(t *testing.T, plan *config.DeploymentPlan, values ...string) *Selection {
	t.Helper()
	l, err := ParseLimit(values)
	if err != nil {
		t.Fatal(err)
	}
	s, err := l.Select(plan)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// changeList changes the list of installed nodes.
func (c *readCluster) changeList(t *testing.T, change func(nodes map[string]*state.InstalledNode)) {
	t.Helper()
	c.changeInstalled(t, func(inst *state.Installed) { change(inst.Nodes) })
}

// changeInstalled is changeList for all of the list.
func (c *readCluster) changeInstalled(t *testing.T, change func(inst *state.Installed)) {
	t.Helper()
	store := state.New(c.plan, nil)
	inst, err := store.LoadInstalled(c.plan.Metadata.Region)
	if err != nil {
		t.Fatal(err)
	}
	change(inst)
	if err := store.SaveInstalled(inst); err != nil {
		t.Fatal(err)
	}
}

// olderList takes the addresses out of the list, as a deployer that did not keep them
// leaves it.
func olderList(nodes map[string]*state.InstalledNode) {
	for _, e := range nodes {
		e.ClusterAddress, e.MigrationAddress = "", ""
	}
}

// countConnections counts the connections of a runner to each host. gone are the hosts that
// do not answer.
func (c *readCluster) countConnections(r *Runner, gone ...string) map[string]int {
	var mu sync.Mutex
	res := map[string]int{}
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		mu.Lock()
		defer mu.Unlock()
		res[n.Host]++
		if slices.Contains(gone, n.Host) {
			return nil, errors.New("no route to host")
		}
		return c.connection(n.Host)
	}
	return res
}

// An apply keeps the addresses that it read from the nodes.
func TestRecordInstalled_Addresses(t *testing.T) {
	c, f := appliedThreeServers(t, threeServersPlan)
	f.applies = true
	want := map[string][2]string{
		"s1": {"10.0.0.1", ""}, "s2": {"10.0.0.2", ""}, // no VMs
		"c1": {"", "10.2.0.4"}, // the plan tells the address of the cluster
		"s3": {"10.0.0.3", "10.2.0.3"}, "c2": {"10.0.0.5", "10.2.0.5"},
	}
	check := func(when string) {
		t.Helper()
		c.changeList(t, func(nodes map[string]*state.InstalledNode) {
			for key, addrs := range want {
				if e := nodes[key]; e.ClusterAddress != addrs[0] || e.MigrationAddress != addrs[1] {
					t.Errorf("%s: %s has %q and %q, want %q", when, key, e.ClusterAddress, e.MigrationAddress, addrs)
				}
			}
		})
	}
	check("the first apply")

	// An address that could not be read this time is still the one of the last apply.
	fails := true
	answerFirst(c.hosts["10.0.0.5"], func(cmd string) (string, error, bool) {
		return "", errors.New("exit status 1"), fails && cmd == linuxCards
	})
	const why = "node [10.0.0.5]: the addresses of its network cards cannot be read: exit status 1"
	if run := c.limitedApply(t, nil); run.err == nil || !strings.Contains(run.err.Error(), why) {
		t.Errorf("the apply ends with %v, want %q", run.err, why)
	}
	check("an apply that could not read an address")
	fails = false

	// An address that nobody asks for any more does not stay: it would be old when the plan
	// needs one again.
	c.plan.Network.InterfacePrefix, c.plan.Libvirt = "", nil
	for key := range want {
		want[key] = [2]string{}
	}
	c.applyKeep(t)
	check("a plan without interfaces")
}

// An apply gives the nodes the new address of another one before it fails at that one. The list
// has the new address then, so that a limited run does not put the old one back.
func TestRecordAddresses_NodeNotSettled(t *testing.T) {
	const c2 = "10.0.0.5"
	// moved gives c2 other addresses, and its agent does not start any more.
	moved := func(c *readCluster) {
		answerFirst(c.hosts[c2], func(cmd string) (string, error, bool) {
			switch {
			case strings.HasPrefix(cmd, "ip -4 -o addr show") && strings.Contains(cmd, "eth1"):
				return "3: eth1    inet 10.2.0.77/24 brd 10.2.0.255 scope global eth1\\\n", nil, true
			case strings.HasPrefix(cmd, "ip -4 -o addr show"):
				return "2: eth0    inet 10.0.0.77/24 brd 10.0.0.255 scope global eth0\\\n", nil, true
			case strings.Contains(cmd, "systemctl restart norca |"):
				return "", errors.New("exit status 1"), true
			}
			return "", nil, false
		})
		c.hosts[c2].remove(agentConfig)
	}
	for _, tt := range []struct {
		name  string
		limit []string
		set   func(c *readCluster)
		want  func(e *state.InstalledNode) // changes the entry of c2 before the apply to what it must be after it
		added bool                         // c2 is new in the list
	}{
		{name: "a full run", set: moved,
			want: func(e *state.InstalledNode) { e.ClusterAddress, e.MigrationAddress = "10.0.0.77", "10.2.0.77" }},
		// The peers have rules for the address of the plan, but the agent of the node has the old one.
		{name: "a node that does not answer, with another address in the plan", set: func(c *readCluster) {
			c.hosts[c2] = nil
			c.plan.Inventory.Clients[1].Libvirt = &config.NodeLibvirt{MigrationAddress: "10.2.0.88"}
		}, want: func(*state.InstalledNode) {}},
		{name: "a node whose record of libvirt cannot be read, with another address in the plan", set: func(c *readCluster) {
			c.hosts[c2].unreadable = libvirt.RecordPath
			c.plan.Inventory.Clients[1].Libvirt = &config.NodeLibvirt{MigrationAddress: "10.2.0.88"}
		}, want: func(*state.InstalledNode) {}},
		// It gave the address to no other node, so the next run has to say that it is new.
		{name: "a run about this node", limit: []string{"c2"}, set: moved, want: func(*state.InstalledNode) {}},
		{name: "a node that was never installed", set: moved, added: true,
			want: func(e *state.InstalledNode) { e.ClusterAddress, e.MigrationAddress = "10.0.0.77", "10.2.0.77" }},
		{name: "a run that stops at the servers", set: func(c *readCluster) {
			moved(c)
			c.hosts["10.0.0.1"].remove(agentConfig)
			answerFirst(c.hosts["10.0.0.1"], func(cmd string) (string, error, bool) {
				return "", errors.New("exit status 1"), strings.Contains(cmd, "systemctl restart norca |")
			})
		}, want: func(e *state.InstalledNode) {
			e.ClusterAddress, e.MigrationAddress, e.Moved = "10.0.0.77", "10.2.0.77", true
		}},
		{name: "a node that does not answer", set: func(c *readCluster) {
			c.hosts[c2] = nil
		}, want: func(*state.InstalledNode) {}},
		// Its agent still runs with the old plan, and may still have its removal before it.
		{name: "a plan without interfaces", set: func(c *readCluster) {
			moved(c)
			c.plan.Network.InterfacePrefix, c.plan.Libvirt = "", nil
		}, want: func(*state.InstalledNode) {}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := appliedThreeServers(t, threeServersPlan)
			f.applies = true
			entry := func() (res state.InstalledNode) {
				c.changeList(t, func(nodes map[string]*state.InstalledNode) {
					if e := nodes["c2"]; e != nil {
						res = *e
					}
				})
				return res
			}
			if tt.added {
				c.changeList(t, func(nodes map[string]*state.InstalledNode) { delete(nodes, "c2") })
			}
			before := entry()
			tt.set(c)
			run := c.limitedApply(t, nil, tt.limit...)
			if run.err == nil {
				t.Fatalf("the apply did not fail at a node:\n%s", run.out)
			}
			got := entry()
			if tt.added {
				if got.State != state.StateInstalling || got.ClusterAddress != "10.0.0.77" || got.MigrationAddress != "10.2.0.77" {
					t.Errorf("the entry of c2 is %+v", got)
				}
				return
			}
			if tt.want(&before); !reflect.DeepEqual(got, before) {
				t.Errorf("the entry of c2 is\n%+v\nwant\n%+v", got, before)
			}
		})
	}
}

// readsAs gives an interface of a host another address.
func readsAs(h *previewHost, dev, addr string) {
	answerFirst(h, func(cmd string) (string, error, bool) {
		vm := strings.Contains(cmd, "eth1")
		return "2: " + dev + "    inet " + addr + "/24 brd 10.255.255.255 scope global " + dev + "\\\n", nil,
			strings.HasPrefix(cmd, "ip -4 -o addr show") && vm == (dev == "eth1")
	})
}

// A full apply that stops can leave a node with the old address of another one. The list then has
// the new address already, and the next run about that node says so all the same.
func TestApplyLimit_AddressAfterStoppedApply(t *testing.T) {
	const says = "The nodes that were left out can still have the old address of %s, for example in their firewall rules.\n"
	inPlan := func(c *readCluster) { c.plan.Inventory.Clients[1].ClusterAddress = "10.1.0.5" }
	onNode := func(c *readCluster) { readsAs(c.hosts["10.0.0.5"], "eth0", "10.0.0.77") }
	for _, tt := range []struct {
		name  string
		moves func(c *readCluster)
		fails string // the host whose agent does not start in the full apply
		want  bool
		node  string // the one with the new address, or c2
	}{
		{name: "it stopped at a server", moves: onNode, fails: "10.0.0.1", want: true},
		{name: "it failed at the other client", moves: onNode, fails: "10.0.0.4", want: true},
		{name: "it failed at the other client, and the plan has the address", moves: inPlan, fails: "10.0.0.4", want: true},
		{name: "it failed at the other client after the node was done", moves: func(c *readCluster) {
			readsAs(c.hosts["10.0.0.4"], "eth0", "10.0.0.77")
		}, fails: "10.0.0.5", want: true, node: "c1"},
		{name: "it failed at the node itself, and all others were done", moves: onNode, fails: "10.0.0.5"},
		{name: "it ended well", moves: onNode},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := appliedThreeServers(t, threeServersOnCards)
			f.applies = true
			tt.moves(c)
			fails := tt.fails != ""
			if fails {
				c.hosts[tt.fails].remove(agentConfig)
				answerFirst(c.hosts[tt.fails], func(cmd string) (string, error, bool) {
					return "", errors.New("exit status 1"), fails && strings.Contains(cmd, "systemctl restart norca |")
				})
			}
			if run := c.limitedApply(t, nil); (run.err != nil) != fails {
				t.Fatalf("the full apply: %v\n%s", run.err, run.out)
			}
			fails = false
			// A run about other nodes says nothing of it, and the one about the node still does.
			if run := c.limitedApply(t, nil, "role=master"); run.err != nil || strings.Contains(run.out, "old address") {
				t.Fatalf("the apply of the servers: %v\n%s", run.err, run.out)
			}
			node := cmp.Or(tt.node, "c2")
			says := fmt.Sprintf(says, node)
			told := func(when string, want bool) {
				t.Helper()
				run := c.limitedApply(t, nil, node)
				if run.err != nil {
					t.Fatalf("%s: %v\n%s", when, run.err, run.out)
				}
				if got := strings.Count(run.out, "The nodes that were left out "); got != map[bool]int{true: 1}[want] || strings.Contains(run.out, says) != want {
					t.Errorf("%s: want the line: %t\n%s", when, want, run.out)
				}
			}
			told("the next run", tt.want)
			told("the one after it", false)
		})
	}
}

// A limited run that stops at a server does not come to its end, where it says what the others do
// not know. The next one says it.
func TestApplyLimit_AddressAfterStoppedLimitedApply(t *testing.T) {
	c, f := appliedThreeServers(t, threeServersPlan)
	f.applies = true
	c.plan.Inventory.Masters[0].ClusterAddress = "10.1.0.1"
	c.hosts["10.0.0.2"].remove(agentConfig)
	fails := true
	answerFirst(c.hosts["10.0.0.2"], func(cmd string) (string, error, bool) {
		return "", errors.New("exit status 1"), fails && strings.Contains(cmd, "systemctl restart norca |")
	})
	for i, want := range []bool{false, true, false} {
		run := c.limitedApply(t, nil, "s1", "s2")
		if fails = false; (run.err != nil) != (i == 0) {
			t.Fatalf("apply %d: %v\n%s", i+1, run.err, run.out)
		}
		if strings.Contains(run.out, "The nodes that were left out can still have the old address of s1, for example in their server lists") != want ||
			strings.Contains(run.out, "still have the old address") != want {
			t.Errorf("apply %d: want the line: %t\n%s", i+1, want, run.out)
		}
	}
}

// A full apply that comes to all nodes ends the doubt of the one before.
func TestApplyLimit_AddressAfterRepairedApply(t *testing.T) {
	c, f := appliedThreeServers(t, threeServersPlan)
	f.applies = true
	readsAs(c.hosts["10.0.0.5"], "eth0", "10.0.0.77")
	c.hosts["10.0.0.4"].remove(agentConfig)
	fails := true
	answerFirst(c.hosts["10.0.0.4"], func(cmd string) (string, error, bool) {
		return "", errors.New("exit status 1"), fails && strings.Contains(cmd, "systemctl restart norca |")
	})
	moved := func() (keys []string) {
		c.changeList(t, func(nodes map[string]*state.InstalledNode) {
			for key, e := range nodes {
				if e.Moved {
					keys = append(keys, key)
				}
			}
		})
		return keys
	}
	for _, want := range [][]string{{"c2"}, nil} {
		if run := c.limitedApply(t, nil); (run.err != nil) != fails {
			t.Fatalf("the full apply: %v\n%s", run.err, run.out)
		}
		if got := moved(); !slices.Equal(got, want) {
			t.Errorf("after an apply that fails (%t) the list has %q, want %q", fails, got, want)
		}
		fails = false
	}
}

// The end of a limited run names the nodes that the others know by an old address, or not at all,
// and says where. The others are not changed.
func TestApplyLimit_NewToOthers(t *testing.T) {
	const (
		noServer = ", for example in their firewall rules."
		server   = ", for example in their server lists (retry_join), in /etc/hosts and in their firewall rules."
		old      = "The nodes that were left out still have the old address of "
	)
	node := func(c *readCluster, name string) *config.NodeConfig {
		for _, n := range planNodes(c.plan) {
			if config.NodeKey(n.NodeConfig) == name {
				return n.NodeConfig
			}
		}
		return nil
	}
	for _, tt := range []struct {
		name  string
		limit []string
		set   func(t *testing.T, c *readCluster)
		fails bool // the first run fails at its node, and the second one tells
		want  []string
	}{
		{name: "nothing is new", limit: []string{"c2"}, set: func(*testing.T, *readCluster) {}},
		{name: "the address in the plan", limit: []string{"c2", "c1"}, want: []string{old + "c2" + noServer},
			set: func(_ *testing.T, c *readCluster) { node(c, "c2").ClusterAddress = "10.1.0.5" }},
		{name: "the address of a server", limit: []string{"s1"}, want: []string{old + "s1" + server},
			set: func(_ *testing.T, c *readCluster) { node(c, "s1").ClusterAddress = "10.1.0.1" }},
		{name: "the address of the interface", limit: []string{"c2"}, want: []string{old + "c2" + noServer},
			set: func(_ *testing.T, c *readCluster) { readsAs(c.hosts["10.0.0.5"], "eth0", "10.0.0.77") }},
		{name: "the address for the migration of VMs", limit: []string{"c2"}, want: []string{old + "c2" + noServer},
			set: func(_ *testing.T, c *readCluster) { readsAs(c.hosts["10.0.0.5"], "eth1", "10.2.0.77") }},
		{name: "a list without addresses", limit: []string{"c2"}, set: func(t *testing.T, c *readCluster) { c.changeList(t, olderList) }},
		{name: "after a run that failed", limit: []string{"c2"}, fails: true, want: []string{old + "c2" + noServer},
			set: func(_ *testing.T, c *readCluster) { readsAs(c.hosts["10.0.0.5"], "eth0", "10.0.0.77") }},
		{name: "a new client, and one that moved", limit: []string{"role=client"},
			want: []string{"do not know c1 yet" + noServer, old + "c2" + noServer},
			set: func(t *testing.T, c *readCluster) {
				c.changeList(t, func(nodes map[string]*state.InstalledNode) { delete(nodes, "c1") })
				node(c, "c2").ClusterAddress = "10.1.0.5"
			}},
		{name: "a client whose first apply failed", limit: []string{"c2"}, want: []string{"do not know c2 yet" + noServer},
			set: func(t *testing.T, c *readCluster) {
				c.changeList(t, func(nodes map[string]*state.InstalledNode) { nodes["c2"].State = state.StateInstalling })
				node(c, "c2").ClusterAddress = "10.1.0.5"
			}},
		{name: "a new server", limit: []string{"s2"}, want: []string{"do not know s2 yet" + server},
			set: func(t *testing.T, c *readCluster) {
				c.changeList(t, func(nodes map[string]*state.InstalledNode) { delete(nodes, "s2") })
			}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := appliedThreeServers(t, threeServersPlan)
			tt.set(t, c)
			fails := tt.fails
			answerFirst(c.hosts["10.0.0.5"], func(cmd string) (string, error, bool) {
				return "", errors.New("exit status 1"), fails && strings.Contains(cmd, "systemctl restart norca |")
			})
			run := c.limitedApply(t, func(r *Runner) { r.ForceRestart = true }, tt.limit...)
			if tt.fails {
				if run.err == nil || strings.Contains(run.out, old) {
					t.Fatalf("the first run: %v\n%s", run.err, run.out)
				}
				fails = false
				run = c.limitedApply(t, nil, tt.limit...)
			}
			if run.err != nil {
				t.Fatalf("%v\n%s", run.err, run.out)
			}
			for _, want := range tt.want {
				if !strings.Contains(run.out, want+"\n") {
					t.Errorf("the end does not say %q\n%s", want, run.out)
				}
			}
			if n := strings.Count(run.out, "The nodes that were left out "); n != len(tt.want) {
				t.Errorf("%d such lines\n%s", n, run.out)
			}
			// The next run finds nothing new.
			if run := c.limitedApply(t, nil, tt.limit...); run.err != nil || strings.Contains(run.out, "The nodes that were left out ") {
				t.Errorf("the next run: %v\n%s", run.err, run.out)
			}
		})
	}
}

// A limited run knows the addresses of the nodes that it leaves out from the list, and
// connects none of them for that. One that the list does not have is read from its node.
func TestLeftOutAddresses(t *testing.T) {
	const c2 = "10.0.0.5"
	servers := map[string]int{"10.0.0.1": 1, "10.0.0.2": 1, "10.0.0.3": 1}
	with := func(hosts ...string) map[string]int {
		res := maps.Clone(servers)
		for _, h := range hosts {
			res[h]++
		}
		return res
	}
	all := map[string]string{"s3": "10.0.0.3", "c1": "10.0.0.4", "c2": c2}
	vms := map[string]string{"s3": "10.2.0.3", "c1": "10.2.0.4", "c2": "10.2.0.5"}
	const (
		c2Unknown = "firewall: the address of c2 is not known, as it was not read (connection error: no route to host): " +
			"the nodes of this run get no rule for the migration of allocation data to it"
		c2Kept = "libvirt: 10.0.0.5 not reached; its migration rules on the peers are kept"
	)
	replaced := func(pairs ...string) string { return strings.NewReplacer(pairs...).Replace(threeServersOnCards) }
	const ownRanges, vmRanges = "apply_firewall_rules: true, firewall: {migrate_cidrs: {dc1: [10.0.0.0/24]}},", "enabled: true, cidrs: [10.2.0.0/24],"
	for _, tt := range []struct {
		name  string
		limit string
		plan  string // threeServersOnCards when it is empty
		list  func(nodes map[string]*state.InstalledNode)
		// gone is a host that does not answer.
		gone      string
		connected map[string]int
		// noRecords: the VM hosts have no record of an earlier apply.
		noRecords bool
		cluster   map[string]string
		migration map[string]string
		warnings  []string
	}{
		{name: "from the list", limit: "c1", connected: with("10.0.0.4"),
			list: func(nodes map[string]*state.InstalledNode) {
				nodes["c2"].ClusterAddress, nodes["c2"].MigrationAddress = "10.0.0.55", "10.2.0.55"
				// The node of the run was read, so its entry does not count.
				nodes["c1"].ClusterAddress, nodes["c1"].MigrationAddress = "10.0.0.44", "10.2.0.44"
			},
			cluster:   map[string]string{"s3": "10.0.0.3", "c1": "10.0.0.4", "c2": "10.0.0.55"},
			migration: map[string]string{"s3": "10.2.0.3", "c1": "10.2.0.4", "c2": "10.2.0.55"}},
		{name: "a list without addresses", limit: "c1", list: olderList, connected: with("10.0.0.4", c2), cluster: all, migration: vms},
		{name: "a node that is not in the list", limit: "c1", connected: with("10.0.0.4", c2), cluster: all, migration: vms,
			list: func(nodes map[string]*state.InstalledNode) { delete(nodes, "c2") }},
		{name: "a node that does not answer", limit: "c1", gone: c2, connected: with("10.0.0.4", c2), cluster: map[string]string{"s3": "10.0.0.3", "c1": "10.0.0.4"},
			list: olderList,
			// c1 has it in the record of its last apply.
			migration: vms, warnings: []string{c2Kept, c2Unknown}},
		{name: "a node that does not answer, and that no record has", limit: "c1", gone: c2, connected: with("10.0.0.4", c2),
			cluster: map[string]string{"s3": "10.0.0.3", "c1": "10.0.0.4"}, list: olderList, noRecords: true,
			migration: map[string]string{"s3": "10.2.0.3", "c1": "10.2.0.4"}, warnings: []string{c2Unknown + " and of VMs from it"}},
		{name: "a node that does not answer, and is in the list", limit: "c1", gone: c2, connected: with("10.0.0.4"), cluster: all, migration: vms},
		{name: "a node of the run that does not answer", limit: "role=client", gone: c2, connected: with("10.0.0.4", c2), cluster: all, migration: vms,
			warnings: []string{c2Kept}},
		{name: "a node of the run that does not answer, and that no record has", limit: "role=client", gone: c2, connected: with("10.0.0.4", c2),
			noRecords: true, cluster: all, migration: vms, warnings: []string{c2Kept}},
		{name: "a server without a client", limit: "s1", list: olderList, connected: servers, cluster: map[string]string{"s3": "10.0.0.3"}, migration: map[string]string{}},
		// The VMs migrate over the address in the cluster, which is on a card.
		{name: "a datacenter with its own ranges", limit: "c1", list: olderList, connected: with("10.0.0.4", c2),
			plan: strings.NewReplacer("apply_firewall_rules: true,", "apply_firewall_rules: true, firewall: {migrate_cidrs: {dc1: [10.0.0.0/24]}},",
				", interface: eth1", "").Replace(threeServersPlan),
			cluster: map[string]string{"s3": "10.0.0.3", "c1": "10.1.0.4", "c2": c2}, migration: map[string]string{"s3": "10.0.0.3", "c1": "10.1.0.4", "c2": c2}},
		{name: "without firewall rules", limit: "c1", list: olderList, connected: with("10.0.0.4"),
			plan:    strings.NewReplacer("apply_firewall_rules: true, ", "", ", interface: eth1", "").Replace(threeServersPlan),
			cluster: map[string]string{"s3": "10.0.0.3", "c1": "10.1.0.4"}, migration: map[string]string{"s3": "10.0.0.3", "c1": "10.1.0.4", "c2": c2}},
		// No rule needs the address of a VM host here, so nobody asks for it. The record of c1
		// keeps the one that it has.
		{name: "without firewall rules, and VMs that migrate over an interface", limit: "c1", gone: c2, list: olderList, connected: with("10.0.0.4"),
			plan: replaced("apply_firewall_rules: true, ", ""), cluster: map[string]string{"s3": "10.0.0.3", "c1": "10.0.0.4"}, migration: vms},
		{name: "ranges for all migrations", limit: "c1", gone: c2, list: olderList, connected: with("10.0.0.4"),
			plan: replaced("apply_firewall_rules: true,", ownRanges, "enabled: true,", vmRanges), cluster: map[string]string{"s3": "10.0.0.3", "c1": "10.0.0.4"}, migration: vms},
		{name: "ranges for the migration of VMs", limit: "c1", gone: c2, list: olderList, connected: with("10.0.0.4", c2),
			plan:    replaced("enabled: true,", vmRanges),
			cluster: map[string]string{"s3": "10.0.0.3", "c1": "10.0.0.4"}, migration: vms, warnings: []string{c2Unknown}},
		{name: "ranges for all migrations, and a node that no record has", limit: "c1", gone: c2, list: olderList, noRecords: true, connected: with("10.0.0.4"),
			plan:    replaced("apply_firewall_rules: true,", ownRanges, "enabled: true,", vmRanges),
			cluster: map[string]string{"s3": "10.0.0.3", "c1": "10.0.0.4"}, migration: map[string]string{"c1": "10.2.0.4"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			text := tt.plan
			if text == "" {
				text = threeServersOnCards
			}
			c, _ := appliedThreeServers(t, text)
			if tt.list != nil {
				c.changeList(t, tt.list)
			}
			for _, h := range c.hosts {
				h.closed.Store(0)
				if tt.noRecords {
					h.remove(libvirt.RecordPath)
				}
			}
			r := c.runner()
			r.Selection = selected(t, c.plan, tt.limit)
			connected := c.countConnections(r, tt.gone)
			r.store = state.New(c.plan, nil)
			captureStdout(t, func() {
				if err := r.loadLocal(); err != nil {
					t.Error(err)
				}
			})
			var ts []*target
			out := captureStdout(t, func() {
				ts = r.targets(c.plan.Inventory.Masters, true)
				for _, tg := range r.targets(c.plan.Inventory.Clients, false) {
					if !tg.leftOut {
						ts = append(ts, tg)
					}
				}
				r.probeAll(t.Context(), ts)
				if err := errors.Join(r.resolveAddresses(ts[:3], ts), r.resolveMigrationAddresses(ts)); err != nil {
					t.Error(err)
				}
				if err := r.resolveLeftOutAddresses(ts); err != nil {
					t.Error(err)
				}
				for _, tg := range ts {
					if c.plan.Tuning.ApplyFirewallRules && !tg.leftOut && tg.err == nil { // what the files of the nodes of the run need
						_, warnings := r.allocMigrateExtras(tg)
						for _, w := range warnings {
							r.printf("    [WARN] %s\n", w)
						}
					}
				}
			})
			if !maps.Equal(connected, tt.connected) {
				t.Errorf("connected %v, want %v", connected, tt.connected)
			}
			cluster := map[string]string{} // those that the run knows
			for _, n := range planNodes(c.plan)[2:] {
				if key := config.NodeKey(n.NodeConfig); !r.addrs.unknown[key] {
					cluster[key] = n.Address()
				}
			}
			if !maps.Equal(cluster, tt.cluster) {
				t.Errorf("cluster addresses %v, want %v", cluster, tt.cluster)
			}
			if !maps.Equal(r.libvirtAddrs, tt.migration) {
				t.Errorf("migration addresses %v, want %v", r.libvirtAddrs, tt.migration)
			}
			var warnings []string
			for line := range strings.Lines(out) {
				if text, ok := strings.CutPrefix(strings.TrimSpace(line), "[WARN] "); ok {
					warnings = append(warnings, text)
				}
			}
			if !slices.Equal(warnings, tt.warnings) {
				t.Errorf("warnings %q, want %q", warnings, tt.warnings)
			}
			for host, h := range c.hosts {
				if h.writes > 0 {
					t.Errorf("%s was written: %q", host, h.events)
				}
			}
			// A node that was only asked for its address has no connection any more, and
			// those of the other nodes that are left out end with the run.
			if n := c.hosts[c2].closed.Load(); connected[c2] > 0 && tt.gone != c2 && n != 1 {
				t.Errorf("c2 was closed %d times", n)
			}
			r.closeLeftOut()
			for _, tg := range ts {
				if n := c.hosts[tg.node.Host].closed.Load(); tg.leftOut && n != 1 {
					t.Errorf("%s was closed %d times", tg.node.Host, n)
				}
			}
		})
	}
}

// A node that is no VM host any more waits with its removal for the end of a migration. A full
// apply keeps the rule for it on its peers until then, and so does a limited run, which does not
// read the node.
func TestApplyLimit_RemovalLeftOpen(t *testing.T) {
	for _, tt := range []struct {
		name, key, host, addr string
	}{
		{"a client, by the list", "c2", "10.0.0.5", "10.2.0.5"},
		{"a server, by its record", "s3", "10.0.0.3", "10.2.0.3"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := appliedThreeServers(t, threeServersPlan)
			f.applies = true
			c.plan.Libvirt.Hosts = slices.DeleteFunc([]string{"s3", "c1", "c2"}, func(key string) bool { return key == tt.key })
			var migrates atomic.Bool
			migrates.Store(true)
			answerFirst(c.hosts[tt.host], func(cmd string) (string, error, bool) {
				if migrates.Load() {
					switch {
					case strings.Contains(cmd, " list --name"):
						return "vm1\n", nil, true
					case strings.Contains(cmd, " domjobinfo "):
						return "Job type:         Unbounded\n", nil, true
					case strings.Contains(cmd, " domstate --reason "):
						return "running (booted)\n", nil, true
					}
				}
				return "", nil, false
			})
			says := "The selected nodes keep their firewall rules for the migration of VMs from " + tt.key + ". It is no VM host in the plan any more"
			step := func(name string, rule, told bool, limit ...string) {
				t.Helper()
				run := c.limitedApply(t, nil, limit...)
				if run.err != nil {
					t.Fatalf("%s: %v\n%s", name, run.err, run.out)
				}
				if got := strings.Contains(string(c.hosts["10.0.0.4"].files["/etc/nftables.d/norca.nft"]), tt.addr); got != rule {
					t.Errorf("%s: c1 has a rule for %s: %t, want %t", name, tt.key, got, rule)
				}
				if got := strings.Contains(run.out, says); got != told {
					t.Errorf("%s: the end tells it: %t, want %t\n%s", name, got, told, run.out)
				}
			}
			step("the removal waits", true, false)
			step("a limited run", true, true, "c1")
			c.plan.Tuning.ApplyFirewallRules = false
			step("a limited run that makes no rules", true, false, "c1")
			c.plan.Tuning.ApplyFirewallRules = true
			migrates.Store(false)
			if tt.key == "s3" { // its record tells more than the list, which a full apply writes
				record := c.hosts[tt.host].files[libvirt.RecordPath]
				c.hosts[tt.host].remove(libvirt.RecordPath)
				step("a limited run that finds no record", false, false, "c1")
				c.hosts[tt.host].files[libvirt.RecordPath] = record
			}
			step("the removal ends", true, false)
			c.hosts[tt.host].remove(libvirt.RecordPath) // a fake host does not run rm
			step("a limited run after the removal", false, false, "c1")
		})
	}
}
