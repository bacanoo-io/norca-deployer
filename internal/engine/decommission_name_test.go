// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A machine that is gone for good, and that the installed list does not have, is taken out of
// the cluster by its name. One that the cluster does not have either needs nothing.
func TestDecommission_UnlistedNodeThatIsGone(t *testing.T) {
	const (
		earlier = " was decommissioned earlier (the entry can be removed from the plan)"
		nowhere = "The cluster has no node old, so nothing is changed for it, and it counts as decommissioned"
	)
	gone := func(hostname, host, role string) config.DecommissionNode {
		return config.DecommissionNode{Hostname: hostname, Host: host, Role: role, Unreachable: true}
	}
	servers := func() *fakeAPI {
		return &fakeAPI{servers: []string{"s1", "s2", "s3"}, unreachable: map[string]bool{"s3": true}, clientNode: "c9"}
	}
	for _, tt := range []struct {
		name    string
		entry   config.DecommissionNode
		api     *fakeAPI
		events  string
		printed []string
		err     string
	}{
		{name: "a client", entry: gone("w2", "", ""), api: &fakeAPI{servers: []string{"s1"}},
			events: "drain, drain-status, gc, purge", printed: []string{"Decommissioning client w2...", "w2 purged from the cluster"}},
		{name: "a client with its address", entry: gone("w2", "10.0.0.9", config.RoleClient), api: &fakeAPI{servers: []string{"s1"}},
			events: "drain, drain-status, gc, purge", printed: []string{"Decommissioning client w2 (10.0.0.9)..."}},
		{name: "a server", entry: gone("s3", "", ""), api: servers(),
			events: "remove-peer s3, force-leave", printed: []string{"Decommissioning master s3...", "s3 removed from Raft and Serf"}},
		{name: "a server that Serf does not know", entry: gone("s3", "10.9.0.3", ""),
			api:    &fakeAPI{servers: []string{"s1", "s2", "s3"}, unreachable: map[string]bool{"s3": true}, notInSerf: map[string]bool{"s3": true}, clientNode: "c9"},
			events: "remove-peer s3, force-leave"},
		{name: "a server with a client", entry: gone("s3", "", ""),
			api:    &fakeAPI{servers: []string{"s1", "s2", "s3"}, unreachable: map[string]bool{"s3": true}, clientNode: "s3"},
			events: "drain, drain-status, gc, remove-peer s3, purge, force-leave"},
		{name: "the client of a server that left Raft", entry: gone("s3", "", config.RoleMaster),
			api:    &fakeAPI{servers: []string{"s1", "s2"}, clientNode: "s3"},
			events: "drain, drain-status, gc, purge"},
		{name: "not in the cluster", entry: gone("old", "", config.RoleClient), api: servers(), printed: []string{nowhere}},
		{name: "no hostname", entry: gone("", "10.9.0.3", ""),
			api:     &fakeAPI{servers: []string{"s1", "s2", "s3"}, unreachable: map[string]bool{"s3": true}, notInSerf: map[string]bool{"s3": true}},
			printed: []string{"10.9.0.3" + earlier}},
		{name: "not marked", entry: config.DecommissionNode{Hostname: "s3"}, api: servers(), printed: []string{"s3" + earlier}},
		{name: "another role", entry: gone("s3", "", config.RoleClient), api: servers(),
			err: "decommission s3: role client, but the cluster has a server of this name (nothing was changed for it). If that server is gone for good, set role: master"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, first, _ := decomRunner(t, planWith([]string{"s1"}, nil, tt.entry), installedWith(nil), tt.api)
			var err error
			out := captureStdout(t, func() { err = r.decommission(first, "") })
			if tt.err == "" && err != nil || tt.err != "" && (err == nil || err.Error() != tt.err) {
				t.Fatalf("err %v, want %q", err, tt.err)
			}
			if got := strings.Join(tt.api.events, ", "); got != tt.events {
				t.Errorf("events %q, want %q", got, tt.events)
			}
			for _, want := range tt.printed {
				if !strings.Contains(out, want) {
					t.Errorf("no %q in\n%s", want, out)
				}
			}
			if said := strings.Contains(out, earlier) || strings.Contains(out, nowhere); said != (tt.events == "" && tt.err == "") {
				t.Errorf("printed\n%s", out)
			}
			if strings.Contains(out, "not registered") { // the cluster was asked before
				t.Errorf("printed\n%s", out)
			}
		})
	}
}

// The clients go first, and a server that is gone goes before the servers that run: these need
// a quorum without it. The cluster is asked for all of them before the first one goes.
func TestDecommission_UnlistedAmongTheOthers(t *testing.T) {
	plan := func(role string) *config.DeploymentPlan {
		return planWith([]string{"s1", "s2"}, nil,
			config.DecommissionNode{Hostname: "s4"}, config.DecommissionNode{Hostname: "s3", Role: role, Unreachable: true}, config.DecommissionNode{Hostname: "w2"})
	}
	api := &fakeAPI{servers: []string{"s1", "s2", "s3", "s4"}, unreachable: map[string]bool{"s3": true}}
	r, first, _ := decomRunner(t, plan(""), installedWith(map[string]string{"s4": "master", "w2": "client"}), api)
	if err := r.decommission(first, ""); err != nil {
		t.Fatal(err)
	}
	at := func(event string) int { return slices.Index(api.events, event) }
	if at("purge") < 0 || at("purge") > at("remove-peer s3") || at("remove-peer s3") > at("connect s4") || at("left s4") < 0 {
		t.Errorf("events %q", api.events)
	}

	api = &fakeAPI{servers: []string{"s1", "s2", "s3", "s4"}, unreachable: map[string]bool{"s3": true}}
	r, first, _ = decomRunner(t, plan(config.RoleClient), installedWith(map[string]string{"s4": "master", "w2": "client"}), api)
	if err := r.decommission(first, ""); err == nil || len(api.events) > 0 {
		t.Errorf("err %v, events %q", err, api.events)
	}
}

// The cluster is asked with the management token.
func TestDecommission_UnlistedWithoutToken(t *testing.T) {
	for unreachable, want := range map[bool]string{true: "decommission needs the ACL management token", false: ""} {
		plan := planWith([]string{"s1"}, nil, config.DecommissionNode{Hostname: "w2", Unreachable: unreachable})
		plan.Security.ACL = &config.ACLConfig{Enabled: true}
		api := &fakeAPI{servers: []string{"s1"}}
		r, first, _ := decomRunner(t, plan, installedWith(nil), api)
		err := r.decommission(first, "")
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) || len(api.events) > 0 {
			t.Errorf("unreachable %t: err %v, events %q", unreachable, err, api.events)
		}
	}
}

// The report of the plan does not know what the cluster has.
func TestInventoryReport_UnlistedNodes(t *testing.T) {
	plan := loadPlan(t, strings.Replace(restartPendingPlan, "  masters:\n", "  decommission:\n    - {hostname: w2, unreachable: true}\n    - {hostname: w3}\n  masters:\n", 1))
	report, err := InventoryReport(plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []NodeStatus{
		{Key: "w2", Status: "decommission, if the cluster has it (not in the installed nodes)", Remove: true},
		{Key: "w3", Status: "decommissioned earlier (entry can be removed)"},
	}
	if got := report[1:]; !slices.Equal(got, want) {
		t.Errorf("got %+v", got)
	}
}

// A plan asks the cluster what it has under the name, as the apply does.
func TestPreview_UnlistedNodeThatIsGone(t *testing.T) {
	const (
		nodes = "GET /v1/nodes"
		raft  = "GET /v1/operator/raft/configuration"
		goes  = "delete node old: the apply takes it out of the cluster, and leaves the machine as it is (unreachable: true)"

		noNodes = answer200 + `[{"ID":"n1","Name":"c1","Status":"ready"}]`
		node    = answer200 + `[{"ID":"n1","Name":"c1","Status":"ready"},{"ID":"n2","Name":"old","Status":"down"}]`
		noPeer  = answer200 + `{"Servers":[{"ID":"i1","Node":"s1.eu","Address":"10.0.0.1:4647"}]}`
		peer    = answer200 + `{"Servers":[{"ID":"i1","Node":"s1.eu","Address":"10.0.0.1:4647"},{"ID":"i2","Node":"old.eu","Address":"10.0.0.8:4647"}]}`
	)
	noToken := func(t *testing.T, c *readCluster) {
		c.plan.Security.ACL.AutoBootstrap = false
		if err := os.Remove(filepath.Join(c.plan.BaseDir(), config.StateDirName, "management-token-eu")); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name        string
		entry       string
		nodes, raft string
		set         func(*testing.T, *readCluster)
		noServer    bool   // the first server is not reached
		want        string // "": the plan has no line
		role        string
	}{
		{name: "a client", nodes: node, raft: noPeer, want: goes, role: config.RoleClient},
		{name: "a server", nodes: noNodes, raft: peer, want: goes, role: config.RoleMaster},
		{name: "not in the cluster", nodes: noNodes, raft: noPeer},
		{name: "not marked", entry: "{hostname: old}", nodes: node, raft: peer},
		{name: "another role", entry: "{hostname: old, unreachable: true, role: client}", nodes: noNodes, raft: peer, role: config.RoleClient,
			want: "refused node old: an apply stops here: role client, but the cluster has a server of this name (nothing was changed for it). " +
				"If that server is gone for good, set role: master; the nodes of the plan are done by then"},
		{name: "a token without the right", nodes: "< HTTP/1.1 403 Forbidden\nPermission denied", raft: noPeer, role: config.RoleClient,
			want: "unknown node old: not compared: the token has no right node:read"},
		{name: "another right", nodes: noNodes, raft: "< HTTP/1.1 403 Forbidden\nPermission denied", role: config.RoleClient,
			want: "unknown node old: not compared: the token has no right operator:read"},
		{name: "a path that the servers do not know", nodes: noNodes, raft: "< HTTP/1.1 404 Not Found\nnot found", role: config.RoleClient,
			want: "unknown node old: not compared: the servers do not know /v1/operator/raft/configuration"},
		{name: "no server", noServer: true, role: config.RoleClient, want: "unknown node old: not compared: the first server s1 was not reached"},
		{name: "no token", nodes: node, raft: noPeer, set: noToken, role: config.RoleClient,
			want: "refused node old: an apply stops here: decommission needs the ACL management token (.norca-deployer/management-token-eu); the nodes of the plan are done by then"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.entry == "" {
				tt.entry = "{hostname: old, unreachable: true}"
			}
			c, f := leavingCluster(t, "", tt.entry)
			f.answers[nodes], f.answers[raft] = tt.nodes, tt.raft
			if tt.set != nil {
				tt.set(t, c)
			}
			r := c.runner()
			if tt.noServer {
				noRoute(r, "10.0.0.1")
			}
			res, err := r.Preview(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			got, role := "", ""
			for _, ch := range res.Cluster {
				if ch.Leaves != nil {
					got += ch.Kind + " " + ch.Name + ": " + ch.Detail
					role += ch.Leaves.Role
					if ch.Leaves.Key != "old" {
						t.Errorf("the line is about %q", ch.Leaves.Key)
					}
				}
			}
			if got != tt.want || role != tt.role {
				t.Errorf("got %q, role %q", got, role)
			}
			for _, call := range f.calls {
				if strings.HasPrefix(call, nodes) && call != nodes+"?filter=Name+%3D%3D+%22old%22" {
					t.Errorf("the plan asks for more nodes: %s", call)
				}
			}
		})
	}
}

// The lines of a plan have the order of the apply, whether the installed list has the nodes or
// not. An entry that does not fit the cluster stops the apply before the first of them.
func TestPreview_UnlistedAmongTheOthers(t *testing.T) {
	const c2, old = "{hostname: c2, unreachable: true}", "{hostname: old, unreachable: true}"
	for _, tt := range []struct {
		name, server string
		want         []string
	}{
		{"a server", "{hostname: s9, unreachable: true}", []string{"delete node old old client", "delete node c2 c2 client", "delete node s9 s9 master"}},
		{"another role", "{hostname: s9, unreachable: true, role: client}", []string{"refused node s9 s9 client", "delete node old old client", "delete node c2 c2 client"}},
	} {
		t.Run(tt.name, func(t *testing.T) { previewOrder(t, []string{c2, old, tt.server}, tt.want) })
	}
}

func previewOrder(t *testing.T, entries, want []string) {
	t.Helper()
	c, f := leavingCluster(t, leavingC2, entries...)
	f.answers["GET /v1/nodes"] = answer200 + `[{"ID":"n2","Name":"old","Status":"down"}]`
	f.answers["GET /v1/operator/raft/configuration"] = answer200 + `{"Servers":[{"ID":"i9","Node":"s9.eu","Address":"10.0.0.8:4647"}]}`
	res, err := c.runner().Preview(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, ch := range res.Cluster {
		if ch.Leaves != nil {
			got = append(got, ch.Kind+" "+ch.Name+" "+ch.Leaves.Key+" "+ch.Leaves.Role)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
