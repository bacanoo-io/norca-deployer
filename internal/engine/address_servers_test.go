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
}

// raftServers are servers whose addresses are on network cards, and that keep a leader by the
// rules of Norca. The others reach a server only if its agent started with the address that its
// card has now, and if the configuration of Raft has that address. A leader needs more than half
// of the voters. A server that comes back with another address gets a new entry, without a vote,
// and autopilot gives it the vote later.
type raftServers struct {
	mu      sync.Mutex
	hosts   map[string]*previewHost
	cards   map[string]string // the address on the card, by host
	agents  map[string]string // the one with which the agent started
	entries []*raftEntry
	// token is needed to read the configuration, "" for no ACLs.
	token string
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
	f := &raftServers{hosts: c.hosts, cards: map[string]string{}, agents: map[string]string{}, starting: map[string]int{},
		votes: func(e *raftEntry) bool { return e.asked > 2 }}
	for _, m := range c.plan.Inventory.Masters {
		addr := "10.8.0" + m.Host[strings.LastIndex(m.Host, "."):]
		f.cards[m.Host], f.agents[m.Host] = addr, addr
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
	return e != nil && f.agents[host] == f.cards[host] && e.addr == f.agents[host]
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
	f.events = append(f.events, event)
	f.agents[host], f.starting[host] = f.cards[host], f.slow
	if e := f.entry(host); f.leader(host) && (e == nil || e.addr != f.agents[host]) {
		f.entries = slices.DeleteFunc(f.entries, func(o *raftEntry) bool { return o == e })
		f.entries = append(f.entries, &raftEntry{host: host, addr: f.agents[host], since: time.Now(), late: f.late})
	}
}

func (f *raftServers) answer(host string, h *previewHost, cmd string) (string, error, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sees := f.leader("") && f.reached(host)
	refused := func(text string) (string, error, bool) { return text, errors.New("exit status 1"), true }
	for _, e := range f.entries {
		e.voter = e.voter || f.votes(e)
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
			servers = append(servers, map[string]any{"ID": e.host, "Node": e.host, "Address": e.addr + ":4647", "Voter": e.voter})
		}
		out, _ := json.Marshal(map[string]any{"Servers": servers})
		return answer200 + string(out), nil, true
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
	f.restartsOnly(t, run, "10.0.0.1", "10.0.0.2", "10.0.0.3")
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
	c.plan.Upgrade.HealthTimeout = 0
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
	c.plan.Upgrade.HealthTimeout = 60
	f.restartsOnly(t, c.limitedApply(t, nil), "10.0.0.2", "10.0.0.1", "10.0.0.3")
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
			answerFirst(c.hosts["10.0.0.1"], func(cmd string) (string, error, bool) {
				return "{}", nil, strings.Contains(cmd, "'acl' 'token' 'self'")
			})
			if tt.stored != "" {
				store := state.New(c.plan, nil)
				if _, err := store.WriteSecret(c.plan.ResolveLocalPath(c.plan.Security.ACL.ManagementTokenOutput), tt.stored); err != nil {
					t.Fatal(err)
				}
			}
			if tt.reason != "" {
				// The vote comes after a time, whoever asks. The run waits longer.
				old := voteUnread
				voteUnread = 60 * time.Millisecond
				t.Cleanup(func() { voteUnread = old })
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

// A server that has no vote in the plan gets none back, and with one or two voters each restart
// costs the leader for its time anyway.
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
	c, f := appliedRaftServers(t, serversPlan(3))
	c.changeList(t, func(nodes map[string]*state.InstalledNode) {
		for _, e := range nodes {
			e.AgentAddress, e.ClusterAddress = "", ""
			e.Node.ClusterInterface = ""
		}
	})
	for _, e := range f.entries {
		// The others reach the old address too, until the restart.
		e.addr = e.host
		f.agents[e.host], f.cards[e.host] = e.host, e.host
	}
	for _, m := range c.plan.Inventory.Masters {
		c.hosts[m.Host].remove(agentConfig)
		answerFirst(c.hosts[m.Host], func(cmd string) (string, error, bool) {
			if strings.Contains(cmd, "systemctl restart norca") {
				f.mu.Lock()
				defer f.mu.Unlock()
				f.cards[m.Host] = "10.8.0" + m.Host[strings.LastIndex(m.Host, "."):]
			}
			return "", nil, false
		})
	}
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

// voteAddress is empty for a server whose address in Raft nobody can tell.
func TestVoteAddress_Unknown(t *testing.T) {
	plan := &config.DeploymentPlan{Network: config.NetworkConfig{InterfacePrefix: "wg"}}
	var masters []*target
	for i := range 3 {
		plan.Inventory.Masters = append(plan.Inventory.Masters, config.NodeConfig{Host: fmt.Sprintf("10.0.0.%d", i+1)})
	}
	for i := range plan.Inventory.Masters {
		masters = append(masters, &target{node: &plan.Inventory.Masters[i], isMaster: true, wasRunning: true})
	}
	r := NewRunner(plan, nil)
	r.addrs.absent = map[string]bool{"10.0.0.1": false}
	r.addrs.found = map[string]string{"10.0.0.2": "10.8.0.2"}
	plan.Inventory.Masters[1].FoundAddress = "10.8.0.2"
	got := map[string]string{}
	for _, m := range masters {
		got[m.node.Host] = r.voteAddress(m, masters)
	}
	if want := map[string]string{"10.0.0.1": "", "10.0.0.2": "10.8.0.2", "10.0.0.3": ""}; !maps.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	// An observer does not count, so two voters are left, and nobody waits for one of them.
	plan.Inventory.Masters[2].ServerSettings = &config.ServerSettings{Role: "observer"}
	if got := r.voteAddress(masters[1], masters); got != "" {
		t.Errorf("two voters and an observer: got %q", got)
	}
	plan.Inventory.Masters[2].ServerSettings = nil

	// Without a card the address of a node is as before, unless its agent had one of a card.
	plan.Network.InterfacePrefix = ""
	plan.Inventory.Masters[0].Host = "server-1"
	r.installed = &state.Installed{Nodes: map[string]*state.InstalledNode{
		"server-1": {AgentAddress: "10.8.0.1"}, "10.0.0.2": {AgentAddress: "10.8.0.2"}, "10.0.0.3": {AgentAddress: "10.8.0.9"}}}
	for i, want := range []string{"", "", "10.0.0.3"} {
		if got := r.voteAddress(masters[i], masters); got != want {
			t.Errorf("%s: got %q, want %q", masters[i].node.Host, got, want)
		}
	}
	// Norca writes an IPv4 address in its own form, and an address without its zone.
	for text, want := range map[string]string{"::ffff:10.0.0.3": "10.0.0.3", "fe80::3%eth0": "fe80::3"} {
		plan.Inventory.Masters[2].ClusterAddress = text
		if got := r.voteAddress(masters[2], masters); got != want {
			t.Errorf("%s: got %q, want %q", text, got, want)
		}
	}
}
