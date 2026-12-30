// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// raftEntry is a server of the Raft configuration.
type raftEntry struct {
	host, addr string
	voter      bool
	asked      int       // how often somebody read the configuration since it has no vote
	since      time.Time // when it lost its vote
	late       int       // how many questions for the peers come before the leader adds it
	keeps      int       // how many questions come before the others give up this address, which its agent had before
	down       bool      // it does not run
}

// raftServers are servers whose addresses are on network cards, and that keep a leader by the
// rules of Norca. The others reach a server only if its agent started with the address that its
// card has now, and if the configuration of Raft has that address. A leader needs more than half
// of the voters. A server that comes back with another address gets a new entry, without a vote,
// and autopilot gives it the vote later.
type raftServers struct {
	mu      sync.Mutex
	hosts   map[string]*previewHost
	names   map[string]string // in Norca, by host
	cards   map[string]string // the address on the card, by host
	agents  map[string]string // the one with which the agent started
	entries []*raftEntry
	// next is the address that an agent takes at its next start. The machine has the one before too.
	next map[string]string
	// keeps is raftEntry.keeps of a server that comes back with another address. The servers listen
	// for RPC on all addresses then, so the old one works until the others give it up.
	keeps int
	// token is needed to read the configuration, "" for no ACLs.
	token string
	// stopped are the servers that stand still, with the questions for the members of Serf that come before
	// the others have them as failed. gives is that number at the stop.
	stopped map[string]int
	gives   int
	gone    string // the status that they have it with then, "" for failed
	// healthFails: nobody can read what autopilot knows.
	healthFails bool
	// votes says whether autopilot gives the vote to a server now.
	votes func(e *raftEntry) bool
	// late is raftEntry.late of a server that comes back, and slow is how many questions for the
	// leader it answers without one.
	late, slow int
	starting   map[string]int // what is left of slow, by host
	// events are the restarts of the servers, and what they cost.
	events []string
}

// newRaftServers has the servers of a plan for cardCluster after an apply.
func newRaftServers(t *testing.T, c *readCluster) *raftServers {
	t.Helper()
	fastPolls(t)
	f := &raftServers{hosts: c.hosts, names: map[string]string{}, cards: map[string]string{}, agents: map[string]string{},
		next: map[string]string{}, stopped: map[string]int{}, gives: 3, starting: map[string]int{}, votes: func(e *raftEntry) bool { return e.asked > 2 }}
	for _, m := range c.plan.Inventory.Masters {
		addr := m.Address() // the apply read those on cards
		f.names[m.Host], f.cards[m.Host], f.agents[m.Host] = m.Hostname+"."+c.plan.Metadata.Region, addr, addr
		f.entries = append(f.entries, &raftEntry{host: m.Host, addr: addr, voter: isVoter(&m)})
		h := c.hosts[m.Host]
		answerFirst(h, func(cmd string) (string, error, bool) { return f.answer(m.Host, h, cmd) })
	}
	// A run waits for what comes. A test in which it does not come sets it to 0.
	c.plan.Upgrade.HealthTimeout = 60
	return f
}

// fastPolls makes the time between two questions of a run short.
func fastPolls(t *testing.T) {
	t.Helper()
	old := healthPollInterval
	healthPollInterval = time.Millisecond
	t.Cleanup(func() { healthPollInterval = old })
}

// noPatience ends each wait of a run at its first look, for what does not come. The function that it
// returns gives the time back.
func noPatience(t *testing.T, c *readCluster) (patience func()) {
	t.Helper()
	vote, moved, health := voteTimeout, movedTimeout, c.plan.Upgrade.HealthTimeout
	patience = func() { voteTimeout, movedTimeout, c.plan.Upgrade.HealthTimeout = vote, moved, health }
	voteTimeout, movedTimeout, c.plan.Upgrade.HealthTimeout = 0, 0, 0
	t.Cleanup(patience)
	return patience
}

// move gives the card of a host another address. Its agent does not see it.
func (f *raftServers) move(host, addr string) {
	f.mu.Lock()
	f.cards[host] = addr
	f.mu.Unlock()
	hasCards(f.hosts[host], host+" eth0", addr+" wg0")
}

func (f *raftServers) entry(host string) *raftEntry {
	if i := slices.IndexFunc(f.entries, func(e *raftEntry) bool { return e.host == host }); i >= 0 {
		return f.entries[i]
	}
	return nil
}

// reached says whether the other servers reach a server.
func (f *raftServers) reached(host string) bool {
	e := f.entry(host)
	if _, stopped := f.stopped[host]; stopped {
		return false
	}
	return e != nil && !e.down && f.agents[host] == f.cards[host] && (e.addr == f.agents[host] || e.keeps > 0)
}

// leader says whether the voters have a leader when the server without does not run.
func (f *raftServers) leader(without string) bool {
	voters, up := 0, 0
	for _, e := range f.entries {
		if e.voter {
			voters++
			if e.host != without && f.reached(e.host) {
				up++
			}
		}
	}
	return up*2 > voters
}

func (f *raftServers) event(what, host string) {
	event := what + " " + host
	if f.leader("") && !f.leader(host) {
		event += ", no leader without it"
	}
	if slices.ContainsFunc(f.entries, func(e *raftEntry) bool { return e.late > 0 }) {
		event += ", not all are peers"
	}
	if slices.ContainsFunc(f.entries, func(e *raftEntry) bool { return e.host != host && e.keeps > 0 }) {
		event += ", an old address is a voter"
	}
	f.events = append(f.events, event)
}

func (f *raftServers) restart(host string) {
	left, stopped := f.stopped[host]
	if stopped {
		f.event("start", host)
	} else {
		f.event("restart", host)
	}
	delete(f.stopped, host)
	if next := f.next[host]; next != "" {
		f.cards[host] = next
	}
	f.agents[host], f.starting[host] = f.cards[host], f.slow
	switch e := f.entry(host); {
	case e != nil && e.addr == f.agents[host]:
	case e != nil && f.keeps > 0 && (!stopped || left > 0):
		e.keeps = f.keeps
	case f.leader(host):
		f.comesBack(host, e)
	}
}

// comesBack gives a server a new entry in place of e.
func (f *raftServers) comesBack(host string, e *raftEntry) {
	f.entries = slices.DeleteFunc(f.entries, func(o *raftEntry) bool { return o == e })
	f.entries = append(f.entries, &raftEntry{host: host, addr: f.agents[host], since: time.Now(), late: f.late})
}

// name is that of an entry in the answer of Norca, which finds it by the address of the server in
// Serf.
func (f *raftServers) name(e *raftEntry) string {
	if e.addr != f.agents[e.host] && e.keeps == 0 {
		return unknownRaftNode
	}
	return f.names[e.host]
}

func (f *raftServers) answer(host string, h *previewHost, cmd string) (string, error, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sees := f.leader("") && f.reached(host)
	refused := func(text string) (string, error, bool) { return text, errors.New("exit status 1"), true }
	for _, e := range slices.Clone(f.entries) {
		e.voter = e.voter || f.votes(e)
		if question := strings.Contains(cmd, "/v1/"); question && e.keeps > 0 {
			if e.keeps--; e.keeps == 0 {
				f.comesBack(e.host, e)
			}
		}
	}
	_, stopped := f.stopped[host]
	switch {
	case strings.Contains(cmd, "systemctl restart norca"):
		f.restart(host)
	case strings.Contains(cmd, "systemctl stop norca"):
		f.event("stop", host)
		f.stopped[host] = f.gives
	case stopped && (strings.HasPrefix(cmd, "systemctl is-active --quiet norca") || strings.Contains(cmd, "'operator' 'api'")):
		return refused("connection refused")
	case strings.Contains(cmd, membersPath):
		if env, _ := h.file(callFile(cmd, "env")); f.token != "" && !strings.Contains(string(env), "NORCA_TOKEN='"+f.token+"'") {
			return refused("< HTTP/1.1 403 Forbidden\nPermission denied")
		}
		var members []map[string]string
		for _, e := range f.entries {
			status := cmp.Or(f.gone, "failed")
			if left := f.stopped[e.host]; left > 0 {
				f.stopped[e.host], status = left-1, "alive"
			} else if f.reached(e.host) {
				status = "alive"
			}
			members = append(members, map[string]string{"Name": f.names[e.host], "Addr": e.addr, "Status": status})
		}
		out, _ := json.Marshal(map[string]any{"Members": members})
		return answer200 + string(out), nil, true
	case strings.Contains(cmd, "/v1/agent/health"), strings.Contains(cmd, "/v1/status/leader"):
		if f.starting[host] > 0 {
			f.starting[host]--
			sees = false
		}
		health := strings.Contains(cmd, "health")
		switch { // a server of Norca without a leader answers both with an error
		case !sees && health:
			return refused("< HTTP/1.1 500 Internal Server Error\n" + `{"server":{"ok":false,"message":"No cluster leader"}}`)
		case !sees:
			return refused("< HTTP/1.1 500 Internal Server Error\nNo cluster leader")
		case health:
			return answer200 + `{"server":{"ok":true,"message":"ok"}}`, nil, true
		}
		return answer200 + `"10.8.0.1:4647"`, nil, true
	case strings.Contains(cmd, "/v1/status/peers"):
		var addrs []string
		for _, e := range f.entries {
			if e.late > 0 {
				e.late--
				continue
			}
			addrs = append(addrs, e.addr+":4647")
		}
		out, _ := json.Marshal(addrs)
		return answer200 + string(out), nil, true
	case strings.Contains(cmd, "/v1/operator/raft/configuration"):
		env, _ := h.file(callFile(cmd, "env"))
		if f.token != "" && !strings.Contains(string(env), "NORCA_TOKEN='"+f.token+"'") {
			return refused("< HTTP/1.1 403 Forbidden\nPermission denied")
		}
		if !sees {
			return refused("< HTTP/1.1 500 Internal Server Error\nNo cluster leader")
		}
		var servers []map[string]any
		for _, e := range f.entries {
			e.asked++
			servers = append(servers, map[string]any{"ID": "id-" + e.host, "Node": f.name(e), "Address": e.addr + ":4647", "Voter": e.voter})
		}
		out, _ := json.Marshal(map[string]any{"Servers": servers})
		return answer200 + string(out), nil, true
	case strings.Contains(cmd, "/v1/operator/autopilot/health"):
		if f.healthFails {
			return refused("< HTTP/1.1 500 Internal Server Error\nrpc error")
		}
		var servers []map[string]any
		status := answer200
		for _, e := range f.entries {
			healthy := f.reached(e.host)
			if !healthy {
				status = "< HTTP/1.1 429 Too Many Requests\n"
			}
			servers = append(servers, map[string]any{"ID": "id-" + e.host, "Name": f.name(e), "Healthy": healthy, "Voter": e.voter})
		}
		out, _ := json.Marshal(map[string]any{"Servers": servers})
		return status + string(out), nil, true
	}
	return "", nil, false
}

// serversPlan has the servers and one client on their cards wg0.
func serversPlan(servers int) string {
	var b strings.Builder
	b.WriteString("metadata: {name: prod, region: eu}\nrelease: {version: v0.2.0}\nsecurity: {tls_enabled: true}\ninventory:\n  masters:\n")
	for i := range servers {
		fmt.Fprintf(&b, "    - {host: 10.0.0.%d, hostname: s%d, cluster_interface: wg0}\n", i+1, i+1)
	}
	b.WriteString("  clients:\n    - {host: 10.0.0.9, hostname: c1, cluster_interface: wg0}\n")
	return b.String()
}

// appliedRaftServers are servers after an apply of a plan.
func appliedRaftServers(t *testing.T, plan string) (*readCluster, *raftServers) {
	t.Helper()
	c := appliedCardCluster(t, plan)
	return c, newRaftServers(t, c)
}

// firstCards are servers after an apply of a plan without network cards. The plan names them now.
// The others reach a server with its host until it restarts.
func firstCards(t *testing.T, plan string) (*readCluster, *raftServers) {
	t.Helper()
	c, f := appliedRaftServers(t, plan)
	c.changeList(t, func(nodes map[string]*state.InstalledNode) {
		for _, e := range nodes {
			e.AgentAddress, e.ClusterAddress = "", ""
			e.Node.ClusterInterface = ""
		}
	})
	for _, e := range f.entries {
		f.next[e.host] = f.cards[e.host]
		e.addr, f.agents[e.host], f.cards[e.host] = e.host, e.host, e.host
		c.hosts[e.host].remove(agentConfig)
	}
	return c, f
}

// restartsOnly says that a run ended well and restarted these servers in this order, and that
// the others had a leader at each time.
func (f *raftServers) restartsOnly(t *testing.T, run *limitedRun, hosts ...string) {
	t.Helper()
	var want []string
	for _, host := range hosts {
		want = append(want, "restart "+host)
	}
	if run.err != nil || !slices.Equal(f.events, want) {
		t.Errorf("err = %v, events %q, want %q\n%s", run.err, f.events, want, run.out)
	}
	f.events = nil
}

// The agent of a server keeps the old address until its restart, and the others do not reach it
// there. So it sees no leader, and no other server may restart before it: it restarts first,
// wherever the plan has it. The next server restarts when it votes again, because the voters
// that are left are two of two until then.
func TestApply_MovedServerFirst(t *testing.T) {
	for _, moved := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
		t.Run(moved, func(t *testing.T) {
			c, f := appliedRaftServers(t, serversPlan(3))
			f.move(moved, "10.8.0.77")
			order := []string{moved}
			for _, host := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
				if host != moved {
					order = append(order, host)
				}
			}
			run := c.limitedApply(t, nil)
			f.restartsOnly(t, run, order...)
			if e := f.entry(moved); !e.voter || e.addr != "10.8.0.77" {
				t.Errorf("the server is in Raft as %+v", e)
			}
			if got := strings.Count(run.out, "] its address changed, waiting for its vote\n"); got != 1 {
				t.Errorf("%d lines tell of the wait:\n%s", got, run.out)
			}
			// Nothing is left, and nobody waits for a vote again.
			c.noLongerNew()
			if got := restarting(c.preview(t)); len(got) != 0 {
				t.Errorf("the next plan restarts %v", got)
			}
			c.hosts["10.0.0.2"].remove(agentConfig)
			run = c.limitedApply(t, nil)
			f.restartsOnly(t, run, "10.0.0.2")
			if strings.Contains(run.out, "its vote") {
				t.Errorf("the next apply waits for a vote:\n%s", run.out)
			}
		})
	}
}

// The others do not reach two servers of five, and autopilot took them out of Raft since. The others have a leader,
// so an apply brings both back: the one does not wait for the other to be healthy, and the
// number of peers is lower until both are there. One whose agent has the new address already,
// as its machine started again, comes after the others that nobody reaches.
func TestApply_TwoServersMoved(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(5))
	for i, host := range []string{"10.0.0.2", "10.0.0.3", "10.0.0.4"} {
		f.move(host, fmt.Sprintf("10.8.0.7%d", i))
	}
	f.entries = []*raftEntry{{host: "10.0.0.1", addr: "10.8.0.1", voter: true}, {host: "10.0.0.5", addr: "10.8.0.5", voter: true},
		{host: "10.0.0.2", addr: "10.8.0.70", voter: true}}
	f.agents["10.0.0.2"] = "10.8.0.70"
	run := c.limitedApply(t, nil)
	f.restartsOnly(t, run, "10.0.0.3", "10.0.0.4", "10.0.0.2", "10.0.0.1", "10.0.0.5")
	if len(f.entries) != 5 || slices.ContainsFunc(f.entries, func(e *raftEntry) bool { return !e.voter }) {
		t.Errorf("Raft has %d servers, want 5 voters", len(f.entries))
	}
}

// The number of peers is full again after the restart of the last server that nobody reached. A
// standby has no vote to wait for, so nothing else shows that the leader has not added it yet.
func TestApply_MovedServerIsPeerFirst(t *testing.T) {
	c, f := appliedRaftServers(t, strings.Replace(serversPlan(4), "hostname: s4,", "hostname: s4, server_settings: {role: standby},", 1))
	f.votes = func(*raftEntry) bool { return false }
	f.late, f.slow = 20, 2
	f.move("10.0.0.4", "10.8.0.74")
	f.restartsOnly(t, c.limitedApply(t, nil), "10.0.0.4", "10.0.0.1", "10.0.0.2", "10.0.0.3")

	// One that did not run is no server that nobody reaches: it starts with its new address.
	stopAgent(c.hosts["10.0.0.4"])
	f.move("10.0.0.4", "10.8.0.84")
	f.restartsOnly(t, c.limitedApply(t, nil), "10.0.0.4", "10.0.0.1", "10.0.0.2", "10.0.0.3")
}

// A server that did not run starts before one that nobody reaches restarts. Autopilot took the
// other one out of Raft, so the start does not wait until it is a peer.
func TestApply_StartBesideMovedServer(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(5))
	stopAgent(c.hosts["10.0.0.1"])
	f.move("10.0.0.3", "10.8.0.73")
	f.entries = slices.DeleteFunc(f.entries, func(e *raftEntry) bool { return e.host == "10.0.0.3" })
	f.restartsOnly(t, c.limitedApply(t, nil), "10.0.0.1", "10.0.0.3", "10.0.0.2", "10.0.0.4", "10.0.0.5")
}

// A run that leaves the moved server out cannot restart another one, and says which one it needs.
func TestApplyLimit_MovedServerLeftOut(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(3))
	f.move("10.0.0.2", "10.8.0.72")
	c.plan.Upgrade.HealthTimeout = 0
	run := c.limitedApply(t, nil, "s3")
	const want = "bring it back first\n  Its agent still has the address 10.8.0.2, and its network card has 10.8.0.72 now, so the others do not reach it. An apply that selects it restarts it first"
	if run.err == nil || !strings.Contains(run.err.Error(), "server [10.0.0.2] is not healthy") || !strings.Contains(run.err.Error(), want) {
		t.Errorf("err = %v", run.err)
	}
	c.plan.Upgrade.HealthTimeout = 60
	f.restartsOnly(t, c.limitedApply(t, nil, "s2"), "10.0.0.2")
}

// One server moved, and another one is not healthy. The stop names both, as the first can be the reason for the second.
func TestApply_OtherServerNotHealthyBesideMoved(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(3))
	f.move("10.0.0.1", "10.8.0.71")
	answerFirst(c.hosts["10.0.0.3"], func(cmd string) (string, error, bool) {
		return "connection refused", errors.New("exit status 1"), strings.Contains(cmd, "/v1/agent/health")
	})
	noPatience(t, c)
	run := c.limitedApply(t, nil)
	const want = "bring it back first\n  The agents of these servers still have the addresses from before, so the others do not reach them: s1 (10.8.0.1, and 10.8.0.71 now).\n" +
		"  If the others are not more than half, the cluster has no leader, and this run does not repair that: give their network cards the old addresses back"
	if run.err == nil || !strings.Contains(run.err.Error(), "server [10.0.0.3] is not healthy") || !strings.Contains(run.err.Error(), want) || len(f.events) > 0 {
		t.Errorf("err = %v, events %q", run.err, f.events)
	}
}

// Without its vote the run does not stop the next server. The next apply starts with the same
// server again, and goes on when it votes.
func TestApply_VoteDoesNotCome(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(3))
	f.move("10.0.0.2", "10.8.0.72")
	patience := noPatience(t, c)
	votes := f.votes
	f.votes = func(*raftEntry) bool { return false }
	run := c.limitedApply(t, nil)
	const want = "server [10.0.0.2] is healthy, but not a voter again after 0s: it has no vote yet.\n" +
		"  Its address changed from 10.8.0.2 to 10.8.0.72, so the others took it out of Raft and in again, and autopilot gives it the vote when it is stable. " +
		"Without it the restart of the next server could lose the quorum. " +
		"See `norca operator autopilot health`, and apply again (rolling restart stopped; the remaining servers were not restarted)"
	if run.err == nil || run.err.Error() != want {
		t.Errorf("err = %v\nwant  %s", run.err, want)
	}
	if want := []string{"restart 10.0.0.2"}; !slices.Equal(f.events, want) {
		t.Errorf("events %q, want %q", f.events, want)
	}
	f.events, f.votes = nil, votes
	patience()
	f.restartsOnly(t, c.limitedApply(t, nil), "10.0.0.2", "10.0.0.1", "10.0.0.3")
}

// The agent of a server has the address with which it started, also when the run stopped before the
// vote. So the server is cut off when its card gets the address from before back, and the next
// apply restarts it first.
func TestApply_CardGoesBack(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(3))
	f.move("10.0.0.2", "10.8.0.72")
	patience := noPatience(t, c)
	votes := f.votes
	f.votes = func(*raftEntry) bool { return false }
	if run := c.limitedApply(t, nil); run.err == nil || !strings.Contains(run.err.Error(), "not a voter again") {
		t.Fatalf("err = %v", run.err)
	}
	want := map[string]string{"s1": "10.8.0.1", "s2": "10.8.0.72", "s3": "10.8.0.3", "c1": "10.8.0.9"}
	if got := c.agentAddresses(t); !maps.Equal(got, want) {
		t.Errorf("the list has the agents with %v, want %v", got, want)
	}
	if there, err := c.hosts["10.0.0.2"].FileExists("/var/lib/norca-deployer/restart-pending"); err != nil || !there {
		t.Errorf("the restart marker is there: %t, %v", there, err)
	}
	f.events, f.votes = nil, votes
	patience()
	f.move("10.0.0.2", "10.8.0.2")
	f.restartsOnly(t, c.limitedApply(t, nil), "10.0.0.2", "10.0.0.1", "10.0.0.3")
	if e := f.entry("10.0.0.2"); !e.voter || e.addr != "10.8.0.2" {
		t.Errorf("the server is in Raft as %+v", e)
	}
}

// The servers of a stopped cluster start at the same time. If none is healthy in time, the list has
// the addresses with which they started all the same.
func TestApply_StoppedClusterMoved(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(3))
	for _, m := range c.plan.Inventory.Masters {
		stopAgent(c.hosts[m.Host])
	}
	f.move("10.0.0.2", "10.8.0.72")
	noPatience(t, c)
	f.slow = 1000
	run := c.limitedApply(t, func(r *Runner) { r.StartStoppedCluster = true })
	if run.err == nil || !strings.Contains(run.err.Error(), "node [10.0.0.1] not healthy after 0s") {
		t.Fatalf("err = %v\n%s", run.err, run.out)
	}
	if got := c.agentAddresses(t); got["s2"] != "10.8.0.72" {
		t.Errorf("the list has the agents with %v", got)
	}
}

// Two servers have each other's address now. The entry with the new address of the first one is still
// that of the other one, whose vote does not count for it.
func TestApply_ServersSwapAddresses(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(5))
	f.move("10.0.0.1", "10.8.0.2")
	f.move("10.0.0.2", "10.8.0.1")
	run := c.limitedApply(t, nil)
	f.restartsOnly(t, run, "10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4", "10.0.0.5")
	if got := strings.Count(run.out, "] its address changed, waiting for its vote\n"); got != 2 {
		t.Errorf("%d waits for a vote:\n%s", got, run.out)
	}
}

// Two of five servers have another address. An apply restarted the first one, and it was not healthy.
// The next apply restarts it again, although the other one is not healthy either.
func TestApply_MovedServerNotHealthy(t *testing.T) {
	for _, limit := range [][]string{nil, {"s2"}, {"s3"}} {
		t.Run(strings.Join(limit, ""), func(t *testing.T) {
			c, f := appliedRaftServers(t, serversPlan(5))
			f.move("10.0.0.2", "10.8.0.72")
			f.move("10.0.0.3", "10.8.0.73")
			patience := noPatience(t, c)
			f.starting["10.0.0.2"], f.slow = 1000, 1000
			if run := c.limitedApply(t, nil); run.err == nil || !strings.Contains(run.err.Error(), "node [10.0.0.2] not healthy after 0s: no leader elected yet") {
				t.Fatalf("err = %v", run.err)
			}
			f.restartsOnly(t, &limitedRun{}, "10.0.0.2")
			patience()
			f.slow = 0
			order := []string{"10.0.0.2", "10.0.0.3", "10.0.0.1", "10.0.0.4", "10.0.0.5"}
			switch {
			case limit == nil:
			case limit[0] == "s2":
				order = order[:1]
			default:
				order = order[1:2]
			}
			f.restartsOnly(t, c.limitedApply(t, nil, limit...), order...)
		})
	}
}

// Two servers whose restart is open, and which are not healthy, have their old addresses. So the others
// reach them, and none of them restarts while the other one is not healthy.
func TestApply_OpenRestartsWithoutMove(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(3))
	for _, host := range []string{"10.0.0.2", "10.0.0.3"} {
		c.hosts[host].files["/var/lib/norca-deployer/restart-pending"] = nil
		f.starting[host] = 1000
	}
	noPatience(t, c)
	run := c.limitedApply(t, nil)
	if run.err == nil || !strings.Contains(run.err.Error(), "server [10.0.0.3] is not healthy") || len(f.events) != 0 {
		t.Errorf("err = %v, events %q", run.err, f.events)
	}
}

// A server with another address gets its time, however short health_timeout is: the others have to
// give up the old address first. All other servers keep to health_timeout.
func TestApply_MovedServerGetsTime(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(3))
	c.plan.Upgrade.HealthTimeout = 0
	f.move("10.0.0.2", "10.8.0.72")
	f.slow = 5
	run := c.limitedApply(t, nil, "s2")
	f.restartsOnly(t, run, "10.0.0.2")
	const says = "    [10.0.0.2] its address changed: this can take two to three minutes, as the others have to give up the old one first\n"
	if strings.Count(run.out, says) != 1 {
		t.Errorf("want one line %q in\n%s", says, run.out)
	}
	run = c.limitedApply(t, nil, "s1")
	if run.err == nil || !strings.Contains(run.err.Error(), "node [10.0.0.1] not healthy after 0s: no leader elected yet") {
		t.Errorf("err = %v", run.err)
	}
	if strings.Contains(run.out, "its address") {
		t.Errorf("the address of the other server is the same:\n%s", run.out)
	}
}

// The machine of a server keeps its old address, and its agent answers there. So the server sees a
// leader at once, and the others know it with the old address until they give that up. The next
// server restarts after that, when the first one votes with the new address.
func TestApply_OldAddressStillAnswers(t *testing.T) {
	const token = "the-management-token"
	for _, tt := range []struct{ name, stored string }{{"the votes can be read", token}, {"nobody can read the votes", ""}} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := firstCards(t, strings.Replace(serversPlan(3), "tls_enabled: true", "tls_enabled: true, acl: {enabled: true}", 1))
			c.storeToken(t, tt.stored)
			f.token, f.keeps = token, 40
			if tt.stored == "" {
				shortVoteUnread(t)
				f.votes = func(e *raftEntry) bool { return e.addr != e.host && time.Since(e.since) > 30*time.Millisecond }
			}
			vote := voteTimeout
			t.Cleanup(func() { voteTimeout = vote })
			c.plan.Upgrade.HealthTimeout, voteTimeout = 0, 0 // a changed address has more time than these
			run := c.limitedApply(t, nil)
			f.restartsOnly(t, run, "10.0.0.1", "10.0.0.2", "10.0.0.3")
			for _, e := range f.entries {
				if e.addr == e.host {
					t.Errorf("Raft still has %+v", e)
				}
			}
		})
	}
}

// A script of the plan makes the card. The first apply does not find it and gives the servers the
// hosts of each other, so their agents have to answer there too: with Serf only on the card
// no server reaches another one. The next apply finds the card, and each address moves to it.
func TestApply_ScriptMakesTheCard(t *testing.T) {
	plan := strings.Replace(serversPlan(3), "inventory:", "network: {bind_address: 0.0.0.0, interface_prefix: wg}\ninventory:", 1)
	c := cardCluster(t, "yaml", strings.ReplaceAll(plan, ", cluster_interface: wg0", ""))
	for host, h := range c.hosts {
		hasCards(h, host+" eth0")
	}
	c.apply(t)
	const serfOnCard = "addresses {\n  serf = \"{{ GetAllInterfaces | "
	for host, h := range c.hosts {
		has(t, host, string(h.files[agentConfig]), []string{`"10.0.0.2:464`}, []string{serfOnCard})
	}
	f := newRaftServers(t, c)
	for host := range c.hosts {
		addr := strings.Replace(host, "10.0.0.", "10.8.0.", 1)
		hasCards(c.hosts[host], host+" eth0", addr+" wg0")
		f.next[host] = addr
	}
	f.keeps = 40
	f.restartsOnly(t, c.limitedApply(t, nil), "10.0.0.1", "10.0.0.2", "10.0.0.3")
	for host, h := range c.hosts {
		has(t, host, string(h.files[agentConfig]), []string{serfOnCard, `"10.8.0.2:464`}, []string{`"10.0.0.2:464`})
	}
	for _, e := range f.entries {
		if e.addr == e.host || !e.voter {
			t.Errorf("Raft has %+v", e)
		}
	}
}

// Two servers wait for the vote too. If both change their address at the same time, the leader is
// the only voter for ever: it cannot correct its own address in Raft, and nobody gets a vote.
func TestApply_TwoVotersMoveOneByOne(t *testing.T) {
	c, f := firstCards(t, serversPlan(2))
	f.keeps = 40
	run := c.limitedApply(t, nil)
	want := []string{"restart 10.0.0.1, no leader without it", "restart 10.0.0.2, no leader without it"}
	if run.err != nil || !slices.Equal(f.events, want) {
		t.Errorf("err = %v, events %q, want %q\n%s", run.err, f.events, want, run.out)
	}
	for _, e := range f.entries {
		if e.addr == e.host || !e.voter {
			t.Errorf("Raft has %+v", e)
		}
	}
}

// Without a card the plan has the address itself, and a changed one costs the vote too.
func TestApply_ClusterAddressMoved(t *testing.T) {
	plan := serversPlan(3)
	for i := range 3 {
		plan = strings.Replace(plan, "cluster_interface: wg0", fmt.Sprintf("cluster_address: 10.8.0.%d", i+1), 1)
	}
	c, f := appliedRaftServers(t, plan)
	c.plan.Upgrade.HealthTimeout = 0 // each server gets its time all the same
	hasCards(c.hosts["10.0.0.2"], "10.8.0.2 wg0", "10.8.0.72 wg0")
	for _, address := range []string{"10.8.0.72", "::ffff:10.8.0.82"} {
		c.plan.Inventory.Masters[1].ClusterAddress = address
		f.next["10.0.0.2"] = strings.TrimPrefix(address, "::ffff:")
		run := c.limitedApply(t, nil)
		f.restartsOnly(t, run, "10.0.0.1", "10.0.0.2", "10.0.0.3")
		if strings.Count(run.out, "] its address changed, waiting for its vote\n") != 1 || !strings.Contains(run.out, "[10.0.0.2] its address changed: ") {
			t.Errorf("%s: the output\n%s", address, run.out)
		}
	}
}

// A server that got another address in the plan and no vote in time is the first one of the next apply too.
func TestApply_ClusterAddressMovedAgain(t *testing.T) {
	for _, tt := range []struct{ limit, first, again []string }{
		{nil, []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}, []string{"10.0.0.3", "10.0.0.1", "10.0.0.2"}},
		{[]string{"s2", "s3"}, []string{"10.0.0.2", "10.0.0.3"}, []string{"10.0.0.3", "10.0.0.2"}},
	} {
		t.Run(strings.Join(tt.limit, " "), func(t *testing.T) {
			c, f := appliedRaftServers(t, strings.Replace(addressPlan(3), "network: {bind_address: 0.0.0.0}\n", "", 1))
			c.plan.Inventory.Masters[2].ClusterAddress, f.next["10.0.0.3"] = "10.8.0.73", "10.8.0.73"
			force := func(r *Runner) { r.ForceRestart = true }
			patience, votes := noPatience(t, c), f.votes
			f.votes = func(*raftEntry) bool { return false }
			if run := c.limitedApply(t, force, tt.limit...); run.err == nil || !strings.Contains(run.err.Error(), "server [10.0.0.3] is healthy, but not a voter again") {
				t.Fatalf("err = %v", run.err)
			}
			f.restartsOnly(t, &limitedRun{}, tt.first...)
			f.votes = votes
			patience()
			f.restartsOnly(t, c.limitedApply(t, force, tt.limit...), tt.again...)
		})
	}
}

// addressPlan are servers with their addresses in the plan, and agents that listen on all addresses.
func addressPlan(servers int) string {
	plan := strings.Replace(serversPlan(servers), "inventory:", "network: {bind_address: 0.0.0.0}\ninventory:", 1)
	for i := range servers {
		plan = strings.Replace(plan, "cluster_interface: wg0", fmt.Sprintf("cluster_address: 10.8.0.%d", i+1), 1)
	}
	return plan
}

// behindNAT takes the hosts from the cards of the machines: their provider leads each host to the address
// on the card.
func (c *readCluster) behindNAT() {
	for host, h := range c.hosts {
		hasCards(h, strings.Replace(host, "10.0.0.", "10.8.0.", 1)+" wg0")
	}
}

const forEver = 1 << 30

// The old address of a server leads to its new agent, so the others would never give it up. The agent
// stands still until they do. The other servers keep a leader, and none of them stops in that time.
func TestApply_OldAddressAnswersForEver(t *testing.T) {
	const token = "the-management-token"
	onAll := func(plan string) string {
		return strings.Replace(plan, "inventory:", "network: {bind_address: 0.0.0.0}\ninventory:", 1)
	}
	one := func(host string) []string { return []string{"stop " + host, "start " + host} }
	all := slices.Concat(one("10.0.0.1"), one("10.0.0.2"), one("10.0.0.3"))
	for _, tt := range []struct {
		name, plan string
		cards      bool   // the plan names the cards for the first time, and the machines are behind NAT
		address    string // the new one of s2 in the plan
		stored     string // the token, of a cluster with ACLs
		limit      []string
		want       []string
		says       string
	}{
		{name: "the first cards behind NAT", plan: serversPlan(3), cards: true, want: all, says: "[10.0.0.1] its agent stands still: the others would keep its address from before (10.0.0.1). It starts when they gave that up, after 120s at most\n"},
		{name: "the same, and agents on all addresses", plan: onAll(serversPlan(3)), cards: true, want: all},
		{name: "with the stored token", plan: serversPlan(3), cards: true, stored: token, want: all},
		{name: "agents on all addresses without a card", plan: addressPlan(3), address: "10.8.0.72",
			want: slices.Concat([]string{"restart 10.0.0.1"}, one("10.0.0.2"), []string{"restart 10.0.0.3"}), says: "[10.0.0.2] its agent stands still: the others would keep its address from before (10.8.0.2). "},
		{name: "a run about one server", plan: addressPlan(3), address: "10.8.0.72", limit: []string{"s2"}, want: one("10.0.0.2")},
		{name: "nobody can read what the others know", plan: addressPlan(3), address: "10.8.0.72", stored: "another-token",
			want: slices.Concat([]string{"restart 10.0.0.1"}, one("10.0.0.2"), []string{"restart 10.0.0.3"}), says: "(10.8.0.2)"},
		{name: "how long it takes then", plan: addressPlan(3), address: "10.8.0.72", stored: "another-token", limit: []string{"s2"}, want: one("10.0.0.2"),
			says: "It starts after 0s, as the run cannot read when they gave that up (the servers refuse the stored token)\n"},
		{name: "a server that is a client too", plan: strings.Replace(addressPlan(3), "hostname: s2,", "hostname: s2, client_settings: {},", 1), address: "10.8.0.72", limit: []string{"s2"},
			want: one("10.0.0.2"), says: "at most. Norca can move the allocations of its client in that time\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plan := tt.plan
			if tt.stored != "" {
				plan = strings.Replace(plan, "tls_enabled: true", "tls_enabled: true, acl: {enabled: true}", 1)
			}
			var c *readCluster
			var f *raftServers
			if tt.cards {
				c, f = firstCards(t, plan)
				c.behindNAT()
			} else {
				c, f = appliedRaftServers(t, plan)
				c.plan.Inventory.Masters[1].ClusterAddress, f.next["10.0.0.2"] = tt.address, tt.address
			}
			if tt.stored != "" {
				f.token = token
				c.storeToken(t, tt.stored)
				if tt.stored != token {
					shortVoteUnread(t)
					shortGone(t)
					f.gives = 0
					f.votes = func(e *raftEntry) bool { return time.Since(e.since) > 30*time.Millisecond }
				}
			}
			f.keeps = forEver
			run := c.limitedApply(t, nil, tt.limit...)
			if run.err != nil || !slices.Equal(f.events, tt.want) {
				t.Errorf("err = %v, events %q, want %q\n%s", run.err, f.events, tt.want, run.out)
			}
			if !strings.Contains(run.out, tt.says) || strings.Contains(run.out, token) {
				t.Errorf("want %q in\n%s", tt.says, run.out)
			}
			for _, e := range f.entries {
				if (e.addr == e.host || e.host == "10.0.0.2" && e.addr == "10.8.0.2" && !tt.cards) || !e.voter {
					t.Errorf("Raft has %+v", e)
				}
			}
			// Nobody stands still again.
			if f.events = nil; tt.limit == nil {
				c.limitedApply(t, func(r *Runner) { r.ForceRestart = true })
				f.restartsOnly(t, &limitedRun{}, "10.0.0.1", "10.0.0.2", "10.0.0.3")
			}
		})
	}
}

// shortGone makes the longest time for which an agent stands still short.
func shortGone(t *testing.T) {
	t.Helper()
	old := goneTimeout
	goneTimeout = 50 * time.Millisecond
	t.Cleanup(func() { goneTimeout = old })
}

// The first interrupt lets the run finish the server that stands still. The second one ends the wait.
// Then the next apply starts this server first, although the plan has it last, and the marker of its
// restart is there.
func TestApply_InterruptedWhileServerStandsStill(t *testing.T) {
	c, f := appliedRaftServers(t, addressPlan(3))
	c.plan.Inventory.Masters[2].ClusterAddress, f.next["10.0.0.3"] = "10.8.0.73", "10.8.0.73"
	f.keeps = forEver
	until := func(interrupts int, host string) *limitedRun {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		abort, second := context.WithCancel(t.Context())
		defer second()
		return c.limitedApplyUntil(ctx, t, func(r *Runner) {
			r.Abort = abort
			r.Out = lineReader(func(p []byte) (int, error) {
				if strings.Contains(string(p), "["+host+"] its agent stands still") {
					if cancel(); interrupts > 1 {
						second()
					}
				}
				return os.Stdout.Write(p)
			})
		}, "s3")
	}
	f.gives = forEver
	run := until(2, "10.0.0.3")
	const want = "node [10.0.0.3]: its agent stands still, and waiting for the others to give up its address from before aborted: context canceled. " +
		"The next apply starts it before it restarts another server"
	if run.err == nil || !strings.HasPrefix(run.err.Error(), want) || !slices.Equal(f.events, []string{"stop 10.0.0.3"}) {
		t.Fatalf("err = %v\nwant  %s\nevents %q", run.err, want, f.events)
	}
	if there, err := c.hosts["10.0.0.3"].FileExists("/var/lib/norca-deployer/restart-pending"); err != nil || !there {
		t.Errorf("the restart marker is there: %t, %v", there, err)
	}
	// A run that leaves it out does not touch another one.
	f.events = nil
	run = c.limitedApply(t, func(r *Runner) { r.ForceRestart, c.plan.Upgrade.HealthTimeout = true, 0 }, "s1")
	const hint = "bring it back first\n  An earlier apply stopped before it started its agent. An apply that selects it starts it first"
	if run.err == nil || !strings.Contains(run.err.Error(), "server [10.0.0.3] is not healthy") || !strings.Contains(run.err.Error(), hint) || len(f.events) != 0 {
		t.Errorf("err = %v, events %q", run.err, f.events)
	}
	c.plan.Upgrade.HealthTimeout = 60
	// The next one comes before the others gave up the old address, so it waits as well.
	f.events, f.stopped["10.0.0.3"] = nil, 5
	run = c.limitedApply(t, func(r *Runner) { r.ForceRestart = true })
	if want := []string{"start 10.0.0.3", "restart 10.0.0.1", "restart 10.0.0.2"}; run.err != nil || !slices.Equal(f.events, want) {
		t.Errorf("err = %v, events %q, want %q\n%s", run.err, f.events, want, run.out)
	}

	c.plan.Inventory.Masters[2].ClusterAddress, f.next["10.0.0.3"] = "10.8.0.83", "10.8.0.83"
	f.events, f.gives = nil, 3
	run = until(1, "10.0.0.3")
	if want := []string{"stop 10.0.0.3", "start 10.0.0.3"}; !slices.Equal(f.events, want) || !f.entry("10.0.0.3").voter {
		t.Errorf("err = %v, events %q, want %q\n%s", run.err, f.events, want, run.out)
	}
}

// The marker of the restart is there before the agent stops, so that a run that ends at any time after the
// stop leaves it to the next one.
func TestApply_MarkedBeforeServerStandsStill(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(3))
	c.behindNAT()
	h := c.hosts["10.0.0.2"]
	hasCards(h, "10.8.0.72 wg0")
	f.next["10.0.0.2"], f.keeps = "10.8.0.72", forEver
	marked := false
	answerFirst(h, func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "systemctl stop norca") {
			_, marked = h.file("/var/lib/norca-deployer/restart-pending")
		}
		return "", nil, false
	})
	run := c.limitedApply(t, nil, "s2")
	if run.err != nil || !marked || !slices.Equal(f.events, []string{"stop 10.0.0.2", "start 10.0.0.2"}) {
		t.Errorf("err = %v, marked: %t, events %q\n%s", run.err, marked, f.events, run.out)
	}
}

// With fewer than three voters the others are no majority, so nobody is the leader while a voter stands still.
func TestApply_NoLeaderWhileServerStandsStill(t *testing.T) {
	const says = ". The cluster has no leader in that time"
	standby := func(plan, name string) string {
		return strings.Replace(plan, "hostname: "+name+",", "hostname: "+name+", server_settings: {role: standby},", 1)
	}
	for _, tt := range []struct {
		name, plan string
		leaderless bool
	}{
		{"two voters", addressPlan(2), true},
		{"one voter and a standby", standby(addressPlan(2), "s1"), true},
		{"the standby of one voter", standby(addressPlan(2), "s2"), false},
		{"three voters", addressPlan(3), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := appliedRaftServers(t, tt.plan)
			noPatience(t, c)
			shortGone(t)
			c.plan.Inventory.Masters[1].ClusterAddress, f.next["10.0.0.2"] = "10.8.0.72", "10.8.0.72"
			run := c.limitedApply(t, nil)
			if !strings.Contains(run.out, "[10.0.0.2] its agent stands still") || strings.Contains(run.out, says) != tt.leaderless {
				t.Errorf("err = %v, want that it says %q: %t\n%s", run.err, says, tt.leaderless, run.out)
			}
		})
	}
}

// The stop of an agent fails, or its start after the others gave the old address up. The error says that the
// agent does not run, and the next apply starts it before it restarts another server.
func TestApply_ServerLeftStandingStill(t *testing.T) {
	for _, tt := range []struct{ command, want string }{
		{"systemctl restart norca", ". Its agent stands still. The next apply starts it before it restarts another server"},
		{"systemctl stop norca", ". Its agent can stand still now. The next apply starts it before it restarts another server"},
	} {
		t.Run(tt.command, func(t *testing.T) {
			c, f := appliedRaftServers(t, addressPlan(3))
			c.plan.Inventory.Masters[1].ClusterAddress, f.next["10.0.0.2"] = "10.8.0.72", "10.8.0.72"
			f.keeps = forEver
			broken := true
			answerFirst(c.hosts["10.0.0.2"], func(cmd string) (string, error, bool) {
				if !broken || !strings.Contains(cmd, tt.command) {
					return "", nil, false
				}
				if strings.Contains(cmd, "stop") { // the answer is lost
					f.mu.Lock()
					defer f.mu.Unlock()
					f.event("stop", "10.0.0.2")
					f.stopped["10.0.0.2"] = 3
				}
				return "", errors.New("the connection is lost"), true
			})
			run := c.limitedApply(t, nil, "s2")
			if run.err == nil || !strings.Contains(run.err.Error(), "the connection is lost") || !strings.HasSuffix(run.err.Error(), tt.want) || !slices.Equal(f.events, []string{"stop 10.0.0.2"}) {
				t.Errorf("err = %v\nwant  %s\nevents %q", run.err, tt.want, f.events)
			}
			broken, f.events = false, nil
			run = c.limitedApply(t, nil)
			if want := []string{"start 10.0.0.2", "restart 10.0.0.1", "restart 10.0.0.3"}; run.err != nil || !slices.Equal(f.events, want) {
				t.Errorf("err = %v, events %q, want %q", run.err, f.events, want)
			}
		})
	}
}

// A start that fails without a stop before says nothing of an agent that stands still.
func TestApply_RestartFails(t *testing.T) {
	c, _ := appliedRaftServers(t, serversPlan(3))
	c.hosts["10.0.0.1"].remove(agentConfig)
	answerFirst(c.hosts["10.0.0.1"], func(cmd string) (string, error, bool) {
		return "", errors.New("the connection is lost"), strings.Contains(cmd, "systemctl restart norca")
	})
	if run := c.limitedApply(t, nil, "s1"); run.err == nil || !strings.Contains(run.err.Error(), "the connection is lost") || strings.Contains(run.err.Error(), "still") {
		t.Errorf("err = %v", run.err)
	}
}

// The only server has nobody who could keep its old address.
func TestApply_OnlyServerDoesNotStandStill(t *testing.T) {
	plan := strings.Replace(addressPlan(1), "tls_enabled: true", "tls_enabled: true, acl: {enabled: true}", 1)
	c, f := appliedRaftServers(t, plan)
	f.token = "the-management-token"
	c.storeToken(t, "")
	shortGone(t)
	noPatience(t, c)
	c.plan.Inventory.Masters[0].ClusterAddress, f.next["10.0.0.1"] = "10.8.0.71", "10.8.0.71"
	run := c.limitedApply(t, nil)
	if len(f.events) != 1 || !strings.HasPrefix(f.events[0], "restart 10.0.0.1") {
		t.Errorf("err = %v, events %q\n%s", run.err, f.events, run.out)
	}
}

// The only other server did not run before, and the run started it. It knows the old address too.
func TestApply_StandsStillForStartedServer(t *testing.T) {
	c, f := appliedRaftServers(t, addressPlan(2))
	stopAgent(c.hosts["10.0.0.1"])
	noPatience(t, c) // the fake gives two servers no leader without one of them
	c.plan.Inventory.Masters[1].ClusterAddress, f.next["10.0.0.2"] = "10.8.0.72", "10.8.0.72"
	run := c.limitedApply(t, nil)
	if !slices.ContainsFunc(f.events, func(e string) bool { return strings.HasPrefix(e, "stop 10.0.0.2") }) {
		t.Errorf("err = %v, events %q\n%s", run.err, f.events, run.out)
	}
}

// Two servers do not run, and the first one starts with another address. Only the third one can tell what the
// others know.
func TestApply_StoppedServerStandsStill(t *testing.T) {
	c, f := appliedRaftServers(t, addressPlan(3))
	stopAgent(c.hosts["10.0.0.1"])
	stopAgent(c.hosts["10.0.0.2"])
	answerFirst(c.hosts["10.0.0.2"], func(cmd string) (string, error, bool) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.events) < 2 && strings.Contains(cmd, membersPath) {
			return "connection refused", errors.New("exit status 1"), true
		}
		return "", nil, false
	})
	f.stopped["10.0.0.1"] = 3
	c.plan.Inventory.Masters[0].ClusterAddress, f.next["10.0.0.1"] = "10.8.0.71", "10.8.0.71"
	run := c.limitedApply(t, nil)
	const want = "[10.0.0.1] its agent stands still: the others would keep its address from before (10.8.0.1). "
	if run.err != nil || len(f.events) == 0 || f.events[0] != "start 10.0.0.1" || !strings.Contains(run.out, want) {
		t.Errorf("err = %v, events %q, want %q in\n%s", run.err, f.events, want, run.out)
	}
}

// The servers no longer accept the token while the agent stands still, so nobody can tell when the others gave the
// old address up. The agent stands still for the whole time.
func TestApply_TokenRefusedWhileServerStandsStill(t *testing.T) {
	const token = "the-management-token"
	c, f := appliedRaftServers(t, strings.Replace(addressPlan(3), "tls_enabled: true", "tls_enabled: true, acl: {enabled: true}", 1))
	f.token = token
	c.storeToken(t, token)
	shortGone(t)
	shortVoteUnread(t)
	noPatience(t, c)
	c.plan.Inventory.Masters[1].ClusterAddress, f.next["10.0.0.2"] = "10.8.0.72", "10.8.0.72"
	var stopped time.Time
	var stood time.Duration
	answerFirst(c.hosts["10.0.0.2"], func(cmd string) (string, error, bool) {
		switch {
		case strings.Contains(cmd, "systemctl stop norca"):
			stopped = time.Now()
			f.mu.Lock()
			f.token = "another-token"
			f.mu.Unlock()
		case strings.Contains(cmd, "systemctl restart norca"):
			stood = time.Since(stopped)
		}
		return "", nil, false
	})
	run := c.limitedApply(t, nil, "s2")
	if stopped.IsZero() || stood < goneTimeout {
		t.Errorf("err = %v, it stood still for %s, want at least %s\n%s", run.err, stood, goneTimeout, run.out)
	}
	if strings.Contains(run.out, "did not give up its address from before") {
		t.Errorf("the run says what it cannot know:\n%s", run.out)
	}
}

// The others do not give up the old address in time. The agent does not stand still for ever, and the run
// stops at this server.
func TestApply_OldAddressNotGivenUp(t *testing.T) {
	c, f := appliedRaftServers(t, addressPlan(3))
	c.plan.Inventory.Masters[0].ClusterAddress, f.next["10.0.0.1"] = "10.8.0.71", "10.8.0.71"
	f.keeps, f.gives = forEver, forEver
	shortGone(t)
	noPatience(t, c)
	run := c.limitedApply(t, nil)
	if run.err == nil || !strings.Contains(run.err.Error(), "server [10.0.0.1] is healthy, but not a voter again") || !slices.Equal(f.events, []string{"stop 10.0.0.1", "start 10.0.0.1"}) {
		t.Errorf("err = %v, events %q", run.err, f.events)
	}
	if want := "    [WARN] [10.0.0.1] the others did not give up its address from before (they have 10.8.0.1): it starts all the same\n"; !strings.Contains(run.out, want) {
		t.Errorf("want %q in\n%s", want, run.out)
	}
}

// withoutHostname takes the hostname of a server out of the plan, and out of the one before.
func (c *readCluster) withoutHostname(t *testing.T, i int) {
	t.Helper()
	m := &c.plan.Inventory.Masters[i]
	c.changeList(t, func(nodes map[string]*state.InstalledNode) {
		e := nodes[m.Hostname]
		delete(nodes, m.Hostname)
		e.Node.Hostname = ""
		nodes[m.Host] = e
	})
	m.Hostname = ""
}

// Whose agent has to stand still before it starts with another address.
func TestLeaveOldAddress(t *testing.T) {
	for _, tt := range []struct {
		name, bind, address string
		card                bool
		nat                 bool // the machine does not have the old address
		unread              bool // a token is missing
		change              func(c *readCluster, f *raftServers)
		stopped             bool // it does not run, and the others have it with its old address
		stands              bool // it stands still
	}{
		{name: "all addresses", bind: "0.0.0.0", address: "10.8.0.72", stands: true},
		{name: "all IPv6 addresses", bind: "'::'", address: "10.8.0.72", stands: true},
		{name: "a template", bind: "'{{ GetPrivateIP }}'", address: "10.8.0.72", stands: true},
		{name: "the old address itself", bind: "10.8.0.2", address: "10.8.0.72", stands: true},
		{name: "another address, and the machine has the old one", bind: "10.8.0.72", address: "10.8.0.72"},
		{name: "the new address, and the machine has the old one", address: "10.8.0.72"},
		{name: "the new address behind NAT", address: "10.8.0.72", nat: true, stands: true},
		{name: "a card, and the machine has the old address", bind: "0.0.0.0", card: true},
		{name: "a card behind NAT", bind: "0.0.0.0", card: true, nat: true, stands: true},
		{name: "a name", address: "server-2.example.com", stands: true},
		{name: "the cards cannot be read", address: "10.8.0.72", change: func(c *readCluster, _ *raftServers) {
			answerFirst(c.hosts["10.0.0.2"], func(cmd string) (string, error, bool) {
				return "", errors.New("exit status 1"), cmd == linuxCards
			})
		}, stands: true},

		{name: "the same address in another form", bind: "0.0.0.0", address: "::ffff:10.8.0.2"},
		{name: "the others have the new one already", bind: "0.0.0.0", address: "10.8.0.72", change: func(_ *readCluster, f *raftServers) {
			f.entry("10.0.0.2").addr, f.agents["10.0.0.2"], f.cards["10.0.0.2"] = "10.8.0.72", "10.8.0.72", "10.8.0.72"
		}},
		{name: "the others have it as failed", bind: "0.0.0.0", address: "10.8.0.72", change: func(_ *readCluster, f *raftServers) {
			f.cards["10.0.0.2"] = "10.8.0.72"
		}},
		{name: "the others have it as one that left", bind: "0.0.0.0", address: "10.8.0.72", change: func(_ *readCluster, f *raftServers) {
			f.cards["10.0.0.2"], f.gone = "10.8.0.72", "left"
		}},
		{name: "a new server in its place", bind: "0.0.0.0", address: "10.8.0.72", change: func(c *readCluster, _ *raftServers) {
			c.changeList(t, func(nodes map[string]*state.InstalledNode) { delete(nodes, "s2") })
		}},

		{name: "the plan has no hostname", bind: "0.0.0.0", address: "10.8.0.72", stands: true, change: func(c *readCluster, _ *raftServers) {
			c.withoutHostname(t, 1)
		}},
		{name: "the same, and the others have an address that nobody knows", bind: "0.0.0.0", address: "10.8.0.72", stands: true, change: func(c *readCluster, f *raftServers) {
			c.withoutHostname(t, 1)
			f.entry("10.0.0.2").addr, f.agents["10.0.0.2"], f.cards["10.0.0.2"] = "10.8.0.99", "10.8.0.99", "10.8.0.99"
		}},

		{name: "unread", bind: "0.0.0.0", address: "10.8.0.72", unread: true, stands: true},
		{name: "unread, and the machine has the old address", address: "10.8.0.72", unread: true},
		{name: "unread, and Raft has the new address", bind: "0.0.0.0", address: "10.8.0.72", unread: true, change: func(_ *readCluster, f *raftServers) {
			f.entry("10.0.0.2").addr, f.agents["10.0.0.2"], f.cards["10.0.0.2"] = "10.8.0.72", "10.8.0.72", "10.8.0.72"
		}},
		{name: "it does not run", bind: "0.0.0.0", address: "10.8.0.72", stopped: true, stands: true},
		{name: "unread, and it does not run", bind: "0.0.0.0", address: "10.8.0.72", unread: true, stopped: true},
		{name: "unread, and an earlier apply stopped it", bind: "0.0.0.0", address: "10.8.0.72", unread: true, stopped: true, stands: true, change: func(c *readCluster, _ *raftServers) {
			c.hosts["10.0.0.2"].files["/var/lib/norca-deployer/restart-pending"] = nil
		}},
		{name: "unread, and it has this address since an apply before", bind: "0.0.0.0", address: "10.8.0.2", unread: true, change: func(c *readCluster, _ *raftServers) {
			c.changeList(t, func(nodes map[string]*state.InstalledNode) { nodes["s2"].Moved = true })
			c.hosts["10.0.0.2"].files["/var/lib/norca-deployer/restart-pending"] = nil
		}},
		{name: "unread, and another server had the new address", bind: "0.0.0.0", address: "10.8.0.3", unread: true, stands: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plan := addressPlan(3)
			if tt.card {
				plan = strings.Replace(serversPlan(3), "inventory:", "network: {bind_address: 0.0.0.0}\ninventory:", 1)
			}
			if tt.bind == "" {
				plan = strings.Replace(plan, "network: {bind_address: 0.0.0.0}\n", "", 1)
			}
			plan = strings.Replace(plan, "bind_address: 0.0.0.0", "bind_address: "+tt.bind, 1)
			if tt.unread {
				plan = strings.Replace(plan, "tls_enabled: true", "tls_enabled: true, acl: {enabled: true}", 1)
			}
			c, f := appliedRaftServers(t, plan)
			if tt.unread {
				f.token = "the-management-token"
				c.storeToken(t, "")
				shortVoteUnread(t)
			}
			shortGone(t)
			noPatience(t, c)
			f.votes = func(*raftEntry) bool { return true }
			f.gives = 0
			if tt.stopped {
				stopAgent(c.hosts["10.0.0.2"])
			}
			if tt.card { // the agent has its host from the plan before
				f.agents["10.0.0.2"], f.cards["10.0.0.2"], f.entry("10.0.0.2").addr = "10.0.0.2", "10.0.0.2", "10.0.0.2"
				tt.address = "10.8.0.2"
				c.changeList(t, func(nodes map[string]*state.InstalledNode) { nodes["s2"].AgentAddress = "" })
				c.hosts["10.0.0.2"].remove(agentConfig)
			} else {
				c.plan.Inventory.Masters[1].ClusterAddress = tt.address
			}
			f.next["10.0.0.2"] = tt.address
			if tt.nat {
				hasCards(c.hosts["10.0.0.2"], tt.address+" wg0")
			}
			if tt.change != nil {
				tt.change(c, f)
			}
			run := c.limitedApply(t, nil, "10.0.0.2")
			if got := strings.Contains(run.out, "[10.0.0.2] its agent stands still"); got != tt.stands || len(f.events) == 0 {
				t.Errorf("err = %v, events %q, want that it stands still: %t\n%s", run.err, f.events, tt.stands, run.out)
			}
			if got := slices.Contains(f.events, "stop 10.0.0.2"); got != (tt.stands && !tt.stopped) {
				t.Errorf("events %q", f.events)
			}
		})
	}
}

// storeToken stores the management token of a cluster, "" for none. The end of an apply does not make
// one then.
func (c *readCluster) storeToken(t *testing.T, token string) {
	t.Helper()
	answerFirst(c.hosts[c.plan.Inventory.Masters[0].Host], func(cmd string) (string, error, bool) {
		return "{}", nil, strings.Contains(cmd, "'acl' 'token' 'self'")
	})
	if token == "" {
		return
	}
	if _, err := state.New(c.plan, nil).WriteSecret(c.plan.ResolveLocalPath(c.plan.Security.ACL.ManagementTokenOutput), token); err != nil {
		t.Fatal(err)
	}
}

// shortVoteUnread makes the wait for a vote that nobody can read short.
func shortVoteUnread(t *testing.T) {
	t.Helper()
	old := voteUnread
	voteUnread = 60 * time.Millisecond
	t.Cleanup(func() { voteUnread = old })
}

// Who reads the votes needs the management token of a cluster with ACLs. Without one the run
// waits as long as autopilot needs by default.
func TestApply_VoteNeedsToken(t *testing.T) {
	const token = "the-management-token"
	plan := strings.Replace(serversPlan(3), "tls_enabled: true", "tls_enabled: true, acl: {enabled: true}", 1)
	for _, tt := range []struct {
		name, stored, reason string
		older                bool // nobody kept the address of the agent
	}{
		{name: "the stored one", stored: token},
		{name: "no token", reason: "the deployer has no management token of this cluster"},
		{name: "no token, and an older list", reason: "the deployer has no management token of this cluster", older: true},
		{name: "one that the servers refuse", stored: "another-token", reason: "the servers refuse the stored token"},
		{name: "ACLs that the plan does not have", reason: "the servers want a token, and the plan has no ACLs"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			text := plan
			if strings.Contains(tt.reason, "the plan has no ACLs") {
				text = serversPlan(3)
			}
			c, f := appliedRaftServers(t, text)
			f.token = token
			c.storeToken(t, tt.stored)
			if tt.reason != "" {
				// The vote comes after a time, whoever asks. The run waits longer.
				shortVoteUnread(t)
				f.votes = func(e *raftEntry) bool { return time.Since(e.since) > 30*time.Millisecond }
			}
			order, changed := []string{"10.0.0.2", "10.0.0.1", "10.0.0.3"}, "changed"
			if tt.older {
				c.changeList(t, func(nodes map[string]*state.InstalledNode) { nodes["s2"].AgentAddress = "" })
				c.hosts["10.0.0.2"].remove(agentConfig)
				order, changed = order[:1], "may have changed"
			} else {
				f.move("10.0.0.2", "10.8.0.72")
			}
			run := c.limitedApply(t, nil)
			f.restartsOnly(t, run, order...)
			says := "[WARN] [10.0.0.2] its address " + changed + ", and the run cannot read when it has its vote again (" + tt.reason + "): waiting 60ms, as long as autopilot needs by default\n"
			if strings.Contains(run.out, says) != (tt.reason != "") || strings.Contains(run.out, token) {
				t.Errorf("the output, for %q:\n%s", tt.reason, run.out)
			}
			if tt.reason != "" && strings.Count(run.out, "[OK] [10.0.0.2] healthy") != 2 {
				t.Errorf("the server is not asked again after the wait:\n%s", run.out)
			}
		})
	}
}

// A server that has no vote in the plan gets none back.
func TestApply_NoVoteToWaitFor(t *testing.T) {
	for _, tt := range []struct{ name, plan, moved string }{
		{"an observer", strings.Replace(serversPlan(4), "hostname: s4,", "hostname: s4, server_settings: {role: observer},", 1), "10.0.0.4"},
		{"a standby", strings.Replace(serversPlan(4), "hostname: s4,", "hostname: s4, server_settings: {role: standby},", 1), "10.0.0.4"},
		{"two voters and an observer", strings.Replace(serversPlan(3), "hostname: s1,", "hostname: s1, server_settings: {role: observer},", 1), "10.0.0.1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := appliedRaftServers(t, tt.plan)
			f.votes = func(*raftEntry) bool { return false }
			f.move(tt.moved, "10.8.0.77")
			run := c.limitedApply(t, nil)
			if run.err != nil || strings.Contains(run.out, "its vote") || f.events[0] != "restart "+tt.moved {
				t.Errorf("err = %v, events %q\n%s", run.err, f.events, run.out)
			}
		})
	}
}

// A plan that names the cards for the first time changes the addresses of all servers. Their
// agents are healthy with the old ones, so the order stays, and each waits for its vote.
func TestApply_FirstCardWaitsForVotes(t *testing.T) {
	c, f := firstCards(t, serversPlan(3))
	run := c.limitedApply(t, nil)
	f.restartsOnly(t, run, "10.0.0.1", "10.0.0.2", "10.0.0.3")
	if got := strings.Count(run.out, "] its address changed, waiting for its vote\n"); got != 3 {
		t.Errorf("%d waits for a vote:\n%s", got, run.out)
	}
}

// A server that did not run and comes back with another address loses its vote too. A new one
// had none, so nobody waits for it.
func TestApply_StoppedServerMoved(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(4))
	f.entries = f.entries[:3]
	stopAgent(c.hosts["10.0.0.3"])
	stopAgent(c.hosts["10.0.0.4"])
	c.changeList(t, func(nodes map[string]*state.InstalledNode) { delete(nodes, "s4") })
	f.move("10.0.0.3", "10.8.0.73")
	f.votes = func(e *raftEntry) bool { return e.host == "10.0.0.3" && e.asked > 2 }
	run := c.limitedApply(t, nil)
	slices.Sort(f.events[:2]) // both start at the same time
	f.restartsOnly(t, run, "10.0.0.3", "10.0.0.4", "10.0.0.1", "10.0.0.2")
	if got := strings.Count(run.out, "waiting for its vote\n"); got != 1 || !strings.Contains(run.out, "[10.0.0.3] its address changed, waiting") {
		t.Errorf("%d waits for a vote:\n%s", got, run.out)
	}
}

// Which restart gives a server another address than the one that the others know, and with which
// address it has to vote then.
func TestAddressChange(t *testing.T) {
	for _, tt := range []struct {
		name    string
		card    bool
		node    config.NodeConfig // the others come from the plan
		found   string            // on the card
		stopped bool
		pending bool // an earlier apply left the restart open
		entry   *state.InstalledNode
		want    addressChange
		vote    string
	}{
		{name: "the same card address", card: true, found: "10.8.0.1", entry: &state.InstalledNode{AgentAddress: "10.8.0.1"}, vote: "10.8.0.1"},
		{name: "another card address", card: true, found: "10.8.0.1", entry: &state.InstalledNode{AgentAddress: "10.8.0.9"},
			want: addressChange{changed: true, before: "10.8.0.9"}, vote: "10.8.0.1"},
		{name: "the first card", card: true, found: "10.8.0.1", entry: &state.InstalledNode{}, want: addressChange{changed: true}, vote: "10.8.0.1"},
		{name: "a card that is not there yet", card: true, entry: &state.InstalledNode{AgentAddress: "10.8.0.9"}, vote: "10.0.0.1"},
		{name: "restarted before, without its vote", card: true, found: "10.8.0.1", pending: true,
			entry: &state.InstalledNode{AgentAddress: "10.8.0.1", Moved: true}, want: addressChange{changed: true}, vote: "10.8.0.1"},
		{name: "not restarted before", card: true, found: "10.8.0.1", pending: true,
			entry: &state.InstalledNode{AgentAddress: "10.8.0.1", ClusterAddress: "10.8.0.1"}, vote: "10.8.0.1"},
		{name: "a new server", card: true, found: "10.8.0.1", stopped: true, vote: "10.8.0.1"},
		{name: "one whose first apply failed", card: true, found: "10.8.0.1", stopped: true,
			entry: &state.InstalledNode{State: state.StateInstalling}, vote: "10.8.0.1"},
		{name: "a stopped server", card: true, found: "10.8.0.1", stopped: true, entry: &state.InstalledNode{AgentAddress: "10.8.0.9"},
			want: addressChange{changed: true, before: "10.8.0.9"}, vote: "10.8.0.1"},

		{name: "the same host", entry: &state.InstalledNode{Node: config.NodeConfig{Host: "10.0.0.1"}}, vote: "10.0.0.1"},
		{name: "another host", entry: &state.InstalledNode{Node: config.NodeConfig{Host: "10.0.0.9"}},
			want: addressChange{changed: true, before: "10.0.0.9"}, vote: "10.0.0.1"},
		{name: "the same address in another form", node: config.NodeConfig{ClusterAddress: "::ffff:10.0.0.1"},
			entry: &state.InstalledNode{Node: config.NodeConfig{Host: "10.0.0.1"}}, vote: "10.0.0.1"},
		{name: "another address in its IPv6 form", node: config.NodeConfig{ClusterAddress: "::ffff:10.8.0.1"},
			entry: &state.InstalledNode{Node: config.NodeConfig{Host: "10.0.0.1"}}, want: addressChange{changed: true, before: "10.0.0.1"}, vote: "10.8.0.1"},
		{name: "the same address with its zone", node: config.NodeConfig{ClusterAddress: "fe80::3%eth0"},
			entry: &state.InstalledNode{Node: config.NodeConfig{ClusterAddress: "fe80::3"}}, vote: "fe80::3"},
		{name: "the card left the plan", entry: &state.InstalledNode{AgentAddress: "10.8.0.1", ClusterAddress: "10.8.0.1", Node: config.NodeConfig{Host: "10.0.0.1"}},
			want: addressChange{changed: true, before: "10.8.0.1"}, vote: "10.0.0.1"},
		{name: "the same name", node: config.NodeConfig{Host: "server-1"}, entry: &state.InstalledNode{Node: config.NodeConfig{Host: "server-1"}}},
		{name: "another name", node: config.NodeConfig{Host: "server-1"}, entry: &state.InstalledNode{Node: config.NodeConfig{Host: "server-9"}},
			want: addressChange{changed: true, before: "server-9"}},
		{name: "not in the list", vote: "10.0.0.1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plan := &config.DeploymentPlan{}
			if tt.card {
				plan.Network.InterfacePrefix = "wg"
			}
			tt.node.Hostname, tt.node.FoundAddress = "s1", tt.found
			if tt.node.Host == "" {
				tt.node.Host = "10.0.0.1"
			}
			plan.Inventory.Masters = []config.NodeConfig{tt.node, {Host: "10.0.0.2"}, {Host: "10.0.0.3"}}
			r := NewRunner(plan, nil)
			r.installed = &state.Installed{Nodes: map[string]*state.InstalledNode{}}
			if tt.entry != nil {
				r.installed.Nodes["s1"] = tt.entry
			}
			r.addrs.found = map[string]string{"s1": tt.found}
			masters := r.targets(plan.Inventory.Masters, true)
			masters[0].wasRunning, masters[0].openRestart = !tt.stopped, tt.pending
			if got := r.addressChange(masters[0]); got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
			if got := voteAddress(masters[0], masters); got != tt.vote {
				t.Errorf("it has to vote with %q, want %q", got, tt.vote)
			}
			// The only voter keeps its vote. An observer is none.
			plan.Inventory.Masters[2].ServerSettings = &config.ServerSettings{Role: "observer"}
			if got := voteAddress(masters[0], masters); got != tt.vote {
				t.Errorf("two voters and an observer: got %q", got)
			}
			plan.Inventory.Masters[1].ServerSettings = &config.ServerSettings{Role: "standby"}
			if got := voteAddress(masters[0], masters); got != "" {
				t.Errorf("one voter: got %q", got)
			}
		})
	}
}
