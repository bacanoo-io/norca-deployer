// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/state"
)

// Which entry of Raft is which server of the plan.
func TestIsRaftServer(t *testing.T) {
	c := appliedCardCluster(t, serversPlan(3))
	r := c.runner()
	inst, err := state.OpenReadOnly(c.plan, nil).LoadInstalled("eu")
	if err != nil {
		t.Fatal(err)
	}
	r.installed = inst
	inst.Nodes["s1"].AgentAddress, inst.Nodes["s1"].ClusterAddress = "10.8.0.11", "10.8.0.12"
	inst.Nodes["s1"].Node.ClusterAddress = "10.8.0.13"
	n := &c.plan.Inventory.Masters[0]
	for _, tt := range []struct {
		name, addr string
		noName     bool // of the server in the plan
		want       bool
	}{
		{name: "s1.eu", addr: "10.9.9.9:4647", want: true},
		{name: "s1", addr: "10.9.9.9:4647", want: true},
		{name: "s1.us", addr: "10.8.0.1:4647"},
		{name: "s2.eu", addr: "10.8.0.1:4647"},
		{name: "(unknown)", addr: "10.8.0.1:4647", want: true},
		{name: "", addr: "[::ffff:10.8.0.1]:4647", want: true},
		{name: "(unknown)", addr: "10.8.0.11:4647", want: true},
		{name: "(unknown)", addr: "10.8.0.12:4647", want: true},
		{name: "(unknown)", addr: "10.8.0.13:4647", want: true},
		{name: "(unknown)", addr: "10.0.0.1:4647", want: true},
		{name: "(unknown)", addr: "10.8.0.2:4647"},
		{name: "(unknown)", addr: "server-1:4647"},
		{name: "machine-1.eu", addr: "10.8.0.1:4647", noName: true, want: true},
		{name: "machine-1.eu", addr: "10.8.0.2:4647", noName: true},
	} {
		node := *n
		if tt.noName {
			node.Hostname = ""
		}
		if got := r.isRaftServer(raftServer{Node: tt.name, Address: tt.addr}, &node); got != tt.want {
			t.Errorf("%q at %s, without a name in the plan %t: got %t", tt.name, tt.addr, tt.noName, got)
		}
	}
}
