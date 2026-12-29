// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// laterApply is the decommission of the next apply. It knows what the runs before left in the
// state directory of r, and returns what it did in the cluster and on the machines, and what it
// printed.
func laterApply(t *testing.T, r *Runner, plan *config.DeploymentPlan, api *fakeAPI) (done []string, out string, err error) {
	t.Helper()
	next, first, _ := decomRunner(t, planWith([]string{"s1"}, nil), installedWith(nil), api)
	next.plan, next.store = plan, r.store
	if err := next.loadInventory(); err != nil {
		return nil, "", err
	}
	before := len(api.events)
	out = captureStdout(t, func() { err = next.decommission(first, "") })
	return api.events[before:], out, err
}

const wasRemoved = " was decommissioned earlier (the entry can be removed from the plan)\n"

var ownLogin = config.ConnectionConfig{Mode: "ssh", SSHUser: "root"}

// A node is decommissioned once, however long its entry stays in the plan and whatever it says:
// its machine can be a node of another cluster by now.
func TestDecommission_OnlyOnce(t *testing.T) {
	entry := func(change func(*config.DecommissionNode)) config.DecommissionNode {
		d := config.DecommissionNode{Hostname: "w2", Host: "10.9.0.2", Role: config.RoleClient, Connection: ownLogin}
		if change != nil {
			change(&d)
		}
		return d
	}
	for _, tt := range []struct {
		name      string
		installed bool // the list has the node
		client    string
		first     config.DecommissionNode
		later     []config.DecommissionNode // the entry of the later applies, first when empty
	}{
		{name: "with a login", first: entry(nil)},
		{name: "with purge_data", first: entry(func(d *config.DecommissionNode) { d.PurgeData = true })},
		{name: "with a login, installed by this deployer", installed: true, first: entry(func(d *config.DecommissionNode) { d.Role = "" })},
		{name: "changed later", first: entry(nil), later: []config.DecommissionNode{
			entry(func(d *config.DecommissionNode) { d.Role = "" }),
			entry(func(d *config.DecommissionNode) { d.Role = config.RoleMaster }),
			entry(func(d *config.DecommissionNode) { d.Host = "" }),
			entry(func(d *config.DecommissionNode) { d.Host = "10.9.0.7" }),
			entry(func(d *config.DecommissionNode) { d.Connection = config.ConnectionConfig{} }),
			entry(func(d *config.DecommissionNode) { d.Connection.SSHKeyPath, d.Connection.SSHAgent = "gone.pem", true }),
			entry(func(d *config.DecommissionNode) { d.Unreachable = true }),
			{Hostname: "w2", Unreachable: true},
			{Host: "10.9.0.2", Connection: ownLogin},
		}},
		{name: "by its name", installed: true, first: config.DecommissionNode{Hostname: "w2"}},
		{name: "by its host", installed: true, first: config.DecommissionNode{Host: "10.9.0.2"}, later: []config.DecommissionNode{{Host: "10.9.0.2"}, {Hostname: "w2", Unreachable: true}}},
		{name: "gone, with a login", first: entry(func(d *config.DecommissionNode) { d.Unreachable = true })},
		{name: "gone, installed by this deployer", installed: true, first: config.DecommissionNode{Hostname: "w2", Unreachable: true}},
		{name: "gone, and only the cluster has it", first: config.DecommissionNode{Hostname: "w2", Unreachable: true}},
		{name: "gone, and the cluster does not have it", client: "w9", first: config.DecommissionNode{Hostname: "w2", Unreachable: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			nodes := map[string]string{"s1": config.RoleMaster}
			if tt.installed {
				nodes["w2"] = config.RoleClient
			}
			// The cluster goes on having a node of this name, which is another one then.
			api := &fakeAPI{servers: []string{"s1"}, clientNode: tt.client}
			r, first, _ := decomRunner(t, planWith([]string{"s1"}, nil, tt.first), installedWith(nodes), api)
			if err := r.decommission(first, ""); err != nil {
				t.Fatal(err)
			}
			if did := len(api.events) > 0; did != (tt.client == "") {
				t.Errorf("events %q", api.events)
			}
			if len(tt.later) == 0 {
				tt.later = []config.DecommissionNode{tt.first, tt.first}
			}
			for _, d := range tt.later {
				plan := planWith([]string{"s1"}, nil, d)
				done, out, err := laterApply(t, r, plan, api)
				if err != nil || len(done) > 0 || out != "    "+config.NodeKey(&d.NodeConfig)+wasRemoved {
					t.Errorf("%+v: err %v, events %q, printed\n%s", d, err, done, out)
				}
			}
		})
	}
}

// What the cluster does not know has nothing to be taken out, and the apply says so.
func TestDecommission_GoneAndNotInTheCluster(t *testing.T) {
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "w2", Unreachable: true})
	api := &fakeAPI{servers: []string{"s1"}, clientNode: "w9"}
	r, first, _ := decomRunner(t, plan, installedWith(nil), api)
	var err error
	out := captureStdout(t, func() { err = r.decommission(first, "") })
	const want = "    The cluster has no node w2, so nothing is changed for it, and it counts as decommissioned (the entry can be removed from the plan)\n"
	if err != nil || out != want || len(api.events) > 0 {
		t.Errorf("err %v, events %q, printed\n%s", err, api.events, out)
	}
}

// purge_data that comes too late: nobody knows whose machine it is now.
func TestDecommission_PurgeDataTooLate(t *testing.T) {
	for _, tt := range []struct {
		name         string
		first, later bool
		warns        bool
	}{
		{"asked for later", false, true, true},
		{"asked for at once", true, true, false},
		{"never asked for", false, false, false},
		{"not asked for any more", true, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plan := func(purge bool) *config.DeploymentPlan {
				return planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "w2", PurgeData: purge})
			}
			inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
			inst.Nodes["w2"].Node.PathOverrides = &config.PathConfig{DataDir: "/srv/w2"}
			api := &fakeAPI{servers: []string{"s1"}}
			r, first, _ := decomRunner(t, plan(tt.first), inst, api)
			if err := r.decommission(first, ""); err != nil {
				t.Fatal(err)
			}
			want := "    w2" + wasRemoved
			if tt.warns {
				want += "    [WARN] w2: purge_data deletes nothing, as the node was decommissioned earlier. " +
					"These directories stayed on its machine then: /srv/w2, /var/log/norca, /opt/norca/apps\n"
			}
			if done, out, err := laterApply(t, r, plan(tt.later), api); err != nil || len(done) > 0 || out != want {
				t.Errorf("err %v, events %q, printed\n%s", err, done, out)
			}
		})
	}
}

// With a master key the list is encrypted, and later applies read it all the same.
func TestDecommission_OnlyOnceWithAnEncryptedList(t *testing.T) {
	_, key, err := crypto.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	vault, err := crypto.NewVault(key)
	if err != nil {
		t.Fatal(err)
	}
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "w2", Host: "10.9.0.2", Role: config.RoleClient, Connection: ownLogin})
	api := &fakeAPI{servers: []string{"s1"}}
	r, first, _ := decomRunner(t, plan, installedWith(map[string]string{"s1": "master"}), api)
	dir := r.store.Dir
	r.store = state.New(plan, vault)
	r.store.Dir = dir
	if err := r.decommission(first, ""); err != nil {
		t.Fatal(err)
	}
	if list := readFile(t, r.store.Path("nodes-"+plan.Metadata.Region+".json")); !strings.HasPrefix(list, crypto.EncryptedPrefix) {
		t.Errorf("the list:\n%s", list)
	}
	if done, out, err := laterApply(t, r, plan, api); err != nil || len(done) > 0 || out != "    w2"+wasRemoved {
		t.Errorf("err %v, events %q, printed\n%s", err, done, out)
	}
}

// A node that did not go to the end is worked on again.
func TestDecommission_FailedOneIsNoRemovedNode(t *testing.T) {
	d := config.DecommissionNode{Hostname: "w2", Host: "10.9.0.2", Role: config.RoleClient, Connection: ownLogin}
	plan := planWith([]string{"s1"}, nil, d)
	api := &fakeAPI{servers: []string{"s1"}, failUninstall: map[string]bool{"w2": true}}
	r, first, _ := decomRunner(t, plan, installedWith(map[string]string{"s1": "master"}), api)
	if err := r.decommission(first, ""); err == nil {
		t.Fatal("no error")
	}
	if n := r.installed.RemovedAs(&d.NodeConfig); n != nil {
		t.Errorf("recorded %+v", n)
	}
	api.failUninstall = nil
	if done, _, err := laterApply(t, r, plan, api); err != nil || !slices.Contains(done, "uninstall w2") {
		t.Errorf("err %v, events %q", err, done)
	}
}

// A node that was added again under its old name is another matter than the removal before.
func TestDecommission_InstalledAgain(t *testing.T) {
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "w2", Host: "10.9.0.2", Role: config.RoleClient, Connection: ownLogin})
	api := &fakeAPI{servers: []string{"s1"}}
	r, first, _ := decomRunner(t, plan, installedWith(map[string]string{"s1": "master"}), api)
	if err := r.decommission(first, ""); err != nil {
		t.Fatal(err)
	}
	r.installed.Record(&config.NodeConfig{Hostname: "w2", Host: "10.9.0.8", Connection: ownLogin}, config.RoleClient, "v0.2.0", nil)
	if err := r.saveInstalled(); err != nil {
		t.Fatal(err)
	}
	api.down = nil
	if done, _, err := laterApply(t, r, plan, api); err != nil || !slices.Contains(done, "uninstall w2") {
		t.Errorf("err %v, events %q", err, done)
	}
	if done, _, err := laterApply(t, r, plan, api); err != nil || len(done) > 0 {
		t.Errorf("the apply after it: err %v, events %q", err, done)
	}
}

// What no entry names any more is forgotten, so an entry that comes back is worked on again.
func TestDecommission_ForgetsWhatNoEntryNames(t *testing.T) {
	d := config.DecommissionNode{Hostname: "w2", Host: "10.9.0.2", Role: config.RoleClient, Connection: ownLogin}
	with, without := planWith([]string{"s1"}, nil, d), planWith([]string{"s1"}, nil)
	api := &fakeAPI{servers: []string{"s1"}}
	r, first, _ := decomRunner(t, with, installedWith(map[string]string{"s1": "master"}), api)
	if err := r.decommission(first, ""); err != nil {
		t.Fatal(err)
	}
	if done, out, err := laterApply(t, r, without, api); err != nil || len(done) > 0 || out != "" {
		t.Errorf("without the entry: err %v, events %q, printed\n%s", err, done, out)
	}
	if list := readFile(t, r.store.Path("nodes-"+with.Metadata.Region+".json")); strings.Contains(list, "w2") {
		t.Errorf("the list:\n%s", list)
	}
	api.down = nil
	if done, _, err := laterApply(t, r, with, api); err != nil || !slices.Contains(done, "uninstall w2") {
		t.Errorf("with the entry again: err %v, events %q", err, done)
	}
}

// The machine of a removed node can be another node of this cluster by now. An entry that has
// both names is about the removed one, and nothing stands in the way of the new one.
func TestResolveDecommission_RemovedNodeAndItsMachine(t *testing.T) {
	entry := config.DecommissionNode{Hostname: "w2", Host: "10.9.0.5", Role: config.RoleClient, Connection: ownLogin}
	inst := installedWith(map[string]string{"s1": "master", "w5": "client"})
	inst.RecordRemoved(&entry.NodeConfig, config.RoleClient, nil)
	inPlan := planWith([]string{"s1"}, nil, entry)
	inPlan.Inventory.Clients = []config.NodeConfig{inst.Nodes["w5"].Node}
	decom, unlisted, err := resolveDecommission(inPlan, inst)
	if err != nil || len(decom) > 0 || len(unlisted) != 1 {
		t.Errorf("w5 is in the plan: %+v, %+v, %v", decom, unlisted, err)
	}
	// w5 was deleted from the plan, and the entry about w2 does not decommission it.
	plan := planWith([]string{"s1"}, nil, entry)
	decom, _, err = resolveDecommission(plan, inst)
	if err != nil || len(decom) > 0 {
		t.Fatalf("w5 is not in the plan: %+v, %v", decom, err)
	}
	if err := checkInventory(plan, inst, decom); err == nil || !strings.Contains(err.Error(), "w5 (10.9.0.5, client)") {
		t.Errorf("got %v", err)
	}
	// It goes with an entry of its own, by its name or by the address that both had.
	for _, w5 := range []config.DecommissionNode{{Hostname: "w5"}, {Host: "10.9.0.5"}} {
		decom, unlisted, err := resolveDecommission(planWith([]string{"s1"}, nil, entry, w5), inst)
		if err != nil || len(decom) != 1 || decom[0].Hostname != "w5" || len(unlisted) != 1 || unlisted[0].Hostname != "w2" {
			t.Errorf("%+v: %+v, %+v, %v", w5, decom, unlisted, err)
		}
	}
}

// removedFrom notes nodes as removed in the state directory of a plan.
func removedFrom(t *testing.T, plan *config.DeploymentPlan, nodes ...config.NodeConfig) {
	t.Helper()
	store, err := state.Open(plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := store.LoadInstalled(plan.Metadata.Region)
	if err != nil {
		t.Fatal(err)
	}
	for i := range nodes {
		inst.RecordRemoved(&nodes[i], config.RoleClient, []string{"/var/lib/norca"})
	}
	if err := store.SaveInstalled(inst); err != nil {
		t.Fatal(err)
	}
}

func TestInventoryReport_RemovedNodes(t *testing.T) {
	plan := loadPlan(t, strings.Replace(restartPendingPlan, "  masters:\n", `  decommission:
    - {hostname: w2, host: 10.0.0.2, connection: {ssh_user: root}}
    - {hostname: w3, host: 10.0.0.3, purge_data: true}
    - {hostname: w4, unreachable: true}
  masters:
`, 1))
	removedFrom(t, plan, config.NodeConfig{Hostname: "w2"}, config.NodeConfig{Hostname: "w3"}, config.NodeConfig{Hostname: "w4"})
	report, err := InventoryReport(plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	const earlier = "decommissioned earlier (entry can be removed)"
	want := []NodeStatus{{Key: "w2", Status: earlier},
		{Key: "w3", Status: "decommissioned earlier, and its data stayed on the machine (entry can be removed)"}, {Key: "w4", Status: earlier}}
	if got := report[1:]; !slices.Equal(got, want) {
		t.Errorf("got %+v", got)
	}
}

// removedCluster is a cluster after an apply whose plan has entries about nodes that an apply
// before removed. Their machine is the one of c2, which is a node of another cluster by now.
func removedCluster(t *testing.T, entries ...string) (*readCluster, *clusterAPI) {
	t.Helper()
	c, f := leavingCluster(t, leavingC2, entries...)
	c.changeList(t, func(nodes map[string]*state.InstalledNode) { delete(nodes, "c2") })
	removedFrom(t, c.plan, config.NodeConfig{Hostname: "c2", Host: "10.0.0.5"})
	c.hosts["10.0.0.5"].cmds = nil
	return c, f
}

// removedEntry has a login of its own, and no role: an apply that worked on it again would stop.
const removedEntry = "{hostname: c2, host: 10.0.0.5, purge_data: true, connection: {ssh_user: root}}"

const tooLateC2 = "c2: purge_data deletes nothing, as the node was decommissioned earlier. These directories stayed on its machine then: /var/lib/norca"

// A whole apply does not connect the machine of a removed node, and keeps what it knows of it.
func TestApply_RemovedNode(t *testing.T) {
	c, f := removedCluster(t, removedEntry)
	f.applies = true
	for range 2 {
		run := c.limitedApply(t, nil)
		if run.err != nil {
			t.Fatalf("%v\n%s", run.err, run.out)
		}
		if !strings.Contains(run.out, "    c2"+wasRemoved+"    [WARN] "+tooLateC2+"\n") {
			t.Errorf("printed\n%s", run.out)
		}
		if run.logs["10.0.0.5"] != nil || len(c.hosts["10.0.0.5"].cmds) > 0 {
			t.Error("c2 was connected")
		}
	}
	for _, call := range f.calls {
		if strings.Contains(call, "/purge") || strings.Contains(call, "/drain") {
			t.Errorf("the cluster was asked %s", call)
		}
	}
}

// A limited apply does not look at the entries, so it forgets nothing.
func TestApplyLimit_KeepsTheRemovedNodes(t *testing.T) {
	c, f := removedCluster(t, removedEntry)
	f.applies = true
	c.plan.Inventory.Decommission = nil
	names := func() (res []string) {
		inst, err := state.New(c.plan, nil).LoadInstalled("eu")
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range inst.Removed {
			res = append(res, n.Name)
		}
		return res
	}
	for _, limit := range [][]string{{"c1"}, {"s1"}} {
		if run := c.limitedApply(t, nil, limit...); run.err != nil {
			t.Fatalf("%v\n%s", run.err, run.out)
		}
		if got := names(); !slices.Equal(got, []string{"c2"}) {
			t.Errorf("--limit %q leaves %q", limit, got)
		}
	}
	if run := c.limitedApply(t, nil); run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	if got := names(); len(got) > 0 {
		t.Errorf("an apply of all nodes leaves %q", got)
	}
}

// The commands that only read decide as an apply does, and write nothing.
func TestReadOnly_RemovedNode(t *testing.T) {
	c, _ := removedCluster(t, removedEntry)
	list := func() string { return readFile(t, state.New(c.plan, nil).Path("nodes-eu.json")) }
	before := list()

	if res := c.check(t, c.checker(nil)); len(res.Notes.Refusals) > 0 || len(res.Nodes) != 2 {
		t.Errorf("the check of the daemon: %+v", res)
	}
	r := c.runner()
	lines, left := leavingLines(t, c, r)
	if len(lines) > 0 || len(left) > 0 {
		t.Errorf("the plan has %q", lines)
	}
	if n := r.Notes(); len(n.Refusals) > 0 || !slices.Contains(n.Warnings, tooLateC2) {
		t.Errorf("notes of the plan: %+v", n)
	}
	if len(c.hosts["10.0.0.5"].cmds) > 0 {
		t.Error("c2 was asked")
	}
	if list() != before {
		t.Errorf("the list was written:\n%s", list())
	}
}

func TestStatus_RemovedNode(t *testing.T) {
	c, _ := newStatusCluster(t, threeServers)
	c.plan.Inventory.Decommission = []config.DecommissionNode{{Hostname: "old", Host: "10.0.0.9", Connection: ownLogin}}
	line := func() StatusLine { n := c.status(t, c.runner()).Nodes; return n[len(n)-1] }
	if l := line(); l.Kind != "installed_nodes" || !strings.Contains(l.Detail, "set role") {
		t.Errorf("a node that nobody knows: %+v", l)
	}
	removedFrom(t, c.plan, config.NodeConfig{Hostname: "old", Host: "10.0.0.9"})
	if l := line(); l.Kind != "node" || l.Name != "c1" {
		t.Errorf("a removed node: %+v", l)
	}
}
