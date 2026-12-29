// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
		next: map[string]string{}, starting: map[string]int{}, votes: func(e *raftEntry) bool { return e.asked > 2 }}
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

func (f *raftServers) restart(host string) {
	event := "restart " + host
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
	if next := f.next[host]; next != "" {
		f.cards[host] = next
	}
	f.agents[host], f.starting[host] = f.cards[host], f.slow
	switch e := f.entry(host); {
	case e != nil && e.addr == f.agents[host]:
	case e != nil && f.keeps > 0:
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
	switch {
	case strings.Contains(cmd, "systemctl restart norca"):
		f.restart(host)
	case strings.Contains(cmd, "/v1/status/leader"):
		if f.starting[host] > 0 {
			f.starting[host]--
			sees = false
		}
		if !sees {
			return answer200 + `""`, nil, true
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

// With the majority gone there is no leader, and an apply repairs nothing. It says what the cause
// is. With the old addresses back the next apply finds a cluster with a leader.
func TestApply_MostServersMoved(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(3))
	f.move("10.0.0.2", "10.8.0.72")
	f.move("10.0.0.3", "10.8.0.73")
	c.plan.Upgrade.HealthTimeout = 0
	run := c.limitedApply(t, nil)
	const want = "server [10.0.0.1] is not healthy (no leader elected yet): restarting [10.0.0.2] now could lose the quorum; bring it back first\n" +
		"  The agents of these servers still have the addresses from before, so the others do not reach them: s2 (10.8.0.2, and 10.8.0.72 now), s3 (10.8.0.3, and 10.8.0.73 now).\n" +
		"  If the others are not more than half, the cluster has no leader, and an apply does not repair that: give their network cards the old addresses back and apply again. " +
		"Then change the address of one server at a time, with an apply after each (rolling restart stopped; the remaining servers were not restarted)"
	if run.err == nil || run.err.Error() != want {
		t.Errorf("err = %v\nwant  %s", run.err, want)
	}
	if len(f.events) != 0 {
		t.Errorf("events %q", f.events)
	}
	// The files have the new addresses. A plan still knows which ones the agents have.
	c.noLongerNew()
	for _, n := range c.preview(t) {
		if want := map[string]string{"s2": "10.8.0.2", "s3": "10.8.0.3"}[n.Key]; n.AddressBefore != want {
			t.Errorf("the plan has %q for %s before, want %q", n.AddressBefore, n.Key, want)
		}
	}

	c.plan.Upgrade.HealthTimeout = 60
	f.move("10.0.0.2", "10.8.0.2")
	f.move("10.0.0.3", "10.8.0.3")
	run = c.limitedApply(t, nil)
	// The first run found other addresses and did not come to its end, so these two are first.
	f.restartsOnly(t, run, "10.0.0.2", "10.0.0.3", "10.0.0.1")
	if strings.Contains(run.out, "its vote") {
		t.Errorf("it waits for a vote that nobody lost:\n%s", run.out)
	}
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

// The agents listen on all addresses. So the old address of a server works after its restart, and
// the others keep it. An apply and a plan say so before anything changes. Without bind_address the
// change works, and bind_address can come back after it.
func TestApply_AddressMovedOnAllAddresses(t *testing.T) {
	c, f := appliedRaftServers(t, addressPlan(3))
	c.plan.Inventory.Masters[1].ClusterAddress = "10.8.0.72"
	f.next["10.0.0.2"] = "10.8.0.72"
	before := map[string]map[string][]byte{}
	for host, h := range c.hosts {
		before[host] = filesOf(h)
	}
	const want = "the others would keep the old address of a server after its restart (nothing was changed): s2 has 10.8.0.2 in Raft, and the plan gives it 10.8.0.72.\n" +
		"  network.bind_address 0.0.0.0 lets the agents listen on all addresses, so the old one still answers, and the next restart could cost the cluster its leader.\n" +
		"  Take network.bind_address out of the plan and apply. Then put it back and apply again"
	run := c.limitedApply(t, nil)
	if run.err == nil || run.err.Error() != want {
		t.Errorf("err = %v\nwant  %s", run.err, want)
	}
	for host, h := range c.hosts {
		if len(f.events) != 0 || !maps.EqualFunc(before[host], filesOf(h), slices.Equal[[]byte]) {
			t.Errorf("%s was changed, events %q", host, f.events)
		}
	}
	if _, notes, _ := c.limitedPreview(t); len(notes.Refusals) != 1 || notes.Refusals[0].Reason != want {
		t.Errorf("the plan says %v", notes.Refusals)
	}

	bind := c.plan.Network.BindAddress
	for _, c.plan.Network.BindAddress = range []string{"", bind} {
		f.restartsOnly(t, c.limitedApply(t, nil), "10.0.0.1", "10.0.0.2", "10.0.0.3")
	}
	if e := f.entry("10.0.0.2"); e.addr != "10.8.0.72" || !e.voter {
		t.Errorf("the server is in Raft as %+v", e)
	}
}

// Which plans the check for an old address that still answers stops.
func TestCheckKeptAddresses(t *testing.T) {
	const token = "the-management-token"
	acl := func(plan string) string {
		return strings.Replace(plan, "tls_enabled: true", "tls_enabled: true, acl: {enabled: true}", 1)
	}
	second := func(address string) func(c *readCluster, f *raftServers) {
		return func(c *readCluster, _ *raftServers) { c.plan.Inventory.Masters[1].ClusterAddress = address }
	}
	moved := second("10.8.0.72")
	for _, tt := range []struct {
		name, plan string
		change     func(c *readCluster, f *raftServers)
		limit      []string
		stored     string
		want       []string // servers that the error names
	}{
		{name: "another address", plan: addressPlan(3), change: moved, want: []string{"s2 has 10.8.0.2 in Raft, and the plan gives it 10.8.0.72"}},
		{name: "two servers", plan: addressPlan(3), change: func(c *readCluster, f *raftServers) {
			moved(c, f)
			c.plan.Inventory.Masters[2].ClusterAddress = "10.8.0.73"
		}, want: []string{"s2 has 10.8.0.2 in Raft, and the plan gives it 10.8.0.72", "s3 has 10.8.0.3 in Raft, and the plan gives it 10.8.0.73"}},
		{name: "all IPv6 addresses", plan: strings.Replace(addressPlan(3), "0.0.0.0", "'::'", 1), change: moved, want: []string{"s2 has 10.8.0.2"}},
		{name: "the first server does not run", plan: addressPlan(3), change: func(c *readCluster, f *raftServers) {
			moved(c, f)
			stopAgent(c.hosts["10.0.0.1"])
			answerFirst(c.hosts["10.0.0.1"], func(cmd string) (string, error, bool) {
				return "connection refused", errors.New("exit status 1"), strings.Contains(cmd, "'operator' 'api'")
			})
		}, want: []string{"s2 has 10.8.0.2"}},
		{name: "with the stored token", plan: acl(addressPlan(3)), change: moved, stored: token, want: []string{"s2 has 10.8.0.2"}},
		{name: "a run about the server", plan: addressPlan(3), change: moved, limit: []string{"s2"}, want: []string{"s2 has 10.8.0.2"}},

		{name: "a run about another one", plan: addressPlan(3), change: moved, limit: []string{"s1"}},
		{name: "no token", plan: acl(addressPlan(3)), change: moved},
		{name: "a token that the servers refuse", plan: acl(addressPlan(3)), change: moved, stored: "another-token"},
		{name: "one listen address", plan: strings.Replace(addressPlan(3), "0.0.0.0", "'{{ GetPrivateIP }}'", 1), change: moved},
		{name: "the same address in another form", plan: addressPlan(3), change: second("::ffff:10.8.0.2")},
		{name: "a name", plan: addressPlan(3), change: second("server-2.example.com")},
		{name: "a network card", plan: strings.Replace(serversPlan(3), "inventory:", "network: {bind_address: 0.0.0.0}\ninventory:", 1),
			change: func(_ *readCluster, f *raftServers) {
				f.startedAgain("10.0.0.2", "10.8.0.72")
				f.entry("10.0.0.2").addr, f.entry("10.0.0.2").keeps = "10.8.0.2", 1000
			}},
		{name: "nobody reaches it", plan: addressPlan(3), change: func(c *readCluster, f *raftServers) {
			moved(c, f)
			f.cards["10.0.0.2"] = "10.8.0.72"
		}},
		{name: "a new server in its place", plan: addressPlan(3), change: func(c *readCluster, f *raftServers) {
			moved(c, f)
			c.changeList(t, func(nodes map[string]*state.InstalledNode) { delete(nodes, "s2") })
		}},
		{name: "the only server", plan: addressPlan(1), change: func(c *readCluster, _ *raftServers) {
			c.plan.Inventory.Masters[0].ClusterAddress = "10.8.0.71"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := appliedRaftServers(t, tt.plan)
			if c.plan.Security.ACL != nil {
				f.token = token
				c.storeToken(t, tt.stored)
			}
			tt.change(c, f)
			_, notes, _ := c.limitedPreview(t, tt.limit...)
			got := fmt.Sprint(notes.Refusals)
			for _, want := range tt.want {
				if !strings.Contains(got, want) {
					t.Errorf("want %q in %s", want, got)
				}
			}
			if n := strings.Count(got, " in Raft, and the plan gives it "); n != len(tt.want) {
				t.Errorf("%d servers, want %d: %s", n, len(tt.want), got)
			}
			if strings.Contains(got, token) {
				t.Error("the plan has the token")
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
