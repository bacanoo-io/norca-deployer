// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"slices"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// limitedStatus is a status with a limit, and how often each node was connected.
func (c *readCluster) limitedStatus(t *testing.T, limit ...string) (*StatusReport, map[string]int) {
	t.Helper()
	r := c.runner()
	r.Selection = selected(t, c.plan, limit...)
	connected := c.countConnections(r)
	return c.status(t, r), connected
}

const twoMoreClients = threeServers + "    - {host: 10.0.1.2, hostname: c2}\n    - {host: 10.0.1.3, hostname: c3}\n"

// Only the lines of the nodes and of their certificates are about the selected nodes. The
// servers are read all the same, as the other lines come from them.
func TestStatusLimit(t *testing.T) {
	c, _ := newStatusCluster(t, twoMoreClients)
	c.changeList(t, func(nodes map[string]*state.InstalledNode) {
		nodes["old"] = &state.InstalledNode{Role: config.RoleClient, Node: config.NodeConfig{Host: "10.0.1.9", Hostname: "old"}}
	})
	res, connected := c.limitedStatus(t, "c1", "s2")
	if got, want := linesOf(res.Nodes), []string{"ok s2: running, v0.2.0", "ok c1: running, v0.2.0"}; !slices.Equal(got, want) {
		t.Errorf("nodes %q, want %q", got, want)
	}
	var certs []string
	for _, l := range res.Certificates {
		certs = append(certs, l.Name)
	}
	if want := []string{"cluster CA", "node s2", "node c1"}; !slices.Equal(certs, want) {
		t.Errorf("certificates %q, want %q", certs, want)
	}
	if len(res.Servers) != 6 || len(res.Clients) != 3 || res.Level != LevelOK {
		t.Errorf("servers %q\nclients %q", linesOf(res.Servers), linesOf(res.Clients))
	}
	for host, want := range map[string]int{"10.0.0.1": 1, "10.0.0.2": 1, "10.0.0.3": 1, "10.0.1.1": 1, "10.0.1.2": 0, "10.0.1.3": 0} {
		if connected[host] != want {
			t.Errorf("%s was connected %d times, want %d", host, connected[host], want)
		}
	}
}

// What only a node could tell of itself is unknown when the limit leaves it out. It is no fault.
func TestStatusLimit_LeftOutClients(t *testing.T) {
	c, f := newStatusCluster(t, twoMoreClients)
	c.changeList(t, func(nodes map[string]*state.InstalledNode) { delete(nodes, "c3") })
	f.clients = slices.DeleteFunc(f.clients, func(n fakeClient) bool { return n.Name == "c3" })
	res, _ := c.limitedStatus(t, "c1")
	want := []string{"ok c1: ready, eligible", "ok c2: ready, eligible", "unknown c3: no apply has installed Norca here"}
	if got := linesOf(res.Clients); !slices.Equal(got, want) {
		t.Errorf("clients %q, want %q", got, want)
	}

	// Without a hostname and an IP address only the machine knows its name.
	c, f = newStatusCluster(t, dnsServers)
	f.dnsAnswers()
	res, _ = c.limitedStatus(t, "srv1.example.com")
	want = []string{"unknown work1.example.com: the plan has no hostname and no IP address for it, and with --limit it was not asked for its name"}
	if got := linesOf(res.Clients); !slices.Equal(got, want) {
		t.Errorf("clients %q, want %q", got, want)
	}
	want = []string{"ok w1: perhaps a node of the plan without a hostname, ready, eligible"}
	if got := linesOf(res.OtherNodes); !slices.Equal(got, want) {
		t.Errorf("other nodes %q, want %q", got, want)
	}
}
