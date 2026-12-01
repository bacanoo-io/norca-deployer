// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

func installedWith(nodes map[string]string) *state.Installed {
	inst := &state.Installed{Nodes: map[string]*state.InstalledNode{}}
	for name, role := range nodes {
		inst.Nodes[name] = &state.InstalledNode{Role: role, Node: config.NodeConfig{
			Host: "10.9.0." + name[len(name)-1:], Hostname: name,
			Connection: config.ConnectionConfig{Mode: "ssh", SSHUser: "root"},
		}}
	}
	return inst
}

func planWith(masters, clients []string, decom ...config.DecommissionNode) *config.DeploymentPlan {
	p := &config.DeploymentPlan{}
	for _, m := range masters {
		p.Inventory.Masters = append(p.Inventory.Masters, config.NodeConfig{Host: "h-" + m, Hostname: m})
	}
	for _, c := range clients {
		p.Inventory.Clients = append(p.Inventory.Clients, config.NodeConfig{Host: "h-" + c, Hostname: c})
	}
	p.Inventory.Decommission = decom
	p.SetDefaults()
	return p
}

func TestNodeDeletedFromThePlanStopsApply(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "w1": "client", "w2": "client"})
	plan := planWith([]string{"s1"}, []string{"w1"})
	decom, _, err := resolveDecommission(plan, inst)
	if err != nil {
		t.Fatal(err)
	}
	err = checkInventory(plan, inst, decom)
	if err == nil || !strings.Contains(err.Error(), "w2") || !strings.Contains(err.Error(), "decommission") {
		t.Fatalf("expected the missing node w2 to stop the apply, got %v", err)
	}
}

func TestDecommissionByNameUsesTheInstalledNode(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{NodeConfig: config.NodeConfig{Hostname: "w2"}, PurgeData: true})
	decom, _, err := resolveDecommission(plan, inst)
	if err != nil {
		t.Fatal(err)
	}
	if len(decom) != 1 || decom[0].Role != "client" || decom[0].Host != "10.9.0.2" || decom[0].Connection.SSHUser != "root" || !decom[0].PurgeData {
		t.Fatalf("decommission entry not completed from the installed list: %+v", decom)
	}
	if err := checkInventory(plan, inst, decom); err != nil {
		t.Fatal(err)
	}
}

// An entry may name the host of an installed node with its own connection
// settings (another user, a key): the hostname and the rest of the node come
// from the installed list, the connection from the entry.
func TestDecommissionByHostWithAConnection(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
	inst.Nodes["w2"].Node.Platform = "linux"
	inst.Nodes["w2"].Node.PathOverrides = &config.PathConfig{DataDir: "/srv/norca"}
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{NodeConfig: config.NodeConfig{
		Host: "10.9.0.2", Connection: config.ConnectionConfig{SSHUser: "ops"}}})
	decom, _, err := resolveDecommission(plan, inst)
	if err != nil {
		t.Fatal(err)
	}
	d := decom[0]
	if d.Hostname != "w2" || d.Role != "client" || d.Connection.SSHUser != "ops" || d.Platform != "linux" ||
		d.PathOverrides == nil || d.PathOverrides.DataDir != "/srv/norca" {
		t.Fatalf("entry not completed from the installed list: %+v", d)
	}
}

// A node renamed on the same host: following the guard's hint and listing
// the old name under decommission would uninstall the node that runs under
// the new name. The entry is refused, and the guard explains the rename.
func TestDecommissionOfARenamedNodeIsRefused(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
	plan := planWith([]string{"s1"}, nil)
	plan.Inventory.Clients = []config.NodeConfig{{Host: "10.9.0.2", Hostname: "w2-new"}}

	err := checkInventory(plan, inst, nil)
	if err == nil || !strings.Contains(err.Error(), "w2") || !strings.Contains(err.Error(), "rename") {
		t.Fatalf("guard = %v, want the rename explained", err)
	}

	plan.Inventory.Decommission = []config.DecommissionNode{{NodeConfig: config.NodeConfig{Hostname: "w2"}}}
	_, _, err = resolveDecommission(plan, inst)
	if err == nil || !strings.Contains(err.Error(), "10.9.0.2") || !strings.Contains(err.Error(), "w2-new") {
		t.Fatalf("resolve = %v, want the entry refused", err)
	}
}

func TestDecommissionedEntryIsSkippedLater(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master"})
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{NodeConfig: config.NodeConfig{Hostname: "w2"}})
	decom, done, err := resolveDecommission(plan, inst)
	if err != nil || len(decom) != 0 || len(done) != 1 || done[0] != "w2" {
		t.Fatalf("decom=%v done=%v err=%v", decom, done, err)
	}
}

func TestUnknownDecommissionNeedsRole(t *testing.T) {
	inst := installedWith(nil)
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{NodeConfig: config.NodeConfig{
		Host: "10.0.0.9", Hostname: "old", Connection: config.ConnectionConfig{SSHUser: "root"}}})
	if _, _, err := resolveDecommission(plan, inst); err == nil || !strings.Contains(err.Error(), "set role") {
		t.Fatalf("expected a role error, got %v", err)
	}
}

func TestRoleChangeIsRefused(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "w1": "client"})
	plan := planWith([]string{"s1", "w1"}, nil)
	if err := checkInventory(plan, inst, nil); err == nil || !strings.Contains(err.Error(), "w1 (client -> master)") {
		t.Fatalf("expected a role change error, got %v", err)
	}
}

// fakeAPI answers the API calls of the first server and records them.
// servers are the Raft peers by node name; a peer removal takes one out.
// The nodes named in unreachable cannot be connected to, and on those in
// failUninstall the removal of the files fails.
type fakeAPI struct {
	mu            sync.Mutex
	events        []string
	servers       []string
	unreachable   map[string]bool
	failUninstall map[string]bool
}

// node is the connection to a node that is decommissioned.
func (a *fakeAPI) node(name string) *connector.FakeConnector {
	f := probed(debianProbe)
	f.Handler = func(cmd string) (string, error, bool) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if strings.Contains(cmd, "rm -f '/usr/local/bin/norca'") {
			a.events = append(a.events, "uninstall "+name)
			if a.failUninstall[name] {
				return "rm: cannot remove: Read-only file system", errors.New("exit status 1"), true
			}
		}
		return "", nil, false
	}
	return f
}

func (a *fakeAPI) conn() *connector.FakeConnector {
	f := connector.NewFakeConnector()
	f.Handler = func(cmd string) (string, error, bool) {
		a.mu.Lock()
		defer a.mu.Unlock()
		ok := func(body string) (string, error, bool) { return "< HTTP/1.1 200 OK\n" + body, nil, true }
		switch {
		case strings.Contains(cmd, "'/v1/nodes'"):
			return ok(`[{"ID":"n2","Name":"w2"}]`)
		case strings.Contains(cmd, "/v1/node/n2/drain"):
			a.events = append(a.events, "drain")
			return ok(`{}`)
		case strings.Contains(cmd, "'/v1/node/n2'"):
			a.events = append(a.events, "drain-status")
			return ok(`{"ID":"n2","DrainStrategy":null}`)
		case strings.Contains(cmd, "/v1/client/gc"):
			a.events = append(a.events, "gc")
			return ok(`{}`)
		case strings.Contains(cmd, "/v1/node/n2/purge"):
			a.events = append(a.events, "purge")
			return ok(`{}`)
		case strings.Contains(cmd, "/v1/operator/raft/configuration"):
			var servers []string
			for _, s := range a.servers {
				servers = append(servers, fmt.Sprintf(`{"ID":"id-%s","Node":"%s.global","Address":"addr-%s"}`, s, s, s))
			}
			return ok(`{"Servers":[` + strings.Join(servers, ",") + `]}`)
		case strings.Contains(cmd, "/v1/operator/raft/peer"):
			_, id, _ := strings.Cut(cmd, "id=id-")
			id, _, _ = strings.Cut(id, "'")
			a.events = append(a.events, "remove-peer "+id)
			a.servers = slices.DeleteFunc(a.servers, func(s string) bool { return s == id })
			return ok(``)
		case strings.Contains(cmd, "/v1/agent/force-leave"):
			a.events = append(a.events, "force-leave")
			return ok(``)
		case strings.Contains(cmd, "/v1/status/peers"):
			var peers []string
			for _, s := range a.servers {
				peers = append(peers, `"addr-`+s+`"`)
			}
			return ok("[" + strings.Join(peers, ",") + "]")
		}
		return "", nil, true
	}
	return f
}

func decomRunner(t *testing.T, plan *config.DeploymentPlan, inst *state.Installed, api *fakeAPI) (*Runner, *target, map[string]*connector.FakeConnector) {
	t.Helper()
	old := healthPollInterval
	healthPollInterval = time.Millisecond
	t.Cleanup(func() { healthPollInterval = old })

	plan.Upgrade.HealthTimeout = 1
	r := NewRunner(plan, nil)
	r.store = &state.Store{Dir: t.TempDir()}
	saved, err := r.store.LoadInstalled(plan.Metadata.Region)
	if err != nil {
		t.Fatal(err)
	}
	saved.Nodes = inst.Nodes // same map: the test sees the removals
	r.installed = saved
	if r.decom, r.decomDone, err = resolveDecommission(plan, inst); err != nil {
		t.Fatal(err)
	}
	nodes := map[string]*connector.FakeConnector{}
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		api.mu.Lock()
		defer api.mu.Unlock()
		api.events = append(api.events, "connect "+n.Hostname)
		if api.unreachable[n.Hostname] {
			return nil, errors.New("dial tcp " + n.Host + ":22: i/o timeout")
		}
		f := api.node(n.Hostname)
		nodes[n.Hostname] = f
		return f, nil
	}
	m := &plan.Inventory.Masters[0]
	first := &target{node: m, isMaster: true, paths: storage.ResolveNodePaths(m, plan), conn: api.conn()}
	return r, first, nodes
}

func TestDecommissionClientDrainsBeforeUninstallAndPurge(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{NodeConfig: config.NodeConfig{Hostname: "w2"}, PurgeData: true})
	api := &fakeAPI{}
	r, first, nodes := decomRunner(t, plan, inst, api)

	if err := r.decommission(first, ""); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(api.events, ", ")
	if got != "connect w2, drain, drain-status, gc, uninstall w2, purge" {
		t.Fatalf("events: %s", got)
	}
	script := strings.Join(nodes["w2"].Commands, "\n")
	for _, want := range []string{"systemctl disable --now norca", "xargs docker rm -f", "rm -f '/usr/local/bin/norca'", "rm -rf '/var/lib/norca'"} {
		if !strings.Contains(script, want) {
			t.Errorf("uninstall script lacks %q:\n%s", want, script)
		}
	}
	if _, e := inst.Lookup("w2"); e != nil {
		t.Fatal("the decommissioned node is still in the installed list")
	}
}

// Nothing of the agent outlives the uninstall: the unit has KillMode=process,
// so what its stop leaves in the cgroup of the unit (executors, logmon,
// docker_logger) is killed before the unit goes, and after the containers
// what still runs in the cgroups of the tasks.
func TestUninstallKillsWhatTheAgentLeaves(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{NodeConfig: config.NodeConfig{Hostname: "w2"}})
	r, first, nodes := decomRunner(t, plan, inst, &fakeAPI{})

	if err := r.decommission(first, ""); err != nil {
		t.Fatal(err)
	}
	script := strings.Join(nodes["w2"].Commands, "\n")
	at := 0
	for _, w := range []string{
		"systemctl disable --now norca",
		"systemctl kill --signal=SIGKILL norca",
		"rm -f /etc/systemd/system/norca.service",
		"xargs docker rm -f",
		`echo 1 >"${d}cgroup.kill"`,
		"find /sys/fs/cgroup/nomad.slice -mindepth 1 -depth -type d -exec rmdir {} \\;",
		"rm -f '/usr/local/bin/norca'",
	} {
		i := strings.Index(script[at:], w)
		if i < 0 {
			t.Fatalf("the uninstall lacks %q (in this order):\n%s", w, script)
		}
		at += i + len(w)
	}
}

func TestDecommissionServerLeavesRaftAfterStop(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "s3": "master"})
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{NodeConfig: config.NodeConfig{Hostname: "s3"}})
	api := &fakeAPI{servers: []string{"s1", "s3"}}
	r, first, nodes := decomRunner(t, plan, inst, api)

	if err := r.decommission(first, ""); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(api.events, ", ")
	if got != "connect s3, uninstall s3, remove-peer s3, force-leave" {
		t.Fatalf("events: %s", got)
	}
	if strings.Contains(strings.Join(nodes["s3"].Commands, "\n"), "rm -rf '/var/lib/norca'") {
		t.Fatal("data removed without purge_data")
	}
}

// Several servers leave in one apply: after each removal the apply waits
// for that removal, not for the final peer count of the plan.
func TestDecommissionTwoServersInOneApply(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "s2": "master", "s3": "master", "s4": "master", "s5": "master"})
	plan := planWith([]string{"s1", "s2", "s3"}, nil,
		config.DecommissionNode{NodeConfig: config.NodeConfig{Hostname: "s5"}},
		config.DecommissionNode{NodeConfig: config.NodeConfig{Hostname: "s4"}})
	api := &fakeAPI{servers: []string{"s1", "s2", "s3", "s4", "s5"}}
	r, first, _ := decomRunner(t, plan, inst, api)

	if err := r.decommission(first, ""); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(api.servers, ","); got != "s1,s2,s3" {
		t.Fatalf("raft peers after the apply: %s", got)
	}
	for _, name := range []string{"s4", "s5"} {
		if _, e := inst.Lookup(name); e != nil {
			t.Errorf("%s is still in the installed list", name)
		}
	}
}

// A failed uninstall is no removal: the apply fails, the client is not
// purged and stays in the installed list, so the next apply tries again.
func TestFailedUninstallKeepsTheNode(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{NodeConfig: config.NodeConfig{Hostname: "w2"}})
	api := &fakeAPI{failUninstall: map[string]bool{"w2": true}}
	r, first, _ := decomRunner(t, plan, inst, api)

	err := r.decommission(first, "")
	if err == nil || !strings.Contains(err.Error(), "uninstall") {
		t.Fatalf("err = %v, want the failed uninstall", err)
	}
	if slices.Contains(api.events, "purge") {
		t.Fatalf("purged after a failed uninstall: %v", api.events)
	}
	if _, e := inst.Lookup("w2"); e == nil {
		t.Fatal("the node was forgotten after a failed uninstall")
	}
}

// A node that cannot be reached is an error that names unreachable: true,
// and it stays in the list; a server is not taken out of Raft either.
func TestUnreachableNodeNeedsTheKey(t *testing.T) {
	for _, role := range []string{"client", "master"} {
		t.Run(role, func(t *testing.T) {
			inst := installedWith(map[string]string{"s1": "master", "s3": "master", "w2": "client"})
			leaving, masters := "w2", []string{"s1", "s3"}
			if role == "master" {
				leaving, masters = "s3", []string{"s1", "w2"}
				inst.Nodes["w2"].Role = "master"
			}
			plan := planWith(masters, nil, config.DecommissionNode{NodeConfig: config.NodeConfig{Hostname: leaving}})
			api := &fakeAPI{servers: []string{"s1", "s3", "w2"}, unreachable: map[string]bool{leaving: true}}
			r, first, _ := decomRunner(t, plan, inst, api)

			err := r.decommission(first, "")
			if err == nil || !strings.Contains(err.Error(), "unreachable: true") {
				t.Fatalf("err = %v, want the key named", err)
			}
			for _, e := range api.events {
				if e == "purge" || strings.HasPrefix(e, "remove-peer") {
					t.Fatalf("taken out of the cluster although it may still run: %v", api.events)
				}
			}
			if _, e := inst.Lookup(leaving); e == nil {
				t.Fatal("the node was forgotten")
			}
		})
	}
}

// unreachable: true: a machine that is gone for good is taken out of the
// cluster without a connection, and forgotten.
func TestUnreachableKeySkipsTheUninstall(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "s2": "master", "s3": "master", "w2": "client"})
	plan := planWith([]string{"s1", "s2"}, nil,
		config.DecommissionNode{NodeConfig: config.NodeConfig{Hostname: "w2"}, Unreachable: true},
		config.DecommissionNode{NodeConfig: config.NodeConfig{Hostname: "s3"}, Unreachable: true})
	api := &fakeAPI{servers: []string{"s1", "s2", "s3"}, unreachable: map[string]bool{"w2": true, "s3": true}}
	r, first, _ := decomRunner(t, plan, inst, api)

	if err := r.decommission(first, ""); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(api.events, ", ")
	if got != "drain, drain-status, gc, purge, remove-peer s3, force-leave" {
		t.Fatalf("events: %s", got)
	}
	for _, name := range []string{"w2", "s3"} {
		if _, e := inst.Lookup(name); e != nil {
			t.Errorf("%s is still in the installed list", name)
		}
	}
}

func TestDecommissionNeedsTokenWithACLs(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{NodeConfig: config.NodeConfig{Hostname: "w2"}})
	plan.Security.ACL = &config.ACLConfig{Enabled: true, ManagementTokenOutput: "token"}
	r, first, _ := decomRunner(t, plan, inst, &fakeAPI{})
	if err := r.decommission(first, ""); err == nil || !strings.Contains(err.Error(), "management token") {
		t.Fatalf("expected a token error, got %v", err)
	}
}

// The uninstall of a Windows node removes the directory of the deployer
// (the scripts of the plan and their markers), as it removes
// /var/lib/norca-deployer on Linux.
func TestWindowsUninstallRemovesTheScripts(t *testing.T) {
	paths := storage.ResolveNodePaths(&config.NodeConfig{Platform: "windows"}, loadPlan(t, "metadata: {name: prod, region: eu}\ninventory: {masters: [{host: 10.0.0.1}]}\n"))
	want := `Remove-Item -Recurse -Force -ErrorAction SilentlyContinue -LiteralPath 'C:\ProgramData\norca-deployer';`
	for _, purge := range []bool{false, true} {
		if got := windowsUninstallScript(paths, purge); !strings.Contains(got, want) {
			t.Errorf("purge %t: %s", purge, got)
		}
	}
}
