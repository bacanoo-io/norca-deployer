// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const (
	clientSelf = `{"member":{"Name":""},"stats":{"client":{"node_id":"n2"}}}`
	serverSelf = `{"member":{"Name":"s4.global"},"stats":{"norca":{"server":"true"}}}`
	namelessBy = "take it out by hand: find its ID with norca node status, remove it with norca operator api -X POST /v1/node/<ID>/purge " +
		"(a server with norca operator raft remove-peer), and delete 10.9.0.2 from nodes-global.json in the state directory"
)

// namelessNode is a list with the server s1 and a node that was installed without a hostname.
func namelessNode(role string) *state.Installed {
	inst := installedWith(map[string]string{"s1": "master", "x2": role})
	inst.Rename("x2", "10.9.0.2")
	inst.Nodes["10.9.0.2"].Node.Hostname = ""
	return inst
}

// hasToken says whether a private file of a call has the token.
func hasToken(f *connector.FakeConnector, token string) bool {
	for path, text := range f.Files {
		if strings.HasPrefix(path, cliStateDir+"/cli-") && strings.Contains(string(text), "NORCA_TOKEN='"+token+"'") {
			return true
		}
	}
	return false
}

// The cluster has a node without a hostname by the name of its machine, which only its agent can
// tell. The node leaves by the ID of the agent, so another node with the same name stays.
func TestDecommission_NodeWithoutHostname(t *testing.T) {
	login := config.ConnectionConfig{Mode: "ssh", SSHUser: "admin"}
	const leaves = "connect w2, ask w2, drain-status, drain, drain-status, gc, stop w2, uninstall w2, purge"
	for name, tt := range map[string]struct {
		entry  config.DecommissionNode
		role   string
		api    *fakeAPI
		events string
		err    string
	}{
		"a client": {entry: config.DecommissionNode{NodeConfig: config.NodeConfig{Host: "10.9.0.2", Hostname: "w2"}}, role: "client",
			api: &fakeAPI{self: map[string]string{"w2": clientSelf}}, events: leaves},
		"with a login": {entry: config.DecommissionNode{NodeConfig: config.NodeConfig{Host: "10.9.0.2", Hostname: "w2", Connection: login}}, role: "client",
			api: &fakeAPI{self: map[string]string{"w2": clientSelf}}, events: leaves},
		"two nodes of the name": {entry: config.DecommissionNode{NodeConfig: config.NodeConfig{Host: "10.9.0.2", Hostname: "w2"}}, role: "client",
			api: &fakeAPI{twin: true, self: map[string]string{"w2": clientSelf}}, events: leaves},
		"a server": {entry: config.DecommissionNode{NodeConfig: config.NodeConfig{Host: "10.9.0.2", Hostname: "s4"}}, role: "master",
			api:    &fakeAPI{servers: []string{"s1", "s3", "s4"}, self: map[string]string{"s4": serverSelf}},
			events: "connect s4, ask s4, restart s4, stop s4, left s4, uninstall s4, force-leave"},
		"a server with a client": {entry: config.DecommissionNode{NodeConfig: config.NodeConfig{Host: "10.9.0.2", Hostname: "s4"}}, role: "master",
			api: &fakeAPI{servers: []string{"s1", "s3", "s4"}, twin: true, clientNode: "s4",
				self: map[string]string{"s4": `{"member":{"Name":"s4.global"},"stats":{"client":{"node_id":"n2"}}}`}},
			events: "connect s4, ask s4, drain, drain-status, gc, restart s4, stop s4, left s4, uninstall s4, purge, force-leave"},
		"a server without its client": {entry: config.DecommissionNode{NodeConfig: config.NodeConfig{Host: "10.9.0.2", Hostname: "s4"}}, role: "master",
			api:    &fakeAPI{servers: []string{"s1", "s3", "s4"}, twin: true, clientNode: "s4", self: map[string]string{"s4": serverSelf}},
			events: "connect s4, ask s4, restart s4, stop s4, left s4, uninstall s4, force-leave"},
		"another name": {entry: config.DecommissionNode{NodeConfig: config.NodeConfig{Host: "10.9.0.2", Hostname: "w3"}}, role: "client",
			api: &fakeAPI{self: map[string]string{"w3": clientSelf}}, events: "connect w3, ask w3, drain-status",
			err: "decommission w3 (10.9.0.2): the agent on the machine 10.9.0.2 is the node w2 of the cluster, and the entry has the hostname w3 (nothing was changed for it)\n" +
				"  If this machine leaves, set hostname: w2 on its inventory.decommission entry. If another one leaves, correct the host"},
		"another server": {entry: config.DecommissionNode{NodeConfig: config.NodeConfig{Host: "10.9.0.2", Hostname: "s5"}}, role: "master",
			api: &fakeAPI{servers: []string{"s1", "s4", "s5"}, self: map[string]string{"s5": serverSelf}}, events: "connect s5, ask s5",
			err: "the agent on the machine 10.9.0.2 is the node s4 of the cluster, and the entry has the hostname s5 (nothing was changed for it)"},
		"the address as the name": {entry: config.DecommissionNode{NodeConfig: config.NodeConfig{Hostname: "10.9.0.2"}}, role: "client",
			api: &fakeAPI{self: map[string]string{"10.9.0.2": clientSelf}}, events: "connect 10.9.0.2, ask 10.9.0.2, drain-status",
			err: "is the node w2 of the cluster, and the entry has the hostname 10.9.0.2"},
		"no agent": {entry: config.DecommissionNode{NodeConfig: config.NodeConfig{Host: "10.9.0.2", Hostname: "w2"}}, role: "client",
			api: &fakeAPI{}, events: "connect w2, ask w2",
			err: "the agent on the machine 10.9.0.2 has to say whether it is the node w2 of the cluster, as the node was installed without a hostname: " +
				"/v1/agent/self: exit status 1: connect: connection refused (nothing was changed for it)\n" +
				"  Start the agent on the machine and apply again. If the node is gone for good, " + namelessBy},
		"an agent without a client": {entry: config.DecommissionNode{NodeConfig: config.NodeConfig{Host: "10.9.0.2", Hostname: "w2"}}, role: "client",
			api: &fakeAPI{self: map[string]string{"w2": serverSelf}}, events: "connect w2, ask w2", err: "it does not run a client (nothing was changed for it)"},
		"a machine without Norca": {entry: config.DecommissionNode{NodeConfig: config.NodeConfig{Host: "10.9.0.2", Hostname: "w2"}}, role: "client",
			api: &fakeAPI{noNorca: map[string]bool{"w2": true}}, events: "connect w2", err: "there is no Norca on the machine (nothing was changed for it)"},
		"no machine": {entry: config.DecommissionNode{NodeConfig: config.NodeConfig{Host: "10.9.0.2", Hostname: "w2"}}, role: "client",
			api: &fakeAPI{unreachable: map[string]bool{"w2": true}}, events: "connect w2",
			err: "i/o timeout\n  If the node is gone for good, " + namelessBy},
		"the machine of another cluster": {entry: config.DecommissionNode{NodeConfig: config.NodeConfig{Host: "10.9.0.2", Hostname: "w2"}}, role: "client",
			api: &fakeAPI{hcl: map[string]string{"w2": agentHCL("west", "")}}, events: "connect w2",
			err: "(nothing was changed for it)\n  If the node is gone for good, " + namelessBy},
	} {
		t.Run(name, func(t *testing.T) {
			inst := namelessNode(tt.role)
			if tt.api.clientNode != "" {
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
			if tt.err == "" && !hasToken(nodes[tt.entry.Hostname], "t0ken") {
				t.Error("the agent was asked without the token")
			}
			if left := inst.Nodes["10.9.0.2"] != nil || len(inst.Nodes) > 1; left != (tt.err != "") {
				t.Errorf("the list has the node: %t", left)
			}
			if tt.err == "" && r.installed.RemovedAs(&tt.entry.NodeConfig) == nil {
				t.Error("a later apply does not know that the node was removed")
			}
			if strings.Contains(out, "could not fully check") {
				t.Errorf("printed:\n%s", out)
			}
			if said := strings.Contains(out, "The cluster has other nodes with the name "+tt.entry.Hostname+" too: only the one of this machine leaves"); said != tt.api.twin {
				t.Errorf("printed:\n%s", out)
			}
		})
	}
}

// An apply that broke off after it stopped the agent cannot ask it again. The list has the name by
// then, unless another node of the cluster has it too.
func TestDecommission_NodeWithoutHostnameAgain(t *testing.T) {
	entry := config.DecommissionNode{NodeConfig: config.NodeConfig{Host: "10.9.0.2", Hostname: "w2"}}
	for _, twin := range []bool{false, true} {
		inst := namelessNode("client")
		plan := planWith([]string{"s1"}, nil, entry)
		api := &fakeAPI{twin: twin, self: map[string]string{"w2": clientSelf}, failUninstall: map[string]bool{"w2": true}}
		r, first, _ := decomRunner(t, plan, inst, api)
		if err := r.decommission(first, ""); err == nil || !strings.Contains(err.Error(), "uninstall from 10.9.0.2 failed") {
			t.Fatalf("got the error %v", err)
		}
		saved, err := r.store.LoadInstalled(plan.Metadata.Region)
		if err != nil {
			t.Fatal(err)
		}
		if renamed := saved.Nodes["w2"] != nil && saved.Nodes["w2"].Node.Hostname == "w2" && saved.Nodes["10.9.0.2"] == nil; renamed == twin {
			t.Errorf("another node of the name: %t, and the list has the node by its name: %t", twin, renamed)
		}
		api.failUninstall, api.events = nil, nil
		r, first, _ = decomRunner(t, plan, inst, api)
		err = r.decommission(first, "")
		if twin && (err == nil || !strings.Contains(err.Error(), "Start the agent")) || !twin && err != nil {
			t.Errorf("another node of the name: %t, and the second apply ends with %v", twin, err)
		}
		if got := strings.Join(api.events, ", "); twin && strings.Contains(got, "drain") {
			t.Errorf("events: %s", got)
		}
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
		"unreachable": {entry: config.DecommissionNode{NodeConfig: config.NodeConfig{Host: "10.9.0.2", Hostname: "w2"}, Unreachable: true},
			err: "decommission w2: the node 10.9.0.2 was installed without a hostname, so only the agent on its machine knows its name in the cluster, " +
				"and unreachable: true does not work for it. If the machine is gone for good, " + namelessBy},
		"unreachable, without a hostname": {entry: config.DecommissionNode{NodeConfig: config.NodeConfig{Host: "10.9.0.2"}, Unreachable: true},
			err: "unreachable: true does not work for it"},
		"only the host": {entry: config.DecommissionNode{NodeConfig: config.NodeConfig{Host: "10.9.0.2"}}, err: "hostname is required"},
		"both":          {entry: config.DecommissionNode{NodeConfig: config.NodeConfig{Host: "10.9.0.2", Hostname: "w2"}}, key: "10.9.0.2"},
		"a node of the name elsewhere": {entry: config.DecommissionNode{NodeConfig: config.NodeConfig{Host: "10.9.0.2", Hostname: "w3"}}, key: "w3",
			more: func(inst *state.Installed) {
				inst.Nodes["w3"] = installedWith(map[string]string{"w3": "client"}).Nodes["w3"]
			}},
		"the address of a node with another hostname": {entry: config.DecommissionNode{NodeConfig: config.NodeConfig{Host: "10.9.0.4", Hostname: "w2"}},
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
