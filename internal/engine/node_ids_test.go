// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const (
	clientID   = "/var/lib/norca/client/client-id"
	serverID   = "/var/lib/norca/server/node-id"
	namelessBy = "take it out by hand: find its ID with norca node status, remove it with norca operator api -X POST /v1/node/<ID>/purge " +
		"(a server with norca operator raft remove-peer), and delete 10.9.0.2 from nodes-global.json in the state directory"
	elsewhereOr = "\n  If its data directory is at another place, set path_overrides on its inventory.decommission entry. If the node is gone for good, " + namelessBy
	cannotTellW = "cannot tell whether the machine 10.9.0.2 is the node w2 of the cluster, as the node was installed without a hostname: "
)

// tellIDs lets the machines answer the question for the IDs from their files, and counts it.
func tellIDs(c *readCluster) map[string]int {
	var mu sync.Mutex
	asked := map[string]int{}
	for host, h := range c.hosts {
		answerFirst(h, func(cmd string) (string, error, bool) {
			if !strings.Contains(cmd, "node-id") {
				return "", nil, false
			}
			mu.Lock()
			asked[host]++
			mu.Unlock()
			client, _ := h.file(clientID)
			server, _ := h.file(serverID)
			return "client " + string(client) + "\nserver " + string(server) + "\n", nil, true
		})
	}
	return asked
}

func listedIDs(t *testing.T, c *readCluster) map[string][2]string {
	t.Helper()
	res := map[string][2]string{}
	c.changeList(t, func(nodes map[string]*state.InstalledNode) {
		for key, e := range nodes {
			res[key] = [2]string{e.ClientID, e.ServerID}
		}
	})
	return res
}

// uuid is an ID as Norca makes it.
func uuid(n int) string { return fmt.Sprintf("%08d-0000-4000-8000-000000000000", n) }

// An apply keeps the IDs of each node whose agent runs, with one question for each. One that it
// cannot read stays as it was, and a run for some nodes leaves the others alone.
func TestApply_KeepsTheIDsOfTheNodes(t *testing.T) {
	c, f := newThreeServers(t, strings.Replace(threeServersPlan, "{host: 10.0.0.5, hostname: c2}", "{host: 10.0.0.5}", 1))
	f.applies = true
	asked := tellIDs(c)
	files := func(host, client, server string) {
		c.hosts[host].files[clientID], c.hosts[host].files[serverID] = []byte(client), []byte(server)
	}
	same := func(when string, want map[string][2]string) {
		t.Helper()
		if got := listedIDs(t, c); !maps.Equal(got, want) {
			t.Errorf("%s: the list has %q\nwant %q", when, got, want)
		}
	}
	files("10.0.0.1", "", uuid(1))
	files("10.0.0.2", "", uuid(2))
	files("10.0.0.3", strings.ToUpper("abcdef00-0000-4000-8000-000000000003"), uuid(3)+"\n")
	files("10.0.0.4", uuid(4), "")
	files("10.0.0.5", uuid(5), "")
	c.apply(t)
	want := map[string][2]string{"s1": {"", uuid(1)}, "s2": {"", uuid(2)}, "s3": {"abcdef00-0000-4000-8000-000000000003", uuid(3)},
		"c1": {uuid(4), ""}, "10.0.0.5": {uuid(5), ""}}
	same("the first apply", want)
	for host := range c.hosts {
		if asked[host] != 1 {
			t.Errorf("%s was asked %d times", host, asked[host])
		}
	}

	// The agents run unchanged. One has a new ID, one has none, and one says something else.
	files("10.0.0.1", "", "")
	files("10.0.0.4", uuid(14), "")
	files("10.0.0.5", uuid(15)+"/purge", "")
	c.apply(t)
	want["c1"] = [2]string{uuid(14), ""}
	same("the second apply", want)

	// A question that fails.
	answerFirst(c.hosts["10.0.0.4"], func(cmd string) (string, error, bool) {
		return "", errors.New("exit status 1"), strings.Contains(cmd, "node-id")
	})
	files("10.0.0.5", uuid(25), "")
	if run := c.limitedApply(t, nil, "c1"); run.err != nil {
		t.Fatal(run.err)
	}
	same("a run for c1", want)

	// A plan reads nothing for the list.
	before := maps.Clone(asked)
	if _, err := c.runner().Preview(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	same("a plan", want)
	if !maps.Equal(asked, before) {
		t.Errorf("a plan asked for the IDs: %v", asked)
	}
}

// The question in the shells of the nodes. A file that is not there is no error.
func TestAskIDs_InTheShell(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "client"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "client", "client-id"), []byte(uuid(1)), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := shelltest.Run(t, shell, "", askIDs(&storage.ResolvedPaths{Platform: "linux", DataDir: shelltest.Path(dir)}))
		if want := "client " + uuid(1) + "\nserver \n"; err != nil || out != want {
			t.Errorf("%v, got %q, want %q", err, out, want)
		}
	})
}

func TestSettle_Windows(t *testing.T) {
	conn := connector.NewFakeConnector()
	conn.Responses[`'client ' + (Get-Content -Raw -ErrorAction SilentlyContinue -LiteralPath 'D:\norca\client\client-id'); 'server ' + (Get-Content -Raw -ErrorAction SilentlyContinue -LiteralPath 'D:\norca\server\node-id')`] = "client " + uuid(1) + "\r\nserver " + uuid(2) + "\r\n\r\n"
	tg := &target{conn: conn, paths: &storage.ResolvedPaths{Platform: "windows", DataDir: `D:\norca`}}
	(&Runner{}).settle(tg)
	if !tg.settled || tg.clientID != uuid(1) || tg.serverID != uuid(2) {
		t.Errorf("got %t, %q, %q", tg.settled, tg.clientID, tg.serverID)
	}

	// The agent runs all the same.
	conn = connector.NewFakeConnector()
	conn.Failures["Get-Content"] = errors.New("exit status 1")
	tg = &target{conn: conn, paths: tg.paths}
	(&Runner{}).settle(tg)
	if !tg.settled || tg.clientID != "" || tg.serverID != "" {
		t.Errorf("no answer: got %t, %q, %q", tg.settled, tg.clientID, tg.serverID)
	}
}

// namelessNode is a list with the server s1 and a node that was installed without a hostname.
func namelessNode(role string) *state.Installed {
	inst := installedWith(map[string]string{"s1": "master", "x2": role})
	inst.Region = "global"
	inst.Rename("x2", "10.9.0.2")
	inst.Nodes["10.9.0.2"].Node.Hostname = ""
	return inst
}

// hasToken says whether a private file of a call has the token.
func hasToken(f *connector.FakeConnector, token string) bool {
	for path, text := range f.Files {
		if strings.HasPrefix(path, cliStateDir+"/cli-") && strings.Contains(string(text), token) {
			return true
		}
	}
	return false
}

// The cluster has a node without a hostname by the name of its machine. The ID in the data directory
// of the agent says which node that is. It leaves by this ID, so another node with the name stays.
func TestDecommission_NodeWithoutHostname(t *testing.T) {
	login := config.ConnectionConfig{Mode: "ssh", SSHUser: "admin"}
	const leaves = "connect w2, drain-status, drain, drain-status, gc, stop w2, uninstall w2, purge"
	n2, s4 := nodeUUIDs["n2"], nodeUUIDs["id-s4"]
	client := map[string]string{clientID: n2}
	server := map[string]string{serverID: s4 + "\n"}
	both := map[string]string{serverID: s4, clientID: n2}
	raft := func() []string { return []string{"s1", "s3", "s4"} }
	entry := func(hostname string) config.DecommissionNode {
		return config.DecommissionNode{Host: "10.9.0.2", Hostname: hostname}
	}
	for name, tt := range map[string]struct {
		entry   config.DecommissionNode
		role    string
		api     *fakeAPI
		both    bool // the list has a client on the server
		events  string
		err     string
		printed string
		silent  string
	}{
		"a client":              {entry: entry("w2"), role: "client", api: &fakeAPI{machine: client}, events: leaves},
		"a client, with spaces": {entry: entry("w2"), role: "client", api: &fakeAPI{machine: map[string]string{clientID: " " + n2 + "\n"}}, events: leaves},
		"with a login": {entry: config.DecommissionNode{Host: "10.9.0.2", Hostname: "w2", Connection: login}, role: "client",
			api: &fakeAPI{machine: client}, events: leaves},
		"two nodes of the name": {entry: entry("w2"), role: "client", api: &fakeAPI{twin: true, address1: "10.9.0.2", machine: client}, events: leaves, silent: "with the address",
			printed: "The cluster has other nodes with the name w2 too: only the one of this machine leaves\n"},
		"an earlier registration": {entry: entry("w2"), role: "client", api: &fakeAPI{staleNode: true, address1: "10.9.0.2", machine: client}, events: leaves,
			printed: "[WARN] The cluster has another node with the address 10.9.0.2, w2 (" + nodeUUIDs["n1"] + "), which is down and stays. If it is an earlier registration of this machine, " +
				"remove it with norca operator api -X POST /v1/node/" + nodeUUIDs["n1"] + "/purge\n"},
		"another node of the name that is down": {entry: entry("w2"), role: "client", api: &fakeAPI{staleNode: true, address1: "10.9.0.7", machine: client}, events: leaves,
			printed: "The cluster has other nodes with the name w2 too", silent: "with the address"},
		"an earlier registration at the address in the cluster": {entry: entry("w2"), role: "client",
			api: &fakeAPI{staleNode: true, address1: "172.16.0.2", address2: "172.16.0.2", machine: client}, events: leaves,
			printed: "The cluster has another node with the address 172.16.0.2, w2 ("},
		"a server, and a client of the name": {entry: entry("s4"), role: "master", api: &fakeAPI{servers: raft(), twin: true, clientNode: "s4", machine: server},
			events: "connect s4, restart s4, stop s4, left s4, uninstall s4, force-leave", silent: "other nodes with the name"},
		"a client that is down": {entry: entry("w2"), role: "client", api: &fakeAPI{n2Down: true, machine: client},
			events: "connect w2, drain-status, stop w2, uninstall w2, purge"},
		"a server": {entry: entry("s4"), role: "master", api: &fakeAPI{servers: raft(), machine: server},
			events: "connect s4, restart s4, stop s4, left s4, uninstall s4, force-leave"},
		"a server with a client": {entry: entry("s4"), role: "master", both: true, api: &fakeAPI{servers: raft(), twin: true, clientNode: "s4", machine: both},
			events: "connect s4, drain-status, drain, drain-status, gc, restart s4, stop s4, left s4, uninstall s4, purge, force-leave", printed: "The cluster has other nodes with the name s4 too"},
		"a server without the ID of its client": {entry: entry("s4"), role: "master", both: true, api: &fakeAPI{servers: raft(), clientNode: "s4", machine: server},
			events: "connect s4", err: clientID + ", which has its ID, does not exist (nothing was changed for it)"},
		"a server whose client is gone": {entry: entry("s4"), role: "master", both: true, api: &fakeAPI{servers: raft(), gone: true, clientNode: "s4", machine: both},
			events: "connect s4, drain-status, restart s4, stop s4, left s4, uninstall s4, force-leave"},
		"a client whose server is gone, and another server of the name": {entry: entry("s4"), role: "master", both: true,
			api:    &fakeAPI{servers: raft(), clientNode: "s4", machine: map[string]string{serverID: nodeUUIDs["n1"], clientID: n2}},
			events: "connect s4, drain-status, drain, drain-status, gc, stop s4, uninstall s4, purge", printed: "s4 is not a Raft peer\n"},
		"another name": {entry: entry("w3"), role: "client", api: &fakeAPI{machine: client}, events: "connect w3, drain-status",
			err: "decommission w3 (10.9.0.2): the machine 10.9.0.2 is the node w2 of the cluster, and the entry has the hostname w3 (nothing was changed for it)\n" +
				"  If this machine leaves, set hostname: w2 on its inventory.decommission entry. If another one leaves, correct the host"},
		"another server": {entry: entry("s5"), role: "master", api: &fakeAPI{servers: []string{"s1", "s4", "s5"}, machine: server}, events: "connect s5",
			err: "the machine 10.9.0.2 is the node s4 of the cluster, and the entry has the hostname s5 (nothing was changed for it)"},
		"a server whose name nobody knows": {entry: entry("s4"), role: "master", api: &fakeAPI{servers: raft(), notInSerf: map[string]bool{"s4": true}, machine: server}, events: "connect s4",
			err: "the servers have its ID " + s4 + ", but not its name. Its agent has to run for that (nothing was changed for it)"},
		"the address as the name": {entry: config.DecommissionNode{Hostname: "10.9.0.2"}, role: "client", api: &fakeAPI{machine: client},
			events: "connect 10.9.0.2, drain-status", err: "is the node w2 of the cluster, and the entry has the hostname 10.9.0.2"},
		"no ID": {entry: entry("w2"), role: "client", api: &fakeAPI{}, events: "connect w2",
			err: cannotTellW + clientID + ", which has its ID, does not exist (nothing was changed for it)" + elsewhereOr},
		"a file without an ID": {entry: entry("w2"), role: "client", api: &fakeAPI{machine: map[string]string{clientID: "n2/purge?a="}}, events: "connect w2",
			err: cannotTellW + clientID + " has no ID (nothing was changed for it)"},
		"a machine without Norca and without data": {entry: entry("w2"), role: "client", api: &fakeAPI{noNorca: map[string]bool{"w2": true}}, events: "connect w2",
			err: "does not exist (nothing was changed for it)"},
		"a machine without Norca": {entry: entry("w2"), role: "client", api: &fakeAPI{noNorca: map[string]bool{"w2": true}, n2Down: true, machine: client},
			events: "connect w2, drain-status, purge", printed: "so nothing is uninstalled from it\n"},
		"no machine": {entry: entry("w2"), role: "client", api: &fakeAPI{unreachable: map[string]bool{"w2": true}}, events: "connect w2",
			err: "i/o timeout\n  If the node is gone for good, " + namelessBy},
		"the machine of another cluster": {entry: entry("w2"), role: "client",
			api: &fakeAPI{hcl: map[string]string{"w2": agentHCL("west", "")}, machine: client}, events: "connect w2",
			err: "(nothing was changed for it)\n  If the node is gone for good, " + namelessBy},
		"gone from the cluster, and our machine": {entry: entry("w2"), role: "client", api: &fakeAPI{gone: true, staleNode: true, address1: "10.9.0.2", machine: client},
			events:  "connect w2, drain-status, stop w2, uninstall w2",
			printed: "10.9.0.2: the cluster does not have the node of this machine any more, so nothing is drained or removed there\n    [WARN] The cluster has another node with the address 10.9.0.2, w2 ("},
		"a server that is gone from the cluster, and another one of the name": {entry: entry("s3"), role: "master", api: &fakeAPI{servers: []string{"s1", "s3"}, machine: server},
			events: "connect s3, stop s3, uninstall s3", printed: "s3 is not a Raft peer\n"},
		"gone from the cluster, and nobody knows whose machine": {entry: entry("w2"), role: "client",
			api: &fakeAPI{gone: true, hcl: map[string]string{"w2": "name = \"\"\n"}, machine: client}, events: "connect w2, drain-status",
			err: "the cluster does not have the node of the machine 10.9.0.2 any more, and nobody can tell whose machine it is: " +
				fakeHCL + " does not have both its region and its name (nothing was changed for it)\n  If the node is gone for good, " + namelessBy},
		"gone from the cluster, and no Norca": {entry: entry("w2"), role: "client", api: &fakeAPI{gone: true, noNorca: map[string]bool{"w2": true}, machine: client},
			events: "connect w2, drain-status", err: "nobody can tell whose machine it is: there is no Norca on it (nothing was changed for it)"},
		"a warning of the check": {entry: entry("w2"), role: "client", api: &fakeAPI{hcl: map[string]string{"w2": "name = \"\"\n"}, machine: client}, events: leaves,
			printed: "could not fully check that the machine is still the node w2 of the region global: " + fakeHCL + " does not have both its region and its name. Norca is uninstalled from it all the same\n"},
	} {
		t.Run(name, func(t *testing.T) {
			tt.api.uuids = true
			inst := namelessNode(tt.role)
			if tt.both {
				inst.Nodes["10.9.0.2"].Node.ClientSettings = &config.ClientSettings{}
			}
			if tt.api.hcl == nil {
				tt.api.hcl = map[string]string{tt.entry.Hostname: agentHCL("global", "")}
			}
			r, first, nodes := decomRunner(t, planWith([]string{"s1"}, nil, tt.entry), inst, tt.api)
			var err error
			out := captureStdout(t, func() { err = r.decommission(first, "t0ken") })
			if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Fatalf("got the error %v, want %q", err, tt.err)
			}
			if got := strings.Join(tt.api.events, ", "); got != tt.events {
				t.Errorf("events: %s\nwant:   %s", got, tt.events)
			}
			if f := nodes[tt.entry.Hostname]; f != nil && hasToken(f, "t0ken") {
				t.Error("the management token was on the machine that leaves")
			}
			if left := inst.Nodes["10.9.0.2"] != nil || len(inst.Nodes) > 1; left != (tt.err != "") {
				t.Errorf("the list has the node: %t", left)
			}
			if tt.err == "" && r.installed.RemovedAs(&tt.entry.NodeConfig) == nil {
				t.Error("a later apply does not know that the node was removed")
			}
			if !strings.Contains(out, tt.printed) || tt.silent != "" && strings.Contains(out, tt.silent) {
				t.Errorf("printed:\n%s", out)
			}
			if strings.Contains(out, "could not fully check") && !strings.Contains(tt.printed, "could not fully check") {
				t.Errorf("printed:\n%s", out)
			}
		})
	}
}

// An apply that broke off after it stopped the agent goes on by the ID while the data directory is
// there. Without it, it goes on by the name, unless another node of the cluster has it too.
func TestDecommission_NodeWithoutHostnameAgain(t *testing.T) {
	entry := config.DecommissionNode{Host: "10.9.0.2", Hostname: "w2"}
	for _, tt := range []struct {
		twin, gone, data bool
		events           string
	}{
		{false, false, true, "connect w2, drain, drain-status, gc, uninstall w2, purge"},
		{false, false, false, "connect w2, drain, drain-status, gc, uninstall w2, purge"},
		{true, false, true, "connect w2, drain-status, drain, drain-status, gc, uninstall w2, purge"},
		{true, false, false, "connect w2"},
		{false, true, true, "connect w2, drain-status, uninstall w2"}, // nobody confirmed the name
	} {
		inst := namelessNode("client")
		plan := planWith([]string{"s1"}, nil, entry)
		api := &fakeAPI{uuids: true, twin: tt.twin, gone: tt.gone, hcl: map[string]string{"w2": agentHCL("global", "")}, machine: map[string]string{clientID: nodeUUIDs["n2"]}, failUninstall: map[string]bool{"w2": true}}
		r, first, _ := decomRunner(t, plan, inst, api)
		if err := r.decommission(first, ""); err == nil || !strings.Contains(err.Error(), "uninstall from 10.9.0.2 failed") {
			t.Fatalf("got the error %v", err)
		}
		saved, err := r.store.LoadInstalled(plan.Metadata.Region)
		if err != nil {
			t.Fatal(err)
		}
		if renamed := saved.Nodes["w2"] != nil && saved.Nodes["w2"].Node.Hostname == "w2" && saved.Nodes["10.9.0.2"] == nil; renamed == (tt.twin || tt.gone) {
			t.Errorf("%+v: the list has the node by its name: %t", tt, renamed)
		}
		api.failUninstall, api.events = nil, nil
		if !tt.data {
			api.machine = nil
		}
		r, first, _ = decomRunner(t, plan, inst, api)
		err = r.decommission(first, "")
		if stops := tt.twin && !tt.data; stops && (err == nil || !strings.Contains(err.Error(), "does not exist")) || !stops && err != nil {
			t.Errorf("%+v: the second apply ends with %v", tt, err)
		}
		if got := strings.Join(api.events, ", "); got != tt.events {
			t.Errorf("%+v: events: %s", tt, got)
		}
	}
}

// Nobody can edit an encrypted list, so the error does not tell the user to do it.
func TestByHand_EncryptedList(t *testing.T) {
	_, key, err := crypto.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	vault, err := crypto.NewVault(key)
	if err != nil {
		t.Fatal(err)
	}
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Host: "10.9.0.2", Hostname: "w2", Unreachable: true})
	store := state.New(plan, vault)
	store.Dir = t.TempDir()
	inst, err := store.LoadInstalled("global")
	if err != nil {
		t.Fatal(err)
	}
	inst.Nodes = namelessNode("client").Nodes
	_, _, err = resolveDecommission(plan, inst)
	const want = "(a server with norca operator raft remove-peer), and take 10.9.0.2 out of nodes-global.json in the state directory. But this list is encrypted, " +
		"so nobody can edit it by hand, and the deployer has no command for it"
	if err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Errorf("got %v", err)
	}
}

// unreachable: true takes a node out by its name, which nobody knows here.
func TestResolveDecommission_NodeWithoutHostname(t *testing.T) {
	for name, tt := range map[string]struct {
		entry config.DecommissionNode
		more  func(*state.Installed)
		err   string
		key   string // the installed node that leaves
	}{
		"unreachable": {entry: config.DecommissionNode{Host: "10.9.0.2", Hostname: "w2", Unreachable: true},
			err: "decommission w2: the node 10.9.0.2 was installed without a hostname, so only its machine can tell which node of the cluster it is, " +
				"and unreachable: true does not work for it. If the machine is gone for good, " + namelessBy},
		"unreachable, without a hostname": {entry: config.DecommissionNode{Host: "10.9.0.2", Unreachable: true},
			err: "unreachable: true does not work for it"},
		"only the host": {entry: config.DecommissionNode{Host: "10.9.0.2"}, err: "hostname is required"},
		"both":          {entry: config.DecommissionNode{Host: "10.9.0.2", Hostname: "w2"}, key: "10.9.0.2"},
		"a node of the name elsewhere": {entry: config.DecommissionNode{Host: "10.9.0.2", Hostname: "w3"}, key: "w3",
			more: func(inst *state.Installed) {
				inst.Nodes["w3"] = installedWith(map[string]string{"w3": "client"}).Nodes["w3"]
			}},
		"the address of a node with another hostname": {entry: config.DecommissionNode{Host: "10.9.0.4", Hostname: "w2"},
			more: func(inst *state.Installed) {
				inst.Nodes["w4"] = installedWith(map[string]string{"w4": "client"}).Nodes["w4"]
			}},
	} {
		t.Run(name, func(t *testing.T) {
			inst := namelessNode("client")
			if tt.more != nil {
				tt.more(inst)
			}
			res, _, err := resolveDecommission(planWith([]string{"s1"}, nil, tt.entry), inst)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("got the error %v, want %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var key string
			if len(res) == 1 {
				key = leavingKey(inst, res[0])
				if res[0].Hostname != tt.entry.Hostname || res[0].Connection.SSHUser != "root" {
					t.Errorf("the entry is %+v", res[0])
				}
			}
			if key != tt.key {
				t.Errorf("the node %q leaves, want %q", key, tt.key)
			}
		})
	}
}
