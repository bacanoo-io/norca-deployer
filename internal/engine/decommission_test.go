// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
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
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "w2", PurgeData: true})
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

// writeInventoryFiles writes the files of a checkout and loads its plan
// us-east/cluster.hcl.
func writeInventoryFiles(t *testing.T, files map[string]string) *config.DeploymentPlan {
	t.Helper()
	root := t.TempDir()
	for name, text := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return loadPlanFile(t, filepath.Join(root, "us-east", "cluster.hcl"))
}

const (
	inventoryDirPlan = "metadata {\n  region = \"us-east\"\n}\ninventory {\n  dir = \"../inventory\"\n}\n"
	inventoryServer  = "masters {\n  host = \"10.9.0.1\"\n  hostname = \"s1\"\n}\n"
	inventoryClient  = "clients {\n  host = \"10.9.0.2\"\n  hostname = \"w2\"\n  connection {\n    ssh_user = \"deploy\"\n    ssh_key_path = \"keys/w2\"\n  }\n}\n"
)

// The list of installed nodes is keyed by node: a node that moves from the
// plan into the directory is the same node, not a new and a missing one.
func TestNodeMovedIntoTheInventoryDirectoryStaysInstalled(t *testing.T) {
	inPlan := writeInventoryFiles(t, map[string]string{
		"us-east/cluster.hcl": "metadata {\n  region = \"us-east\"\n}\ninventory {\n" + inventoryServer + inventoryClient + "}\n",
	})
	inst := &state.Installed{Nodes: map[string]*state.InstalledNode{}}
	inst.Record(&inPlan.Inventory.Masters[0], config.RoleMaster, "v0.2.0", nil)
	inst.Record(&inPlan.Inventory.Clients[0], config.RoleClient, "v0.2.0", nil)

	inDir := writeInventoryFiles(t, map[string]string{
		"us-east/cluster.hcl":           inventoryDirPlan,
		"inventory/us-east/servers.hcl": inventoryServer,
		"inventory/us-east/clients.hcl": inventoryClient,
	})
	if err := checkInventory(inDir, inst, nil); err != nil {
		t.Error(err)
	}
	for _, n := range []*config.NodeConfig{&inDir.Inventory.Masters[0], &inDir.Inventory.Clients[0]} {
		if inst.Nodes[config.NodeKey(n)] == nil {
			t.Errorf("%s is a new node", config.NodeKey(n))
		}
	}
}

// A node that was installed from an inventory directory is decommissioned by
// its name in another checkout. Its key was relative to the inventory file,
// and is found there.
func TestDecommissionFromAnotherCheckoutFindsTheKey(t *testing.T) {
	first := writeInventoryFiles(t, map[string]string{
		"us-east/cluster.hcl":         inventoryDirPlan,
		"inventory/us-east/nodes.hcl": inventoryServer + inventoryClient,
	})
	store, err := state.Open(first, nil)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := store.LoadInstalled("us-east")
	if err != nil {
		t.Fatal(err)
	}
	inst.Record(&first.Inventory.Masters[0], config.RoleMaster, "v0.2.0", nil)
	inst.Record(&first.Inventory.Clients[0], config.RoleClient, "v0.2.0", nil)
	if err := store.SaveInstalled(inst); err != nil {
		t.Fatal(err)
	}
	list, err := os.ReadFile(store.Path("nodes-us-east.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(list), "nodes.hcl") {
		t.Errorf("the list has the place of the node:\n%s", list)
	}

	second := writeInventoryFiles(t, map[string]string{
		"us-east/cluster.hcl":                        inventoryDirPlan,
		"us-east/.norca-deployer/nodes-us-east.json": string(list),
		"inventory/us-east/nodes.hcl":                inventoryServer + "decommission {\n  hostname = \"w2\"\n}\n",
		"inventory/us-east/keys/w2":                  "the key of w2",
	})
	inst, err = state.OpenReadOnly(second, nil).LoadInstalled("us-east")
	if err != nil {
		t.Fatal(err)
	}
	decom, _, err := resolveDecommission(second, inst)
	if err != nil {
		t.Fatal(err)
	}
	if len(decom) != 1 || decom[0].Host != "10.9.0.2" || decom[0].Connection.SSHUser != "deploy" {
		t.Fatalf("entry not completed from the installed list: %+v", decom)
	}
	if got, want := decom[0].Source, "../inventory/us-east/nodes.hcl: decommission[0]"; got != want {
		t.Errorf("source of the entry %q, want %q", got, want)
	}
	if err := checkInventory(second, inst, decom); err != nil {
		t.Error(err)
	}
	// As createConnector finds it.
	key, err := os.ReadFile(second.ResolveLocalPath(decom[0].Connection.SSHKeyPath))
	if err != nil || string(key) != "the key of w2" {
		t.Errorf("the key %s: %q, %v", decom[0].Connection.SSHKeyPath, key, err)
	}
}

// An error about an entry of the inventory directory names its file and its
// place there; one about an entry of the plan does not change.
func TestDecommissionErrorsNameTheEntry(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
	const source = "../inventory/us-east/nodes.hcl: decommission[0]"
	ssh := config.ConnectionConfig{SSHUser: "root"}
	tests := []struct {
		name   string
		node   config.NodeConfig
		role   string
		inPlan string
		inDir  string
	}{
		{"another role", config.NodeConfig{Hostname: "w2"}, config.RoleMaster,
			"decommission w2: role master, but", source + " (w2): role master, but"},
		{"no role", config.NodeConfig{Hostname: "old", Host: "10.0.0.9", Connection: ssh}, "",
			"decommission old: not in the installed nodes", source + " (old): not in the installed nodes"},
		{"no hostname", config.NodeConfig{Host: "10.0.0.9", Connection: ssh}, config.RoleClient,
			"decommission 10.0.0.9: hostname is required", source + " (10.0.0.9): hostname is required"},
		{"a node of the plan at its host", config.NodeConfig{Hostname: "w2"}, "",
			"decommission w2: its host 10.9.0.2 is", source + " (w2): its host 10.9.0.2 is"},
	}
	for _, tt := range tests {
		for _, from := range []struct{ source, want string }{{"", tt.inPlan}, {source, tt.inDir}} {
			d := config.DecommissionNode{NodeConfig: tt.node, Role: tt.role}
			d.Source = from.source
			plan := planWith([]string{"s1"}, nil, d)
			plan.Inventory.Clients = []config.NodeConfig{{Host: "10.9.0.2", Hostname: "w2-new"}}
			if _, _, err := resolveDecommission(plan, inst); err == nil || !strings.HasPrefix(err.Error(), from.want) {
				t.Errorf("%s: got %v, want %q", tt.name, err, from.want)
			}
		}
	}
}

// An entry may name the host of an installed node with its own connection
// settings (another user, a key): the hostname and the rest of the node come
// from the installed list, the connection from the entry.
func TestDecommissionByHostWithAConnection(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
	inst.Nodes["w2"].Node.Platform = "linux"
	inst.Nodes["w2"].Node.PathOverrides = &config.PathConfig{DataDir: "/srv/norca"}
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{
		Host: "10.9.0.2", Connection: config.ConnectionConfig{SSHUser: "ops"}})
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

// An entry with connection settings for a Windows node, as a plan file
// writes it (loaded, with the defaults of the plan): the platform, the
// architecture and the SSH port the entry does not set stay those of the
// installed node; the defaults of the plan do not turn it into a Linux node
// on port 22 (review of fix/review-2026-12-01, item A4).
func TestDecommissionEntryKeepsThePlatformOfTheInstalledNode(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
	w2 := &inst.Nodes["w2"].Node
	w2.Platform, w2.Arch = "windows", "arm64"
	w2.Connection.SSHPort, w2.Connection.HostKeyChecking, w2.Connection.KnownHostsFile = 2222, config.HostKeyStrict, "/etc/norca/known_hosts"
	plan := loadPlan(t, `metadata: {name: prod, region: global}
inventory:
  masters: [{host: 10.9.0.1, hostname: s1}]
  decommission:
    - {hostname: w2, connection: {ssh_user: Administrator, ssh_password: secret}}
    - {hostname: w9, role: client, host: 10.9.0.9, connection: {ssh_user: root}}
`)
	decom, _, err := resolveDecommission(plan, inst)
	if err != nil {
		t.Fatal(err)
	}
	d := decom[0]
	c := d.Connection
	if d.Platform != "windows" || d.Arch != "arm64" || c.SSHPort != 2222 || c.HostKeyChecking != config.HostKeyStrict ||
		c.KnownHostsFile != "/etc/norca/known_hosts" || c.SSHUser != "Administrator" || c.Mode != "ssh" {
		t.Fatalf("entry of the installed Windows node: %+v", d.NodeConfig)
	}
	// A node that is not in the list gets the defaults of a node.
	d = decom[1]
	c = d.Connection
	if d.Platform != "linux" || d.Arch != "amd64" || c.Mode != "ssh" || c.SSHPort != 22 || c.HostKeyChecking != config.HostKeyTOFU {
		t.Fatalf("entry of a node that is not in the list: %+v", d.NodeConfig)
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

	plan.Inventory.Decommission = []config.DecommissionNode{{Hostname: "w2"}}
	_, _, err = resolveDecommission(plan, inst)
	if err == nil || !strings.Contains(err.Error(), "10.9.0.2") || !strings.Contains(err.Error(), "w2-new") {
		t.Fatalf("resolve = %v, want the entry refused", err)
	}
}

// A machine that is gone for good, whose address a new node of the plan got:
// an unreachable: true entry uninstalls nothing from that address (it takes
// the node out of the cluster by its name), so it is no rename and is not
// refused (review of fix/review-2026-12-01, item A5).
func TestUnreachableEntryOfAReusedAddress(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
	plan := planWith([]string{"s1"}, nil)
	plan.Inventory.Clients = []config.NodeConfig{{Host: "10.9.0.2", Hostname: "w5"}}
	plan.Inventory.Decommission = []config.DecommissionNode{{Hostname: "w2", Unreachable: true}}

	decom, _, err := resolveDecommission(plan, inst)
	if err != nil {
		t.Fatal(err)
	}
	if len(decom) != 1 || decom[0].Hostname != "w2" {
		t.Fatalf("decommission entries: %+v", decom)
	}
	if err := checkInventory(plan, inst, decom); err != nil {
		t.Fatal(err)
	}
}

// A node of the plan can have moved, and its old address is that of an entry. The entry is not
// about this node, whatever else it says.
func TestDecommission_OldAddressOfAnotherNode(t *testing.T) {
	for name, tt := range map[string]struct {
		entry string
		err   string // "" for an apply that leaves w2 as it is
		names string // what the apply says of old
	}{
		"gone":        {entry: "{hostname: old, host: 10.9.0.2, unreachable: true}", names: "The cluster has no node old"},
		"no login":    {entry: "{hostname: old, host: 10.9.0.2}", names: "old was decommissioned earlier"},
		"only a host": {entry: "{host: 10.9.0.2}", err: "decommission 10.9.0.2: the installed node w2 has this address, and it is in masters or clients of the plan (10.9.0.77). If another node leaves, set its hostname"},
		"host, gone":  {entry: "{host: 10.9.0.2, unreachable: true}", err: "decommission 10.9.0.2: the installed node w2 has this address"},
	} {
		t.Run(name, func(t *testing.T) {
			plan := loadPlan(t, `metadata: {name: prod, region: global}
inventory:
  masters: [{host: 10.9.0.1, hostname: s1}]
  clients: [{host: 10.9.0.77, hostname: w2}]
  decommission: [`+tt.entry+`]
`)
			api := &fakeAPI{servers: []string{"s1"}}
			r, first, _ := decomRunner(t, planWith([]string{"s1"}, nil), installedWith(map[string]string{"s1": "master", "w2": "client"}), api)
			r.plan = plan
			var err error
			if r.decom, r.unlisted, err = resolveDecommission(plan, r.installed); err == nil {
				err = checkInventory(plan, r.installed, r.decom)
			}
			if tt.err != "" {
				if err == nil || !strings.HasPrefix(err.Error(), tt.err) {
					t.Errorf("got %v, want %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			out := captureStdout(t, func() { err = r.decommission(first, "") })
			if err != nil || len(api.events) > 0 || r.installed.Nodes["w2"] == nil || !strings.Contains(out, tt.names) {
				t.Errorf("err %v, events %q, the list has %+v, printed\n%s", err, api.events, r.installed.Nodes, out)
			}
		})
	}
}

// Two nodes of the list can have one address, after a run that stopped half way. An entry with
// nothing else does not say which one leaves.
func TestDecommission_AddressOfTwoNodes(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "w2": "client", "x2": "client"})
	_, _, err := resolveDecommission(planWith([]string{"s1"}, nil, config.DecommissionNode{Host: "10.9.0.2"}), inst)
	if err == nil || err.Error() != "decommission 10.9.0.2: the installed nodes w2 and x2 have this address. Set the hostname of the one that leaves" {
		t.Errorf("got %v", err)
	}
	decom, _, err := resolveDecommission(planWith([]string{"s1"}, nil, config.DecommissionNode{Host: "10.9.0.2", Hostname: "x2"}), inst)
	if err != nil || len(decom) != 1 || decom[0].Hostname != "x2" {
		t.Errorf("with a hostname: %+v, %v", decom, err)
	}
}

// The entry has only what is not as in the list: purge_data has to find all directories of the node.
func TestDecommission_PathsKeyByKey(t *testing.T) {
	keys := reflect.TypeFor[config.PathConfig]()
	stored := func() (p config.PathConfig) {
		for i := range keys.NumField() {
			reflect.ValueOf(&p).Elem().Field(i).SetString("/stored/" + keys.Field(i).Name)
		}
		return p
	}
	for i := range keys.NumField() {
		for _, login := range []config.ConnectionConfig{{}, ownLogin} {
			inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
			before := stored()
			inst.Nodes["w2"].Node.PathOverrides = &before
			var paths config.PathConfig
			want := stored()
			for _, p := range []*config.PathConfig{&paths, &want} {
				reflect.ValueOf(p).Elem().Field(i).SetString("/entry")
			}
			res, _, err := resolveDecommission(planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "w2", Connection: login, PathOverrides: &paths}), inst)
			if err != nil {
				t.Fatal(err)
			}
			if got := res[0].PathOverrides; got == nil || *got != want {
				t.Errorf("%s, with a login %t: got %+v", keys.Field(i).Name, login.HasConnection(), got)
			}
			if before != stored() {
				t.Errorf("%s: the list has %+v now", keys.Field(i).Name, before)
			}
		}
	}
}

// A node can have /var/log for its logs since a plan that could have that. It stays there when the
// node leaves.
func TestDecommission_NoPurgeOfTheSystem(t *testing.T) {
	for _, purge := range []bool{true, false} {
		inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
		inst.Nodes["w2"].Node.PathOverrides = &config.PathConfig{LogDir: "/var/log"}
		_, _, err := resolveDecommission(planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "w2", PurgeData: purge}), inst)
		if (err != nil) != purge || purge && !strings.Contains(err.Error(), "purge_data deletes log_dir, but /var/log is a directory of the system") {
			t.Errorf("purge_data %t: %v", purge, err)
		}
	}
}

func TestDecommissionedEntryIsSkippedLater(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master"})
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "w2"})
	decom, done, err := resolveDecommission(plan, inst)
	if err != nil || len(decom) != 0 || len(done) != 1 || done[0].Hostname != "w2" {
		t.Fatalf("decom=%v done=%v err=%v", decom, done, err)
	}
}

func TestUnknownDecommissionNeedsRole(t *testing.T) {
	inst := installedWith(nil)
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{
		Host: "10.0.0.9", Hostname: "old", Connection: config.ConnectionConfig{SSHUser: "root"}})
	if _, _, err := resolveDecommission(plan, inst); err == nil || !strings.Contains(err.Error(), "set role") {
		t.Fatalf("expected a role error, got %v", err)
	}
}

// An earlier apply may have removed such a node: its entry had a connection of its own, which the
// installed list does not remember. The error must not send the user into a second uninstall.
func TestUnknownDecommissionMayBeRemovedAlready(t *testing.T) {
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{
		Host: "10.0.0.9", Hostname: "old", Connection: config.ConnectionConfig{SSHUser: "root"}})
	_, _, err := resolveDecommission(plan, installedWith(nil))
	if err == nil || !strings.Contains(err.Error(), "if an earlier apply removed it, remove the entry") {
		t.Fatalf("got %v", err)
	}
}

// Without a host the address of the SSH connection is ":22", which is the machine of the operator.
func TestUnknownDecommissionNeedsHost(t *testing.T) {
	ssh := config.ConnectionConfig{SSHUser: "root"}
	bastion := "gate"
	for name, tt := range map[string]struct {
		d    config.DecommissionNode
		want string
	}{
		"direct":          {config.DecommissionNode{Connection: ssh}, "host is required"},
		"through bastion": {config.DecommissionNode{Connection: config.ConnectionConfig{SSHUser: "root", Bastion: &bastion}}, "host is required"},
		"with a host":     {config.DecommissionNode{Host: "10.0.0.9", Connection: ssh}, ""},
		"on this machine": {config.DecommissionNode{Connection: config.ConnectionConfig{Mode: "local"}}, ""},
		"gone":            {config.DecommissionNode{Connection: ssh, Unreachable: true}, ""},
	} {
		tt.d.Hostname, tt.d.Role = "old", config.RoleClient
		plan := planWith([]string{"s1"}, nil, tt.d)
		plan.Inventory.Bastions = []config.BastionConfig{{Name: bastion, Host: "192.0.2.1", SSHUser: "root", SSHPassword: "x"}}
		_, _, err := resolveDecommission(plan, installedWith(nil))
		if tt.want == "" && err != nil && strings.Contains(err.Error(), "host is required") ||
			tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
			t.Errorf("%s: got %v, want %q", name, err, tt.want)
		}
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
// servers are the Raft peers by node name (the voters); the cluster has a
// leader while a majority of them runs, and a peer removal through the
// leader needs one and commits only while a majority of the voters that
// remain runs (Raft counts a configuration change by the new configuration).
// The nodes named in unreachable cannot be connected to and do not run; on
// those in failUninstall the removal of the files fails; those in slowStart
// do not come back from a restart in time. A server whose norca.hcl had
// leave_on_interrupt when it was restarted leaves Raft when it is stopped, as
// Norca's Server.Leave does, when the removal can commit.
type fakeAPI struct {
	mu            sync.Mutex
	events        []string
	servers       []string
	unreachable   map[string]bool
	failUninstall map[string]bool
	down          map[string]bool // servers whose agent was stopped
	leaveOnInt    map[string]bool
	noHCL         map[string]bool   // nodes without a norca.hcl
	noNorca       map[string]bool   // nodes that have nothing of Norca but its data
	processes     map[string]string // the command lines of the norca processes of a node
	hcl           map[string]string // the norca.hcl of a node, when not the default
	slowStart     map[string]bool
	clientNode    string // the name of the client node n2; "" is w2
	// staleNode lists before n2 a node n1 of the same name that is down:
	// an earlier registration of the node.
	staleNode bool
	// twin is staleNode with n1 up: another node of the same name.
	twin bool
	// machine are more files on each machine that leaves.
	machine map[string]string
	// uuids gives the nodes the IDs that Norca makes.
	uuids bool
	// gone: the servers have no node n2 any more. n2Down: it is down.
	gone, n2Down bool
	// newServer is another server of this name, with an ID of its own.
	newServer string
	// stuckPeers: the removal of a Raft peer has no effect.
	stuckPeers bool
	// ends: what the run does to the machine and to the client node lasts for the next run.
	ends bool
	// address1 and address2 are the addresses of the nodes n1 and n2; "" is 10.9.0.2 for n2.
	address1, address2 string
	// notInSerf are servers Serf no longer lists: the Raft configuration
	// names them "(unknown)", with their RPC address.
	notInSerf map[string]bool
	// raftAddress is the RPC address of a server Serf lists, by its
	// name, for the Raft configuration; else addr-<name>.
	raftAddress map[string]string
}

// quorum reports whether a majority of the Raft voters runs (under mu).
func (a *fakeAPI) quorum() bool {
	up := 0
	for _, s := range a.servers {
		if !a.down[s] && !a.unreachable[s] {
			up++
		}
	}
	return up*2 > len(a.servers)
}

// commits reports whether the removal of server name from the Raft
// configuration commits: the cluster has a leader, and a majority of the
// voters that remain runs (under mu).
func (a *fakeAPI) commits(name string) bool {
	up, rest := 0, 0
	for _, s := range a.servers {
		if s == name {
			continue
		}
		rest++
		if !a.down[s] && !a.unreachable[s] {
			up++
		}
	}
	return a.quorum() && up*2 > rest
}

// fakeHCL is the norca.hcl of a node that is decommissioned.
const fakeHCL = "/etc/norca.d/norca.hcl"

// node is the connection to a node that is decommissioned.
func (a *fakeAPI) node(name string) *connector.FakeConnector {
	f := probed(debianProbe)
	f.Files["/var/lib/norca/a.db"] = nil
	f.Dirs = map[string]os.FileMode{"/var/lib/norca": 0o755}
	if !a.noNorca[name] {
		f.Files["/usr/local/bin/norca"] = nil
		if !a.noHCL[name] {
			f.Files[fakeHCL] = []byte(cmp.Or(a.hcl[name], "server {\n  enabled = true\n}\n"))
		}
	}
	for path, text := range a.machine {
		f.Files[path] = []byte(text)
	}
	ok := func(body string) (string, error, bool) { return "< HTTP/1.1 200 OK\n" + body, nil, true }
	f.Handler = func(cmd string) (string, error, bool) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.down == nil {
			a.down, a.leaveOnInt = map[string]bool{}, map[string]bool{}
		}
		if strings.Contains(cmd, "rm -f "+service.UnitPath) {
			delete(f.Files, service.UnitPath)
		}
		switch {
		case strings.HasPrefix(cmd, "for norca_proc in /proc/"):
			if a.processes[name] == "no answer" {
				return "", nil, true
			}
			return a.processes[name] + "norca-end\n", nil, true
		case strings.Contains(cmd, "systemctl restart norca"):
			a.events = append(a.events, "restart "+name)
			a.down[name] = a.slowStart[name]
			a.leaveOnInt[name] = hasLeaveOnInterrupt(f.Files[fakeHCL])
			return "", nil, true
		case strings.HasPrefix(cmd, "systemctl stop norca") || strings.Contains(cmd, "systemctl disable --now norca"):
			if !a.down[name] {
				a.events = append(a.events, "stop "+name)
				if a.leaveOnInt[name] && slices.Contains(a.servers, name) && a.commits(name) {
					a.servers = slices.DeleteFunc(a.servers, func(s string) bool { return s == name })
					a.events = append(a.events, "left "+name)
				}
				a.down[name] = true
				a.n2Down = a.n2Down || a.ends
			}
			if strings.HasPrefix(cmd, "systemctl stop norca") {
				return "", nil, true
			}
		case strings.Contains(cmd, "/v1/agent/health"):
			if a.down[name] {
				return "< HTTP/1.1 500 Internal Server Error\n{\"server\":{\"ok\":false}}", nil, true
			}
			return ok(`{"server":{"ok":true}}`)
		case strings.Contains(cmd, "/v1/status/leader"):
			if !a.quorum() {
				return ok(`""`)
			}
			return ok(`"addr-s1"`)
		case strings.Contains(cmd, "/v1/status/peers"):
			return ok(`["addr-s1"]`)
		}
		if strings.Contains(cmd, "rm -f '/usr/local/bin/norca'") {
			a.events = append(a.events, "uninstall "+name)
			if a.failUninstall[name] {
				return "rm: cannot remove: Read-only file system", errors.New("exit status 1"), true
			}
			if a.ends {
				a.noNorca[name] = true
				if strings.Contains(cmd, "delete_dir '' '/var/lib/norca' ''") {
					a.machine = nil
				}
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
		case strings.Contains(cmd, "'/v1/nodes?filter=") || strings.Contains(cmd, "'/v1/nodes'"):
			name := cmp.Or(a.clientNode, "w2")
			if strings.Contains(cmd, "filter=") && !strings.Contains(cmd, url.Values{"filter": {fmt.Sprintf("Name == %q", name)}}.Encode()+"'") {
				return ok("[]")
			}
			status1, status2 := "down", "ready"
			if a.twin {
				status1 = "ready"
			}
			if a.n2Down {
				status2 = "down"
			}
			var nodes []string
			if a.twin || a.staleNode {
				nodes = append(nodes, fmt.Sprintf(`{"ID":"n1","Name":%q,"Status":%q,"Address":%q}`, name, status1, a.address1))
			}
			if !a.gone {
				nodes = append(nodes, fmt.Sprintf(`{"ID":"n2","Name":%q,"Status":%q,"Address":%q}`, name, status2, cmp.Or(a.address2, "10.9.0.2")))
			}
			return ok("[" + strings.Join(nodes, ",") + "]")
		case strings.Contains(cmd, "/v1/node/n1/purge"):
			a.events = append(a.events, "purge n1")
			return ok(`{}`)
		case strings.Contains(cmd, "/v1/node/n1"):
			a.events = append(a.events, "n1: "+cmd)
			return ok(`{}`)
		case strings.Contains(cmd, "/v1/node/n2/drain"):
			a.events = append(a.events, "drain")
			return ok(`{}`)
		case strings.Contains(cmd, "'/v1/node/n2'"):
			a.events = append(a.events, "drain-status")
			if a.gone {
				return "< HTTP/1.1 404 Not Found\nnode not found", errors.New("exit status 1"), true
			}
			status := "ready"
			if a.n2Down {
				status = "down"
			}
			return ok(fmt.Sprintf(`{"ID":"n2","Name":%q,"Status":%q,"DrainStrategy":null}`, cmp.Or(a.clientNode, "w2"), status))
		case strings.Contains(cmd, "/v1/client/gc"):
			a.events = append(a.events, "gc")
			return ok(`{}`)
		case strings.Contains(cmd, "/v1/node/n2/purge"):
			a.events = append(a.events, "purge")
			a.gone = a.gone || a.ends
			return ok(`{}`)
		case strings.Contains(cmd, "/v1/operator/raft/configuration"):
			var servers []string
			for _, s := range a.servers {
				if a.notInSerf[s] {
					servers = append(servers, fmt.Sprintf(`{"ID":"id-%s","Node":"(unknown)","Address":"10.9.0.%s:4647"}`, s, s[len(s)-1:]))
					continue
				}
				addr := "addr-" + s
				if a.raftAddress[s] != "" {
					addr = a.raftAddress[s]
				}
				servers = append(servers, fmt.Sprintf(`{"ID":"id-%s","Node":"%s.global","Address":"%s"}`, s, s, addr))
			}
			if a.newServer != "" {
				servers = append(servers, fmt.Sprintf(`{"ID":"id-new","Node":"%s.global","Address":"addr-new"}`, a.newServer))
			}
			return ok(`{"Servers":[` + strings.Join(servers, ",") + `]}`)
		case strings.Contains(cmd, "/v1/operator/autopilot/health"):
			if !a.quorum() {
				return "< HTTP/1.1 500 Internal Server Error\nNo cluster leader", nil, true
			}
			var servers []string
			status := "200 OK"
			for _, s := range a.servers {
				healthy := !a.down[s] && !a.unreachable[s]
				if !healthy {
					status = "429 Too Many Requests"
				}
				servers = append(servers, fmt.Sprintf(`{"ID":"id-%s","Name":"%s.global","Healthy":%t,"Voter":true}`, s, s, healthy))
			}
			return "< HTTP/1.1 " + status + "\n{\"Servers\":[" + strings.Join(servers, ",") + "]}", nil, true
		case strings.Contains(cmd, "/v1/operator/raft/peer"):
			_, id, _ := strings.Cut(cmd, "id=id-")
			id, _, _ = strings.Cut(id, "'")
			if !a.commits(id) {
				return "< HTTP/1.1 500 Internal Server Error\nNo cluster leader", nil, true
			}
			a.events = append(a.events, "remove-peer "+id)
			a.servers = slices.DeleteFunc(a.servers, func(s string) bool { return s == id && !a.stuckPeers })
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
	if a.uuids {
		next := f.Handler
		f.Handler = func(cmd string) (string, error, bool) {
			for short, id := range nodeUUIDs {
				cmd = strings.ReplaceAll(cmd, id, short)
			}
			out, err, done := next(cmd)
			for short, id := range nodeUUIDs {
				out = strings.ReplaceAll(out, `"ID":"`+short+`"`, `"ID":"`+id+`"`)
			}
			return out, err, done
		}
	}
	return f
}

// nodeUUIDs are the IDs of the nodes with fakeAPI.uuids.
var nodeUUIDs = map[string]string{"n1": "11111111-1111-1111-1111-111111111111", "n2": "22222222-2222-2222-2222-222222222222", "id-s4": "44444444-4444-4444-4444-444444444444",
	"id-new": "99999999-9999-9999-9999-999999999999"}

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
	if r.decom, r.unlisted, err = resolveDecommission(plan, inst); err != nil {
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
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "w2", PurgeData: true})
	api := &fakeAPI{}
	r, first, nodes := decomRunner(t, plan, inst, api)

	if err := r.decommission(first, ""); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(api.events, ", ")
	if got != "connect w2, drain, drain-status, gc, stop w2, uninstall w2, purge" {
		t.Fatalf("events: %s", got)
	}
	script := strings.Join(nodes["w2"].Commands, "\n")
	for _, want := range []string{"systemctl disable --now norca", "xargs docker rm -f", "rm -f '/usr/local/bin/norca'", "delete_dir '' '/var/lib/norca' ''"} {
		if !strings.Contains(script, want) {
			t.Errorf("uninstall script lacks %q:\n%s", want, script)
		}
	}
	if inst.Nodes["w2"] != nil {
		t.Fatal("the decommissioned node is still in the installed list")
	}
}

// A node registered twice under its name (an earlier registration, down)
// drains the one that runs, and both are purged: /v1/nodes is ordered by
// ID, and the first of the name was taken (doc/errors.md 1.13).
func TestDecommissionClientRegisteredTwice(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "w2"})
	api := &fakeAPI{staleNode: true}
	r, first, _ := decomRunner(t, plan, inst, api)

	if err := r.decommission(first, ""); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(api.events, ", ")
	if got != "connect w2, drain, drain-status, gc, stop w2, uninstall w2, purge, purge n1" {
		t.Fatalf("events: %s", got)
	}
}

// Nothing of the agent outlives the uninstall: the unit has KillMode=process,
// so what its stop leaves in the cgroup of the unit (executors, logmon,
// docker_logger) is killed before the unit goes, and after the containers
// what still runs in the cgroups of the tasks.
func TestUninstallKillsWhatTheAgentLeaves(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "w2"})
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

// A leaving server leaves Raft while it runs: it is restarted with
// leave_on_interrupt, stopped with SIGINT (Norca's graceful leave), and
// uninstalled only after the Raft configuration no longer lists it. From 2
// servers to 1 the remaining one keeps a quorum throughout; stopping the
// server first would leave it alone in a configuration of two.
func TestDecommissionServerLeavesRaftBeforeTheUninstall(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "s3": "master"})
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "s3"})
	api := &fakeAPI{servers: []string{"s1", "s3"}}
	r, first, nodes := decomRunner(t, plan, inst, api)

	if err := r.decommission(first, ""); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(api.events, ", ")
	if got != "connect s3, restart s3, stop s3, left s3, uninstall s3, force-leave" {
		t.Fatalf("events: %s", got)
	}
	if got := strings.Join(api.servers, ","); got != "s1" {
		t.Fatalf("raft peers: %s", got)
	}
	if !strings.Contains(string(nodes["s3"].Files[fakeHCL]), "\nleave_on_interrupt = true\n") {
		t.Fatalf("norca.hcl of the leaving server:\n%s", nodes["s3"].Files[fakeHCL])
	}
	if strings.Contains(strings.Join(nodes["s3"].Commands, "\n"), "delete_dir '' '/var/lib/norca' ''") {
		t.Fatal("data removed without purge_data")
	}
}

// A norca.hcl that already sets leave_on_interrupt at the top level, however
// it is spaced, does not get it a second time: a duplicate attribute would
// stop the agent from starting.
func TestDecommissionWritesLeaveOnInterruptOnce(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "s3": "master"})
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "s3"})
	hcl := "server {\n  enabled = true\n}\n\nleave_on_interrupt  =  true\n"
	api := &fakeAPI{servers: []string{"s1", "s3"}, hcl: map[string]string{"s3": hcl}}
	r, first, nodes := decomRunner(t, plan, inst, api)

	if err := r.decommission(first, ""); err != nil {
		t.Fatal(err)
	}
	if got := string(nodes["s3"].Files[fakeHCL]); got != hcl {
		t.Fatalf("norca.hcl of the leaving server changed:\n%s", got)
	}
	if got := strings.Join(api.events, ", "); !strings.Contains(got, "stop s3, left s3") {
		t.Fatalf("events: %s", got)
	}
}

// A server that runs a client too (client_settings) is drained like a
// client before it leaves Raft, and purged after the uninstall: its
// allocations move away, and it does not stay listed as a down node
// (doc/errors.md 1.4).
func TestDecommissionServerWithAClientDrainsAndPurges(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "s3": "master"})
	inst.Nodes["s3"].Node.ClientSettings = &config.ClientSettings{}
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "s3"})
	api := &fakeAPI{servers: []string{"s1", "s3"}, clientNode: "s3"}
	r, first, _ := decomRunner(t, plan, inst, api)

	if err := r.decommission(first, ""); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(api.events, ", ")
	if got != "connect s3, drain, drain-status, gc, restart s3, stop s3, left s3, uninstall s3, purge, force-leave" {
		t.Fatalf("events: %s", got)
	}
}

// A server that cannot leave by itself (here its norca.hcl is gone) is
// stopped and then removed through the leader, while the others hold the
// quorum.
func TestDecommissionServerWithoutAGracefulLeave(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "s2": "master", "s3": "master"})
	plan := planWith([]string{"s1", "s2"}, nil, config.DecommissionNode{Hostname: "s3"})
	api := &fakeAPI{servers: []string{"s1", "s2", "s3"}, noHCL: map[string]bool{"s3": true}}
	r, first, _ := decomRunner(t, plan, inst, api)

	if err := r.decommission(first, ""); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(api.events, ", ")
	if got != "connect s3, stop s3, remove-peer s3, uninstall s3, force-leave" {
		t.Fatalf("events: %s", got)
	}
}

// From 3 servers to 1: each leaves in turn while the others hold the quorum.
func TestDecommissionThreeServersToOne(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "s2": "master", "s3": "master"})
	plan := planWith([]string{"s1"}, nil,
		config.DecommissionNode{Hostname: "s2"},
		config.DecommissionNode{Hostname: "s3"})
	api := &fakeAPI{servers: []string{"s1", "s2", "s3"}}
	r, first, _ := decomRunner(t, plan, inst, api)

	if err := r.decommission(first, ""); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(api.servers, ","); got != "s1" {
		t.Fatalf("raft peers: %s (events %v)", got, api.events)
	}
	for _, name := range []string{"s2", "s3"} {
		if inst.Nodes[name] != nil {
			t.Errorf("%s is still in the installed list", name)
		}
	}
}

// Several servers leave in one apply: after each removal the apply waits
// for that removal, not for the final peer count of the plan.
func TestDecommissionTwoServersInOneApply(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "s2": "master", "s3": "master", "s4": "master", "s5": "master"})
	plan := planWith([]string{"s1", "s2", "s3"}, nil,
		config.DecommissionNode{Hostname: "s5"},
		config.DecommissionNode{Hostname: "s4"})
	api := &fakeAPI{servers: []string{"s1", "s2", "s3", "s4", "s5"}}
	r, first, _ := decomRunner(t, plan, inst, api)

	if err := r.decommission(first, ""); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(api.servers, ","); got != "s1,s2,s3" {
		t.Fatalf("raft peers after the apply: %s", got)
	}
	for _, name := range []string{"s4", "s5"} {
		if inst.Nodes[name] != nil {
			t.Errorf("%s is still in the installed list", name)
		}
	}
}

// From 3 servers to 2 while one of the remaining servers is down: restarting
// the leaving server would leave the cluster without a quorum, and its leave
// could not commit (the remaining configuration has one of two voters up).
// The leaving server is not touched, and the error names the server that is
// down (review of fix/review-2026-12-01, item A3).
func TestDecommissionServerKeepsTheQuorumOfTheRemainingServers(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "s2": "master", "s3": "master"})
	plan := planWith([]string{"s1", "s2"}, nil, config.DecommissionNode{Hostname: "s3"})
	api := &fakeAPI{servers: []string{"s1", "s2", "s3"}, down: map[string]bool{"s2": true}, leaveOnInt: map[string]bool{}}
	r, first, nodes := decomRunner(t, plan, inst, api)

	err := r.decommission(first, "")
	if err == nil || !strings.Contains(err.Error(), "quorum") || !strings.Contains(err.Error(), "s2.global") {
		t.Fatalf("err = %v, want a refusal that names the quorum and s2", err)
	}
	if got := strings.Join(api.events, ", "); got != "connect s3" {
		t.Fatalf("the leaving server was touched: %s", got)
	}
	if strings.Contains(string(nodes["s3"].Files[fakeHCL]), "leave_on_interrupt") {
		t.Fatal("the norca.hcl of the leaving server was changed")
	}
	if got := strings.Join(api.servers, ","); got != "s1,s2,s3" {
		t.Fatalf("raft peers: %s", got)
	}
	if inst.Nodes["s3"] == nil {
		t.Fatal("the server was forgotten")
	}
}

// From 2 servers to 1, the leaving server does not come back from its
// restart within upgrade.health_timeout: stopping it for good would leave the
// remaining server alone in a configuration of two, without a quorum. It is
// not stopped, and the error says to bring it back (review of
// fix/review-2026-12-01, item A3).
func TestDecommissionServerIsNotStoppedWithoutAQuorumLeft(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "s3": "master"})
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "s3"})
	api := &fakeAPI{servers: []string{"s1", "s3"}, slowStart: map[string]bool{"s3": true}}
	r, first, nodes := decomRunner(t, plan, inst, api)

	err := r.decommission(first, "")
	if err == nil || !strings.Contains(err.Error(), "quorum") || !strings.Contains(err.Error(), "start") {
		t.Fatalf("err = %v, want the stop refused with the quorum named", err)
	}
	for _, cmd := range nodes["s3"].Commands {
		if strings.Contains(cmd, "systemctl stop norca") || strings.Contains(cmd, "disable --now norca") {
			t.Fatalf("the leaving server was stopped: %v", nodes["s3"].Commands)
		}
	}
	if inst.Nodes["s3"] == nil {
		t.Fatal("the server was forgotten")
	}
}

// The rules of a server's leave: it may restart and leave when that keeps the
// quorum, or when every other voter is healthy (only 2 -> 1 then has no
// leader while it restarts); it may be stopped without leaving only while the
// healthy others are a majority of the whole configuration.
func TestLeaveQuorumRules(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		q                      leaveQuorum
		leave, stopKeepsQuorum bool
	}{
		{"2 to 1", leaveQuorum{voter: true, others: 1, healthy: 1}, true, false},
		{"2 to 1, the other one down", leaveQuorum{voter: true, others: 1}, false, false},
		{"3 to 2", leaveQuorum{voter: true, others: 2, healthy: 2}, true, true},
		{"3 to 2, one down", leaveQuorum{voter: true, others: 2, healthy: 1}, false, false},
		{"4 to 3, one down: the restart would lose the quorum", leaveQuorum{voter: true, others: 3, healthy: 2}, false, false},
		{"5 to 4, one down", leaveQuorum{voter: true, others: 4, healthy: 3}, true, true},
		{"the last server", leaveQuorum{voter: true}, false, false},
		{"a server without a vote", leaveQuorum{others: 1}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.q.leaveAllowed(); got != tc.leave {
				t.Errorf("leaveAllowed = %t, want %t", got, tc.leave)
			}
			if got := tc.q.stopKeepsQuorum(); got != tc.stopKeepsQuorum {
				t.Errorf("stopKeepsQuorum = %t, want %t", got, tc.stopKeepsQuorum)
			}
		})
	}
}

// A failed uninstall is no removal: the apply fails, the client is not
// purged and stays in the installed list, so the next apply tries again.
func TestFailedUninstallKeepsTheNode(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "w2"})
	api := &fakeAPI{failUninstall: map[string]bool{"w2": true}}
	r, first, _ := decomRunner(t, plan, inst, api)

	err := r.decommission(first, "")
	if err == nil || !strings.Contains(err.Error(), "uninstall") {
		t.Fatalf("err = %v, want the failed uninstall", err)
	}
	if slices.Contains(api.events, "purge") {
		t.Fatalf("purged after a failed uninstall: %v", api.events)
	}
	if inst.Nodes["w2"] == nil {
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
			plan := planWith(masters, nil, config.DecommissionNode{Hostname: leaving})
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
			if inst.Nodes[leaving] == nil {
				t.Fatal("the node was forgotten")
			}
		})
	}
}

// A server gone for good that Serf no longer lists is named "(unknown)"
// in the Raft configuration: it is found by its RPC address and removed
// (doc/errors.md 1.13).
func TestUnreachableServerNotInSerfLeavesRaft(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "s2": "master", "s3": "master"})
	plan := planWith([]string{"s1", "s2"}, nil, config.DecommissionNode{Hostname: "s3", Unreachable: true})
	api := &fakeAPI{servers: []string{"s1", "s2", "s3"}, unreachable: map[string]bool{"s3": true}, notInSerf: map[string]bool{"s3": true}}
	r, first, _ := decomRunner(t, plan, inst, api)

	if err := r.decommission(first, ""); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(api.servers, ","); got != "s1,s2" {
		t.Fatalf("raft peers %s, events %s", got, strings.Join(api.events, ", "))
	}
}

// A live server that took the address of the decommissioned one (its
// replacement on the same machine) is another server: its Raft entry is
// kept. Only an entry Serf no longer names is found by the address.
func TestDecommissionKeepsTheServerAtTheSameAddress(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "s2": "master", "s3": "master", "s4": "master"})
	plan := planWith([]string{"s1", "s2", "s4"}, nil, config.DecommissionNode{Hostname: "s3", Unreachable: true})
	api := &fakeAPI{servers: []string{"s1", "s2", "s3", "s4"}, unreachable: map[string]bool{"s3": true},
		raftAddress: map[string]string{"s4": "10.9.0.3:4647"}}
	r, first, _ := decomRunner(t, plan, inst, api)

	if err := r.decommission(first, ""); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(api.servers, ","); got != "s1,s2,s4" {
		t.Fatalf("raft peers %s, events %s", got, strings.Join(api.events, ", "))
	}
}

// unreachable: true: a machine that is gone for good is taken out of the
// cluster without a connection, and forgotten.
func TestUnreachableKeySkipsTheUninstall(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "s2": "master", "s3": "master", "w2": "client"})
	plan := planWith([]string{"s1", "s2"}, nil,
		config.DecommissionNode{Hostname: "w2", Unreachable: true},
		config.DecommissionNode{Hostname: "s3", Unreachable: true})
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
		if inst.Nodes[name] != nil {
			t.Errorf("%s is still in the installed list", name)
		}
	}
}

func TestDecommissionNeedsTokenWithACLs(t *testing.T) {
	inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "w2"})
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
	for purge, more := range map[bool]string{false: "", true: ", " + connector.PSQuote(paths.DataDir) + ", " + connector.PSQuote(paths.LogDir) + ", " + connector.PSQuote(paths.AppsDir)} {
		if got := windowsUninstallScript(paths, purge); !strings.Contains(got, `, 'C:\ProgramData\norca-deployer'`+more+`) + @(@(Get-Item `) {
			t.Errorf("purge %t: %s", purge, got)
		}
	}
}
