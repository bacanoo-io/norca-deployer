// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
		"(a server with norca operator raft remove-peer), take its entry out of inventory.decommission, and delete 10.9.0.2 from nodes-global.json in the state directory"
	staysN1     = "    [WARN] The cluster has another node with the name w2, which stays: 11111111-1111-1111-1111-111111111111"
	noSuch      = "    The cluster does not have the node of the ID 22222222-2222-2222-2222-222222222222 any more, so none is drained or removed for w2"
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

	// A machine that was copied with its ID.
	answerFirst(c.hosts["10.0.0.4"], func(cmd string) (string, error, bool) {
		return "client " + uuid(5) + "\nserver \n", nil, strings.Contains(cmd, "node-id")
	})
	want["c1"], want["10.0.0.5"] = [2]string{uuid(5), ""}, [2]string{uuid(5), ""}
	files("10.0.0.5", uuid(5), "")
	for i := range 2 {
		if out := c.applyKeep(t); strings.Count(out, "[WARN] 10.0.0.5 and c1 have the same ID "+uuid(5)) != 1-i {
			t.Errorf("apply %d printed\n%s", i, out)
		}
	}
	same("a copied machine", want)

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
	conn.Failures["'client '"] = errors.New("exit status 1")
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
	n := inst.Nodes["x2"]
	delete(inst.Nodes, "x2")
	n.Node.Hostname = ""
	inst.Nodes["10.9.0.2"] = n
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
	gone := func(d config.DecommissionNode) config.DecommissionNode { d.Unreachable = true; return d }
	for name, tt := range map[string]struct {
		entry   config.DecommissionNode
		role    string
		api     *fakeAPI
		both    bool   // the list has a client on the server
		ids     string // the ID that the list has for the client, or for the server
		begun   bool   // the installation broke off
		events  string
		err     string
		printed string
		silent  string
	}{
		"a client":              {entry: entry("w2"), role: "client", api: &fakeAPI{machine: client}, events: leaves},
		"a client, with spaces": {entry: entry("w2"), role: "client", api: &fakeAPI{machine: map[string]string{clientID: " " + n2 + "\n"}}, events: leaves},
		"with a login": {entry: config.DecommissionNode{Host: "10.9.0.2", Hostname: "w2", Connection: login}, role: "client",
			api: &fakeAPI{machine: client}, events: leaves},
		"two nodes of the name": {entry: entry("w2"), role: "client", api: &fakeAPI{twin: true, address1: "10.9.0.2", machine: client}, events: leaves,
			printed: staysN1 + " (10.9.0.2, ready)\n"},
		"an earlier registration": {entry: entry("w2"), role: "client", api: &fakeAPI{staleNode: true, address1: "10.9.0.2", machine: client}, events: leaves + ", purge n1", silent: "stays"},
		"another node of the name that is down": {entry: entry("w2"), role: "client", api: &fakeAPI{staleNode: true, address1: "10.9.0.7", machine: client}, events: leaves,
			printed: staysN1 + " (10.9.0.7, down). If it is an earlier registration of this machine, remove it with norca operator api -X POST /v1/node/" + nodeUUIDs["n1"] + "/purge\n"},
		"an earlier registration at the address in the cluster": {entry: entry("w2"), role: "client",
			api: &fakeAPI{staleNode: true, address1: "172.16.0.2", address2: "172.16.0.2", machine: client}, events: leaves + ", purge n1", silent: "stays"},
		"a server, and a client of the name": {entry: entry("s4"), role: "master", api: &fakeAPI{servers: raft(), twin: true, clientNode: "s4", machine: server},
			events: "connect s4, restart s4, stop s4, left s4, uninstall s4, force-leave", silent: "stays"},
		"a client that is down": {entry: entry("w2"), role: "client", api: &fakeAPI{n2Down: true, machine: client},
			events: "connect w2, drain-status, stop w2, uninstall w2, purge"},
		"a server": {entry: entry("s4"), role: "master", api: &fakeAPI{servers: raft(), machine: server},
			events: "connect s4, restart s4, stop s4, left s4, uninstall s4, force-leave"},
		"a server with a client": {entry: entry("s4"), role: "master", both: true, api: &fakeAPI{servers: raft(), twin: true, clientNode: "s4", machine: both},
			events: "connect s4, drain-status, drain, drain-status, gc, restart s4, stop s4, left s4, uninstall s4, purge, force-leave", printed: "[WARN] The cluster has another node with the name s4, which stays: "},
		"a server without the ID of its client": {entry: entry("s4"), role: "master", both: true, api: &fakeAPI{servers: raft(), clientNode: "s4", machine: server},
			events: "connect s4", err: clientID + ", which has its ID, does not exist, and the list of installed nodes does not have it (nothing was changed for it)"},
		"a server whose client is gone": {entry: entry("s4"), role: "master", both: true, api: &fakeAPI{servers: raft(), gone: true, clientNode: "s4", machine: both},
			events: "connect s4, drain-status, restart s4, stop s4, left s4, uninstall s4, force-leave"},
		"a client whose server is gone, and another server of the name": {entry: entry("s4"), role: "master", both: true,
			api:     &fakeAPI{servers: raft(), clientNode: "s4", machine: map[string]string{serverID: nodeUUIDs["n1"], clientID: n2}},
			events:  "connect s4, drain-status, drain, drain-status, gc, stop s4, uninstall s4, purge",
			printed: "[WARN] The cluster has another server with the name s4, which stays: " + s4 + " (addr-s4)\n"},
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
			err: cannotTellW + clientID + ", which has its ID, does not exist, and the list of installed nodes does not have it (nothing was changed for it)" + elsewhereOr},
		"a file without an ID": {entry: entry("w2"), role: "client", api: &fakeAPI{machine: map[string]string{clientID: "n2/purge?a="}}, events: "connect w2",
			err: cannotTellW + clientID + " has no ID, and the list of installed nodes does not have it (nothing was changed for it)"},
		"a machine without Norca and without data": {entry: entry("w2"), role: "client", api: &fakeAPI{noNorca: map[string]bool{"w2": true}}, events: "connect w2",
			err: "does not exist, and the list of installed nodes does not have it (nothing was changed for it)"},
		"a machine without Norca": {entry: entry("w2"), role: "client", api: &fakeAPI{noNorca: map[string]bool{"w2": true}, n2Down: true, machine: client},
			events: "connect w2, drain-status, purge", printed: "so nothing is uninstalled from it\n"},
		"no machine": {entry: entry("w2"), role: "client", api: &fakeAPI{unreachable: map[string]bool{"w2": true}}, events: "connect w2",
			err: "i/o timeout\n  If the node is gone for good, " + namelessBy},
		"the machine of another cluster": {entry: entry("w2"), role: "client",
			api: &fakeAPI{hcl: map[string]string{"w2": agentHCL("west", "")}, machine: client}, events: "connect w2",
			err: "(nothing was changed for it)\n  If the node is gone for good, " + namelessBy},
		"gone from the cluster, and our machine": {entry: entry("w2"), role: "client", api: &fakeAPI{gone: true, staleNode: true, address1: "10.9.0.2", machine: client},
			events: "connect w2, drain-status, stop w2, uninstall w2, purge n1", printed: noSuch + "\n"},
		"a server that is gone from the cluster, and another one of the name": {entry: entry("s3"), role: "master", api: &fakeAPI{servers: []string{"s1", "s3"}, machine: server},
			events: "connect s3, stop s3, uninstall s3", printed: "[WARN] The cluster has another server with the name s3, which stays: id-s3 (addr-s3)\n"},
		"gone from the cluster, and nobody knows whose machine": {entry: entry("w2"), role: "client",
			api: &fakeAPI{gone: true, hcl: map[string]string{"w2": "name = \"\"\n"}, machine: client}, events: "connect w2, drain-status",
			err: "the cluster does not have the node of the machine 10.9.0.2 any more, and nobody can tell whose machine it is: " +
				fakeHCL + " does not have both its region and its name (nothing was changed for it)\n  If the node is gone for good, " + namelessBy},
		"gone from the cluster, and no Norca": {entry: entry("w2"), role: "client", api: &fakeAPI{gone: true, noNorca: map[string]bool{"w2": true}, machine: client},
			events: "connect w2, drain-status", err: "nobody can tell whose machine it is: there is no Norca on it (nothing was changed for it)"},
		"the ID of the list":          {entry: entry("w2"), role: "client", ids: n2, api: &fakeAPI{twin: true}, events: leaves, printed: staysN1},
		"the ID of the machine first": {entry: entry("w2"), role: "client", ids: nodeUUIDs["n1"], api: &fakeAPI{twin: true, address1: "10.9.0.2", machine: client}, events: leaves, printed: staysN1},
		"the ID of the list, and another name": {entry: entry("w3"), role: "client", ids: n2, api: &fakeAPI{}, events: "connect w3, drain-status",
			err: "the node of the entry is the node w2 of the cluster, and the entry has the hostname w3 (nothing was changed for it)\n  If this node leaves, set hostname: w2"},
		"unreachable, the ID of the list": {entry: gone(entry("w2")), role: "client", ids: n2, api: &fakeAPI{twin: true},
			events: "drain-status, drain, drain-status, gc, purge", printed: staysN1},
		"unreachable, the ID of the list, and another name": {entry: gone(entry("w3")), role: "client", ids: n2, api: &fakeAPI{}, events: "drain-status",
			err: "the node of the entry is the node w2 of the cluster"},
		"unreachable, gone from the cluster": {entry: gone(entry("w2")), role: "client", ids: n2, api: &fakeAPI{gone: true, twin: true}, events: "drain-status", printed: staysN1},
		"unreachable, a server that Serf forgot": {entry: gone(entry("s4")), role: "master", ids: s4, api: &fakeAPI{servers: raft(), unreachable: map[string]bool{"s4": true}, notInSerf: map[string]bool{"s4": true}},
			events: "remove-peer s4, force-leave"},
		"no machine, the ID of the list": {entry: entry("w2"), role: "client", ids: n2, api: &fakeAPI{unreachable: map[string]bool{"w2": true}}, events: "connect w2",
			err: "i/o timeout\n  If the machine is gone for good, set unreachable: true on its inventory.decommission entry"},
		"gone from the cluster, and no Norca, as the list says": {entry: entry("w2"), role: "client", ids: n2, api: &fakeAPI{gone: true, twin: true, noNorca: map[string]bool{"w2": true}},
			events: "connect w2, drain-status", printed: staysN1},
		"gone from the cluster, a machine with the ID of the list": {entry: entry("w2"), role: "client", ids: n2,
			api: &fakeAPI{gone: true, hcl: map[string]string{"w2": "name = \"\"\n"}, machine: client}, events: "connect w2, drain-status, stop w2, uninstall w2", printed: "could not fully check"},
		"gone from the cluster, a machine without the ID of the list": {entry: entry("w2"), role: "client", ids: n2,
			api: &fakeAPI{gone: true, hcl: map[string]string{"w2": "name = \"\"\n"}}, events: "connect w2, drain-status", err: "nobody can tell whose machine it is"},
		"an installation that broke off before the agent ran": {entry: entry("w2"), role: "client", begun: true, api: &fakeAPI{gone: true, twin: true}, events: "connect w2, stop w2, uninstall w2", printed: staysN1},
		"an installation, and a file without an ID":           {entry: entry("w2"), role: "client", begun: true, api: &fakeAPI{machine: map[string]string{clientID: "x"}}, events: "connect w2", err: clientID + " has no ID"},
		"a warning of the check": {entry: entry("w2"), role: "client", api: &fakeAPI{hcl: map[string]string{"w2": "name = \"\"\n"}, machine: client}, events: leaves,
			printed: "could not fully check that the machine is still the node w2 of the region global: " + fakeHCL + " does not have both its region and its name. Norca is uninstalled from it all the same\n"},
	} {
		t.Run(name, func(t *testing.T) {
			tt.api.uuids = true
			inst := namelessNode(tt.role)
			if tt.both {
				inst.Nodes["10.9.0.2"].Node.ClientSettings = &config.ClientSettings{}
			}
			if tt.role == "client" {
				inst.Nodes["10.9.0.2"].ClientID = tt.ids
			} else {
				inst.Nodes["10.9.0.2"].ServerID = tt.ids
			}
			if tt.begun {
				inst.Nodes["10.9.0.2"].State = state.StateInstalling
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

// A node with a hostname leaves by its ID too, because another machine can call itself the same.
func TestDecommission_NodeByItsID(t *testing.T) {
	const leaves = "connect w2, drain-status, drain, drain-status, gc, stop w2, uninstall w2, purge"
	n1, n2, s4 := nodeUUIDs["n1"], nodeUUIDs["n2"], nodeUUIDs["id-s4"]
	client := map[string]string{clientID: n2}
	unsure := map[string]string{"w2": "server {}\n"}
	raft := func() []string { return []string{"s1", "s2", "s4"} }
	for name, tt := range map[string]struct {
		node, role  string // w2 and client
		unreachable bool
		host        string // in the entry
		unlisted    bool   // the list does not have the node
		listed      string // the ID in the list
		address     string // the address in the list
		other       string // another node of the list with this ID
		begun       bool   // the installation broke off
		both        bool   // the server runs a client too
		api         *fakeAPI
		events      string
		err         string
		printed     string
	}{
		"the ID on the machine": {api: &fakeAPI{twin: true, machine: client}, events: leaves, printed: staysN1},
		"the ID of the list":    {listed: n2, api: &fakeAPI{twin: true}, events: leaves, printed: staysN1},
		"the machine was set up anew": {listed: n1, api: &fakeAPI{staleNode: true, address1: "10.9.0.2", machine: client}, events: leaves + ", purge n1",
			printed: "[WARN] 10.9.0.2: the machine has the ID " + n2 + ", and the list of installed nodes has the ID " + n1 + ". The ID of the machine counts\n"},
		"unreachable":        {listed: n2, unreachable: true, api: &fakeAPI{twin: true}, events: "drain-status, drain, drain-status, gc, purge", printed: staysN1},
		"unreachable, no ID": {unreachable: true, api: &fakeAPI{}, events: "drain, drain-status, gc, purge"},
		"another node": {api: &fakeAPI{clientNode: "w5", machine: client}, events: "connect w2, drain-status",
			err: "the machine 10.9.0.2 is the node w5 of the cluster, and the entry has the hostname w2 (nothing was changed for it)\n  Set unreachable: true"},
		"no ID, and two that run": {api: &fakeAPI{twin: true, address1: "10.9.0.7"}, events: "connect w2",
			err: "nobody can tell which node with the name w2 leaves: 2 of them are not down, and " + clientID +
				", which has its ID, does not exist, and the list of installed nodes does not have it. The cluster has " +
				n1 + " (10.9.0.7, ready) and " + n2 + " (10.9.0.2, ready) (nothing was changed for it)\n  If its data directory is at another place"},
		"unreachable, no ID, and two that run": {unreachable: true, api: &fakeAPI{twin: true},
			err: "nobody can tell which node with the name w2 leaves: 2 of them are not down, and the list of installed nodes does not have its ID. "},
		"no ID, and the node at its address is down": {unreachable: true, api: &fakeAPI{staleNode: true, address1: "10.9.0.2", address2: "10.9.0.7"},
			err: "nobody can tell which node with the name w2 leaves: the one that is not down has another address than the node that leaves, and one that is down has its address, " +
				"and the list of installed nodes does not have its ID. The cluster has " + n1 + " (10.9.0.2, down) and " + n2 + " (10.9.0.7, ready) (nothing was changed for it)\n" +
				"  If " + n2 + " is the node, stop its agent if it runs, and apply again when the node is down. Otherwise take it out by hand: "},
		"no ID, and the node at the address of the list is down": {address: "172.16.0.2", api: &fakeAPI{staleNode: true, address1: "172.16.0.2", address2: "10.9.0.7"}, events: "connect w2",
			err: "the one that is not down has another address"},
		"no ID, and the node at the address of the entry is down": {unlisted: true, host: "10.9.0.2", unreachable: true, api: &fakeAPI{staleNode: true, address1: "10.9.0.2", address2: "10.9.0.7"},
			err: "raft remove-peer), and take its entry out of inventory.decommission"},
		"no ID, and the node at the host of the list is down": {host: "10.9.0.8", unreachable: true, api: &fakeAPI{staleNode: true, address1: "10.9.0.2", address2: "10.9.0.7"},
			err: "the one that is not down has another address"},
		"no ID, and one that is down has no address": {unreachable: true, api: &fakeAPI{staleNode: true, address2: "10.9.0.7"}, events: "drain, drain-status, gc, purge, purge n1"},
		"a server without its ID, and its client is gone": {node: "s4", role: "master", both: true, api: &fakeAPI{servers: raft(), clientNode: "s4", gone: true,
			hcl: map[string]string{"s4": "server {}\n"}, machine: map[string]string{clientID: n2}},
			events: "connect s4, drain-status, restart s4, stop s4, left s4, uninstall s4, force-leave", printed: "could not fully check"},
		"no ID, and a new address":                          {unreachable: true, api: &fakeAPI{address2: "10.9.0.7"}, events: "drain, drain-status, gc, purge"},
		"no ID, and nobody has the address":                 {unreachable: true, api: &fakeAPI{staleNode: true, address1: "10.9.0.8", address2: "10.9.0.7"}, events: "drain, drain-status, gc, purge, purge n1"},
		"no ID, and an earlier registration":                {unreachable: true, api: &fakeAPI{staleNode: true, address1: "10.9.0.2"}, events: "drain, drain-status, gc, purge, purge n1"},
		"no ID, and no Norca":                               {api: &fakeAPI{noNorca: map[string]bool{"w2": true}}, events: "connect w2", err: "leaves: one of them is not down, but there is no Norca on the machine 10.9.0.2, and " + clientID},
		"no ID, no Norca, and the node is down":             {api: &fakeAPI{noNorca: map[string]bool{"w2": true}, n2Down: true}, events: "connect w2, purge"},
		"an installation, and the machine is gone":          {begun: true, unreachable: true, api: &fakeAPI{}, err: "leaves: one of them is not down, but the installation of the node broke off, and the list"},
		"an installation, and no node in the cluster":       {begun: true, unreachable: true, api: &fakeAPI{gone: true}},
		"an installation, and the node is down":             {begun: true, unreachable: true, api: &fakeAPI{n2Down: true}, events: "purge"},
		"an installation, no Norca, and the ID of the list": {begun: true, listed: n2, api: &fakeAPI{twin: true, noNorca: map[string]bool{"w2": true}}, events: leaves, printed: staysN1},
		"the ID is another node now": {listed: n2, unreachable: true, api: &fakeAPI{clientNode: "w5"}, events: "drain-status",
			printed: "[WARN] The ID " + n2 + " of the node w2 belongs to the node w5 of the cluster now. Nothing is changed there\n"},
		"the ID is another node now, and the machine is there": {listed: n2, api: &fakeAPI{clientNode: "w5"}, events: "connect w2, drain-status",
			err: "the node of the entry is the node w5 of the cluster, and the entry has the hostname w2 (nothing was changed for it)\n  Set unreachable: true on its inventory.decommission entry: "},
		"the ID is another server now": {node: "s6", role: "master", listed: s4, unreachable: true, api: &fakeAPI{servers: raft(), unreachable: map[string]bool{"s6": true}},
			printed: "[WARN] The ID " + s4 + " of the node s6 belongs to the node s4 of the cluster now. Nothing is changed there\n"},
		"two nodes of the list have the ID": {listed: n2, other: "w3", api: &fakeAPI{machine: client}, events: "connect w2, drain-status",
			err: "the list of installed nodes has the ID " + n2 + " of the node w2 for w3 too, so both leave with it (nothing was changed for it)\n" +
				"  Give one of the two machines an ID of its own: stop its agent, remove client/client-id and client/secret-id in its data directory, start the agent, and apply. Then the node can leave"},
		"two nodes of the list have the ID, and one is gone": {listed: n2, other: "w3", unreachable: true, api: &fakeAPI{}, events: "drain-status", err: "for w3 too"},
		"two nodes of the list have the ID, and it is the other one": {listed: n2, other: "w3", unreachable: true, api: &fakeAPI{clientNode: "w3"}, events: "drain-status",
			printed: "belongs to the node w3 of the cluster now"},
		"two servers of the list have the ID": {node: "s4", role: "master", listed: s4, other: "s3", api: &fakeAPI{servers: raft()}, events: "connect s4",
			err: "for s3 too, so both leave with it (nothing was changed for it)\n  Give one of the two machines an ID of its own: stop its agent, remove server/node-id in its data directory, "},
		"no ID, and a new server of the name": {node: "s4", role: "master", unreachable: true,
			api:    &fakeAPI{servers: raft(), newServer: "s4", notInSerf: map[string]bool{"s4": true}, unreachable: map[string]bool{"s4": true}},
			events: "remove-peer s4", printed: "[WARN] The cluster has another server with the name s4, which stays: " + nodeUUIDs["id-new"] + " (addr-new)\n"},
		"no ID, and one that is down": {api: &fakeAPI{staleNode: true}, events: "connect w2, drain, drain-status, gc, stop w2, uninstall w2, purge, purge n1"},
		"gone from the cluster, and another machine": {listed: n2, api: &fakeAPI{gone: true, twin: true, machine: client},
			events: "connect w2, drain-status, stop w2, uninstall w2", printed: staysN1 + " (, ready)\n" + noSuch + "\n"},
		"gone from the cluster, and an earlier registration": {listed: n2, api: &fakeAPI{gone: true, staleNode: true, address1: "10.9.0.2", machine: client},
			events: "connect w2, drain-status, stop w2, uninstall w2, purge n1"},
		"gone from the cluster, and nobody knows whose machine": {api: &fakeAPI{gone: true, twin: true, hcl: unsure, machine: client}, events: "connect w2, drain-status",
			err: "nobody can tell whose machine it is: " + fakeHCL + " does not have both its region and its name (nothing was changed for it)" + onlyIfGone, printed: staysN1},
		"gone from the cluster, the machine has the ID of the list": {listed: n2, api: &fakeAPI{gone: true, twin: true, hcl: unsure, machine: client},
			events: "connect w2, drain-status, stop w2, uninstall w2", printed: "could not fully check"},
		"gone from the cluster, and no Norca":                 {api: &fakeAPI{gone: true, twin: true, noNorca: map[string]bool{"w2": true}, machine: client}, events: "connect w2, drain-status", printed: staysN1},
		"an installation that broke off":                      {begun: true, api: &fakeAPI{twin: true, noNorca: map[string]bool{"w2": true}, machine: client}, events: "connect w2, stop w2, uninstall w2", printed: staysN1},
		"an installation that broke off before the agent ran": {begun: true, api: &fakeAPI{gone: true, twin: true}, events: "connect w2, stop w2, uninstall w2", printed: staysN1},
		"an installation that broke off after the agent ran":  {begun: true, api: &fakeAPI{twin: true, machine: client}, events: leaves, printed: staysN1},
		"an installation of a server that broke off before the agent ran": {node: "s4", role: "master", begun: true, api: &fakeAPI{servers: []string{"s1", "s2"}, newServer: "s4"},
			events: "connect s4, stop s4, uninstall s4", printed: "[WARN] The cluster has another server with the name s4, which stays: " + nodeUUIDs["id-new"]},
		"a server": {node: "s4", role: "master", api: &fakeAPI{servers: raft(), machine: map[string]string{serverID: s4}},
			events: "connect s4, restart s4, stop s4, left s4, uninstall s4, force-leave"},
		"a server, and another one of the name": {node: "s4", role: "master", listed: s4, api: &fakeAPI{servers: []string{"s1", "s2"}, newServer: "s4"},
			events: "connect s4, stop s4, uninstall s4", printed: "[WARN] The cluster has another server with the name s4, which stays: " + nodeUUIDs["id-new"] + " (addr-new)\n"},
		"a server that Serf forgot": {node: "s4", role: "master", unreachable: true, listed: s4,
			api:    &fakeAPI{servers: raft(), notInSerf: map[string]bool{"s4": true}, unreachable: map[string]bool{"s4": true}},
			events: "remove-peer s4, force-leave"},
		"a server that Serf forgot, by the ID on its machine": {node: "s4", role: "master",
			api:    &fakeAPI{servers: raft(), notInSerf: map[string]bool{"s4": true}, machine: map[string]string{serverID: s4}},
			events: "connect s4, restart s4, stop s4, left s4, uninstall s4, force-leave"},
		"an installation that broke off, and then its removal": {begun: true, listed: n2, api: &fakeAPI{twin: true}, events: leaves, printed: staysN1},
		"gone, and an earlier registration at the address of the list": {listed: n2, address: "172.16.0.2", api: &fakeAPI{gone: true, staleNode: true, address1: "172.16.0.2", machine: client},
			events: "connect w2, drain-status, stop w2, uninstall w2, purge n1"},
		"a server whose client is gone": {node: "s4", role: "master", both: true, api: &fakeAPI{servers: raft(), clientNode: "s4", gone: true,
			hcl: map[string]string{"s4": "server {}\n"}, machine: map[string]string{serverID: s4, clientID: n2}},
			events: "connect s4, drain-status, restart s4, stop s4, left s4, uninstall s4, force-leave", printed: "could not fully check"},
		"a server that is gone, the machine has the ID of the list": {node: "s4", role: "master", listed: s4, api: &fakeAPI{servers: []string{"s1", "s2"},
			hcl: map[string]string{"s4": "server {}\n"}, machine: map[string]string{serverID: s4}}, events: "connect s4, stop s4, uninstall s4, force-leave", printed: "could not fully check"},
		"a server that is gone, and its client has no ID": {node: "s4", role: "master", both: true, api: &fakeAPI{servers: []string{"s1", "s2"}, clientNode: "s4", gone: true,
			hcl: map[string]string{"s4": "server {}\n"}, machine: map[string]string{serverID: s4}}, events: "connect s4", err: "nobody can tell whose machine it is"},
		"a server that is gone, and its client is there by its name": {node: "s4", role: "master", both: true, api: &fakeAPI{servers: []string{"s1", "s2"}, clientNode: "s4",
			hcl: map[string]string{"s4": "server {}\n"}, machine: map[string]string{serverID: s4}}, events: "connect s4, drain, drain-status, gc, stop s4, uninstall s4, purge, force-leave", printed: "could not fully check"},
		"a server that stays in Raft": {node: "s4", role: "master", unreachable: true, listed: s4,
			api:    &fakeAPI{servers: raft(), stuckPeers: true, unreachable: map[string]bool{"s4": true}},
			events: "remove-peer s4", err: "still listed as " + s4 + " (addr-s4)"},
		"an installation of a server that broke off": {node: "s4", role: "master", begun: true, api: &fakeAPI{servers: raft(), noNorca: map[string]bool{"s4": true}},
			events: "connect s4, stop s4, uninstall s4", printed: "[WARN] The cluster has another server with the name s4, which stays: " + s4},
	} {
		t.Run(name, func(t *testing.T) {
			node, role := cmp.Or(tt.node, "w2"), cmp.Or(tt.role, "client")
			tt.api.uuids = true
			if tt.api.hcl == nil {
				tt.api.hcl = map[string]string{node: agentHCL("global", node)}
			}
			inst := installedWith(map[string]string{"s1": "master", node: role})
			if role == "client" {
				inst.Nodes[node].ClientID = tt.listed
			} else {
				inst.Nodes[node].ServerID = tt.listed
			}
			if tt.other != "" {
				inst.Nodes[tt.other] = &state.InstalledNode{Role: role, ClientID: inst.Nodes[node].ClientID, ServerID: inst.Nodes[node].ServerID, Node: config.NodeConfig{Hostname: tt.other, Host: "10.9.0.3"}}
			}
			if tt.both {
				inst.Nodes[node].Node.ClientSettings = &config.ClientSettings{}
			}
			inst.Nodes[node].ClusterAddress = tt.address
			if tt.begun {
				inst.Nodes[node].State = state.StateInstalling
			}
			d := config.DecommissionNode{Host: tt.host, Hostname: node, Unreachable: tt.unreachable}
			if tt.host != "" && !tt.unlisted { // the host of an entry counts only with a login
				d.Connection = config.ConnectionConfig{Mode: "ssh", SSHUser: "root"}
			}
			r, first, _ := decomRunner(t, planWith([]string{"s1"}, nil, d), inst, tt.api)
			if tt.unlisted {
				delete(inst.Nodes, node)
			}
			var err error
			out := captureStdout(t, func() { err = r.decommission(first, "") })
			if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Errorf("got the error %v, want %q", err, tt.err)
			}
			if got := strings.Join(tt.api.events, ", "); got != tt.events {
				t.Errorf("events: %s\nwant:   %s", got, tt.events)
			}
			if !strings.Contains(out, tt.printed) || tt.printed == "" && strings.Contains(out, "stays") {
				t.Errorf("printed:\n%s", out)
			}
			if strings.Contains(out, "the machine has the ID") && tt.listed == "" || strings.Contains(out, "belongs to") && strings.Contains(out, "does not have the node") {
				t.Errorf("printed too much:\n%s", out)
			}
			if left := inst.Nodes[node] != nil; left != (tt.err != "" && !tt.unlisted) {
				t.Errorf("the list has the node: %t", left)
			}
		})
	}
}

// cutter breaks all connections of a run at one of the commands that change something.
type cutter struct {
	at    int
	where string // the command did nothing, it ran half, or its answer got lost
	api   *fakeAPI
	stop  func()

	n      int
	broken bool
}

var changeRe = regexp.MustCompile(`/drain'|/purge'|raft/peer|/force-leave|/client/gc|systemctl (?:restart|stop|disable)|rm -f '/usr`)

type cutConn struct {
	connector.Connector

	cut *cutter
}

var errCut = errors.New("the connection broke")

func (c cutConn) ExecuteCommand(cmd string) (string, error) {
	if c.cut.broken {
		return "", errCut
	}
	if changeRe.MatchString(cmd) {
		if c.cut.n++; c.cut.n == c.cut.at {
			switch script := strings.Contains(cmd, "rm -f '/usr"); {
			case c.cut.where == "after":
				_, _ = c.Connector.ExecuteCommand(cmd)
			case c.cut.where == "half" && script && strings.Contains(cmd, "delete_dir '' '/var/lib/norca' ''"):
				c.cut.api.machine = nil // the data goes before the configuration
			}
			c.cut.broken = true
			c.cut.stop()
			return "", errCut
		}
	}
	return c.Connector.ExecuteCommand(cmd)
}

func (c cutConn) ReadFile(path string) ([]byte, error) {
	if c.cut.broken {
		return nil, errCut
	}
	return c.Connector.ReadFile(path)
}

func (c cutConn) FileExists(path string) (bool, error) {
	if c.cut.broken {
		return false, errCut
	}
	return c.Connector.FileExists(path)
}

func (c cutConn) CopyFile(src io.Reader, path string, mode os.FileMode) error {
	if c.cut.broken {
		return errCut
	}
	return c.Connector.CopyFile(src, path, mode)
}

// A removal that breaks off at any step goes on with the next apply. A new machine with the same
// name that joined the cluster by then stays, whatever is left of the old one.
func TestDecommission_CutAtEachStep(t *testing.T) {
	for _, role := range []string{"client", "server", "server and client"} {
		for _, nameless := range []bool{false, true} {
			for _, purge := range []bool{false, true} {
				for _, ids := range []string{onMachine, inList, nowhere} {
					if nameless && ids == nowhere || !purge && ids == inList {
						continue // it stops before the first change, or the IDs stay on the machine
					}
					t.Run(fmt.Sprintf("%s, nameless %t, purge_data %t, %s", role, nameless, purge, ids), func(t *testing.T) {
						for _, where := range []string{"before", "half", "after"} {
							for at := 1; cutAndGoOn(t, role, nameless, purge, ids, &cutter{at: at, where: where}); at++ {
								if at > 40 {
									t.Fatal("the removal has no end")
								}
							}
						}
					})
				}
			}
		}
	}
}

// Where the IDs of the node are before the first apply.
const (
	onMachine = "IDs on the machine"
	inList    = "IDs in the list too"
	nowhere   = "no IDs"
)

// cutAndGoOn says whether the first apply came to the cut.
func cutAndGoOn(t *testing.T, role string, nameless, purge bool, ids string, cut *cutter) bool {
	t.Helper()
	name, n2, s4 := "s4", nodeUUIDs["n2"], nodeUUIDs["id-s4"]
	api := &fakeAPI{uuids: true, ends: true, servers: []string{"s1", "s2", "s4"}, clientNode: "s4", noNorca: map[string]bool{},
		machine: map[string]string{clientID: n2, serverID: s4}}
	inst := installedWith(map[string]string{"s1": "master", "s4": "master"})
	e := inst.Nodes["s4"]
	if role == "client" {
		name, api.clientNode, e.Role, api.servers = "w4", "w4", "client", []string{"s1", "s2"}
		delete(inst.Nodes, "s4")
		inst.Nodes["w4"], e.Node.Hostname = e, "w4"
	}
	if role == "server and client" {
		e.Node.ClientSettings = &config.ClientSettings{}
	}
	switch ids {
	case inList:
		e.ClientID, e.ServerID = n2, s4
	case nowhere:
		api.machine = nil
	}
	api.hcl = map[string]string{name: agentHCL("global", name)}
	if nameless {
		delete(inst.Nodes, name)
		inst.Nodes[e.Node.Host], e.Node.Hostname = e, ""
		api.hcl[name] = agentHCL("global", "")
	}
	plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Host: e.Node.Host, Hostname: name, PurgeData: purge})
	what := fmt.Sprintf("cut %s change %d", cut.where, cut.at)

	r, first, _ := decomRunner(t, plan, inst, api)
	if err := r.saveInstalled(); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	cut.api, cut.stop, r.Abort = api, stop, ctx
	next := r.connect
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		conn, err := next(n)
		return cutConn{conn, cut}, err
	}
	first.conn = cutConn{first.conn, cut}
	captureStdout(t, func() { _ = r.decommission(first, "") })

	// The new machine.
	api.twin, api.address1 = true, "10.9.0.7"
	if role != "client" {
		api.newServer = name
	}
	done, out, err := laterApply(t, r, plan, api)
	if err != nil {
		t.Errorf("%s: the next apply ends with %v, printed\n%s", what, err, out)
	}
	for _, e := range done {
		if strings.Contains(e, "n1") || strings.Contains(e, "new") || role != "client" && e == "force-leave" {
			t.Errorf("%s: the next apply did %q", what, done)
			break
		}
	}
	if role != "server" && !api.gone {
		t.Errorf("%s: the node is still in the cluster after %q", what, done)
	}
	if slices.Contains(api.servers, name) || !api.noNorca[name] {
		t.Errorf("%s: the servers are %q, Norca went from the machine: %t", what, api.servers, api.noNorca[name])
	}
	saved, err := r.store.LoadInstalled("global")
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Nodes) != 1 || saved.RemovedAs(&plan.Inventory.Decommission[0].NodeConfig) == nil {
		t.Errorf("%s: the list has %+v", what, saved)
	}
	return cut.broken
}

// The ways that the error names bring the next apply on, and the other machine stays.
func TestDecommission_WaysOnWithoutAnID(t *testing.T) {
	for _, way := range []string{"by hand", "it is the node"} {
		api := &fakeAPI{uuids: true, staleNode: true, address1: "10.9.0.2", address2: "10.9.0.7"}
		plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "w2", Unreachable: true})
		inst := installedWith(map[string]string{"s1": "master", "w2": "client"})
		r, first, _ := decomRunner(t, plan, inst, api)
		err := r.decommission(first, "")
		if err == nil || !strings.Contains(err.Error(), "take it out by hand: ") || len(api.events) > 0 {
			t.Fatalf("%s: got %v, %q", way, err, api.events)
		}
		want := ""
		if way == "by hand" {
			// The purge of the old node, the list, and the plan.
			api.staleNode, plan.Inventory.Decommission = false, nil
			delete(inst.Nodes, "w2")
		} else {
			api.n2Down, want = true, "purge n1, purge"
		}
		if err := r.saveInstalled(); err != nil {
			t.Fatal(err)
		}
		done, out, err := laterApply(t, r, plan, api)
		if err != nil || strings.Join(done, ", ") != want {
			t.Errorf("%s: the next apply ends with %v, did %q and printed\n%s", way, err, done, out)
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
	const want = "(a server with norca operator raft remove-peer), take its entry out of inventory.decommission, and take 10.9.0.2 out of nodes-global.json in the state directory. But this list is encrypted, " +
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
			err: "decommission w2: the node 10.9.0.2 was installed without a hostname, and the list of installed nodes does not have its ID. So only its machine can tell which node of the cluster it is, " +
				"and unreachable: true does not work for it. If the machine is gone for good, " + namelessBy},
		"unreachable, without a hostname": {entry: config.DecommissionNode{Host: "10.9.0.2", Unreachable: true},
			err: "unreachable: true does not work for it"},
		"unreachable, with its ID": {entry: config.DecommissionNode{Host: "10.9.0.2", Hostname: "w2", Unreachable: true}, key: "10.9.0.2",
			more: func(inst *state.Installed) { inst.Nodes["10.9.0.2"].ClientID = uuid(1) }},
		"unreachable, with the ID of its server only": {entry: config.DecommissionNode{Host: "10.9.0.2", Hostname: "w2", Unreachable: true}, err: "unreachable: true does not work for it",
			more: func(inst *state.Installed) {
				e := inst.Nodes["10.9.0.2"]
				e.Role, e.ServerID, e.Node.ClientSettings = "master", uuid(1), &config.ClientSettings{}
			}},
		"unreachable, with the ID of its client only": {entry: config.DecommissionNode{Host: "10.9.0.2", Hostname: "w2", Unreachable: true}, err: "the list of installed nodes does not have its ID",
			more: func(inst *state.Installed) {
				e := inst.Nodes["10.9.0.2"]
				e.Role, e.ClientID, e.Node.ClientSettings = "master", uuid(1), &config.ClientSettings{}
			}},
		"unreachable, a server with its ID": {entry: config.DecommissionNode{Host: "10.9.0.2", Hostname: "w2", Unreachable: true}, key: "10.9.0.2",
			more: func(inst *state.Installed) { e := inst.Nodes["10.9.0.2"]; e.Role, e.ServerID = "master", uuid(1) }},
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
