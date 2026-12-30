// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const (
	notRestartedYet = "] not restarted yet: "
	leftOutVoter    = ", and this run leaves it out: an apply that selects it can give it the vote"
)

// standbyPlan are three voters and the standby s4.
var standbyPlan = strings.Replace(serversPlan(4), "hostname: s4,", "hostname: s4, server_settings: {role: standby},", 1)

// voteOfServer2 leaves s2 with another address and without a vote, as an apply that stopped there.
// patience gives the next run its time, in which autopilot gives the vote.
func voteOfServer2(t *testing.T, plan string) (c *readCluster, f *raftServers, patience func()) {
	t.Helper()
	c, f = appliedRaftServers(t, plan)
	f.move("10.0.0.2", "10.8.0.72")
	votes := f.votes
	f.votes = func(*raftEntry) bool { return false }
	time := noPatience(t, c)
	if run := c.limitedApply(t, nil); run.err == nil || !strings.Contains(run.err.Error(), "server [10.0.0.2] is healthy, but not a voter again") {
		t.Fatalf("err = %v", run.err)
	}
	f.events = nil
	return c, f, func() {
		time()
		f.votes, f.entry("10.0.0.2").asked = votes, 0
	}
}

// A run that leaves out the server without a vote does not stop another voter before that one votes.
func TestApplyLimit_OtherServerHasNoVote(t *testing.T) {
	c, f, patience := voteOfServer2(t, serversPlan(3))
	run := c.limitedApply(t, nil, "s1")
	const want = "server [10.0.0.1]: not enough voters without it after 0s: only 1 of the 2 voters of Raft would be left. Not among them: s2 (it has no vote" + leftOutVoter + ").\n" +
		"  Its restart could cost the cluster its leader. See `norca operator autopilot health`, and apply again when all of them vote " +
		"(rolling restart stopped; the remaining servers were not restarted)"
	if run.err == nil || run.err.Error() != want {
		t.Errorf("err = %v\nwant  %s", run.err, want)
	}
	if len(f.events) != 0 {
		t.Errorf("events %q", f.events)
	}
	patience()
	run = c.limitedApply(t, nil, "s1")
	f.restartsOnly(t, run, "10.0.0.1")
	const says = "    [10.0.0.1] not restarted yet: only 1 of the 2 voters of Raft would be left. Not among them: s2 (it has no vote" + leftOutVoter + ")\n"
	if strings.Count(run.out, says) != 1 {
		t.Errorf("want one line %q in\n%s", says, run.out)
	}
	c.hosts["10.0.0.3"].remove(agentConfig)
	run = c.limitedApply(t, nil, "s3")
	f.restartsOnly(t, run, "10.0.0.3")
	if strings.Contains(run.out, notRestartedYet) {
		t.Errorf("it waits, although all servers vote:\n%s", run.out)
	}
}

// health_timeout can be shorter than autopilot needs for a vote.
func TestApplyLimit_VoteGetsTime(t *testing.T) {
	c, f, patience := voteOfServer2(t, serversPlan(3))
	patience()
	c.plan.Upgrade.HealthTimeout = 0
	f.restartsOnly(t, c.limitedApply(t, nil, "s1"), "10.0.0.1")
}

// A run looks at the health of the others again when it had to wait for a vote.
func TestApplyLimit_NotHealthyAfterVote(t *testing.T) {
	c, f, patience := voteOfServer2(t, serversPlan(3))
	patience()
	c.plan.Upgrade.HealthTimeout = 0
	votes := f.votes
	f.votes = func(e *raftEntry) bool {
		if votes(e) {
			f.starting["10.0.0.3"] = 1000
		}
		return votes(e)
	}
	run := c.limitedApply(t, nil, "s1")
	if run.err == nil || !strings.Contains(run.err.Error(), "server [10.0.0.3] is not healthy") || len(f.events) != 0 {
		t.Errorf("err = %v, events %q\n%s", run.err, f.events, run.out)
	}
}

// The machines of two servers started again with new addresses. The one votes again, and the
// other one does not yet, so that one is first.
func TestApply_MovedServersStartedAgain(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(3))
	f.startedAgain("10.0.0.2", "10.8.0.72")
	f.startedAgain("10.0.0.3", "10.8.0.73")
	f.entry("10.0.0.3").voter = false
	run := c.limitedApply(t, nil)
	f.restartsOnly(t, run, "10.0.0.3", "10.0.0.2", "10.0.0.1")
}

// setRoles gives servers of the plan other roles. Norca gives and takes a vote by the role that the
// agent tells the others, so only after its restart.
func (f *raftServers) setRoles(c *readCluster, roles map[string]string) {
	voters := 0
	for i := range c.plan.Inventory.Masters {
		m := &c.plan.Inventory.Masters[i]
		if role := roles[m.Hostname]; role != "" {
			m.ServerSettings = &config.ServerSettings{Role: role}
		}
		if isVoter(m) {
			voters++
		}
	}
	told := map[string]bool{}
	for i := range c.plan.Inventory.Masters {
		m := &c.plan.Inventory.Masters[i]
		settings := config.ServerSettings{}
		if m.ServerSettings != nil {
			settings = *m.ServerSettings
		}
		settings.BootstrapExpect = voters
		m.ServerSettings = &settings
		answerFirst(c.hosts[m.Host], func(cmd string) (string, error, bool) {
			if strings.Contains(cmd, "systemctl restart norca") {
				f.mu.Lock()
				told[m.Host] = true
				f.mu.Unlock()
			}
			return "", nil, false
		})
	}
	votes := f.votes
	f.votes = func(e *raftEntry) bool { // it runs with the lock
		for i := range c.plan.Inventory.Masters {
			if m := &c.plan.Inventory.Masters[i]; m.Host == e.host && roles[m.Hostname] != "" {
				if told[m.Host] && !isVoter(m) {
					e.voter = false
				}
				return told[m.Host] && isVoter(m) && votes(e)
			}
		}
		return votes(e)
	}
}

// A server that the plan makes a voter gets its vote after its restart. The voters of today wait for
// that vote, so it restarts before them.
func TestApply_ServersBecomeVoters(t *testing.T) {
	role := func(plan, name, role string) string {
		return strings.Replace(plan, "hostname: "+name+",", "hostname: "+name+", server_settings: {role: "+role+"},", 1)
	}
	two := role(serversPlan(3), "s3", "standby")
	for _, tt := range []struct {
		name, plan string
		roles      map[string]string
		force      bool   // restart all; the others have another bootstrap_expect
		lost       string // a server that moved, and that nobody reaches
		order      []string
	}{
		{name: "the role alone", plan: two, roles: map[string]string{"s3": "voter"}, order: []string{"10.0.0.3", "10.0.0.1", "10.0.0.2"}},
		{name: "two servers change roles", plan: standbyPlan, roles: map[string]string{"s1": "standby", "s4": "voter"}, force: true,
			order: []string{"10.0.0.4", "10.0.0.1", "10.0.0.2", "10.0.0.3"}},
		{name: "one voter becomes three", plan: role(two, "s2", "observer"), roles: map[string]string{"s2": "voter", "s3": "voter"},
			order: []string{"10.0.0.2", "10.0.0.3", "10.0.0.1"}},
		{name: "a standby that stays one", plan: standbyPlan, force: true, order: []string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4"}},
		{name: "after one that nobody reaches", plan: role(serversPlan(5), "s5", "standby"), roles: map[string]string{"s5": "voter"}, lost: "10.0.0.3",
			order: []string{"10.0.0.3", "10.0.0.5", "10.0.0.1", "10.0.0.2", "10.0.0.4"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := appliedRaftServers(t, tt.plan)
			f.setRoles(c, tt.roles)
			if tt.lost != "" {
				f.move(tt.lost, "10.8.0.77")
			}
			run := c.limitedApply(t, func(r *Runner) { r.ForceRestart = tt.force })
			f.restartsOnly(t, run, tt.order...)
			for _, m := range c.plan.Inventory.Masters {
				if e := f.entry(m.Host); e.voter != isVoter(&m) && tt.roles != nil && m.Hostname != "s1" {
					t.Errorf("Raft has %+v", e)
				}
			}
		})
	}
}

// If nobody can read the votes, the servers restart in the order of the plan.
func TestApply_VotersWithoutVoteUnread(t *testing.T) {
	for _, stored := range []string{"", "another-token"} {
		c, f := appliedRaftServers(t, strings.Replace(standbyPlan, "tls_enabled: true", "tls_enabled: true, acl: {enabled: true}", 1))
		c.storeToken(t, stored)
		f.token = "the-management-token"
		f.setRoles(c, map[string]string{"s4": "voter"})
		run := c.limitedApply(t, func(r *Runner) { r.ForceRestart = true })
		f.restartsOnly(t, run, "10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4")
	}
}

// The voter s4 is not in the plan, and Serf has its name for as long as it is failed. Only its health
// tells that it does not count.
func TestApply_VoterOutsideThePlan(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(4))
	c.plan.Inventory.Masters = c.plan.Inventory.Masters[:3]
	c.plan.Inventory.Decommission = []config.DecommissionNode{{Host: "10.0.0.4", Hostname: "s4", Role: config.RoleMaster, Unreachable: true}}
	f.entry("10.0.0.4").down = true
	patience := noPatience(t, c)
	run := c.limitedApply(t, nil)
	const want = "server [10.0.0.1]: not enough voters without it after 0s: only 2 of the 4 voters of Raft would be left. Not among them: s4.eu (it is not healthy).\n" +
		"  Its restart could cost the cluster its leader. See `norca operator autopilot health`, and apply again when all of them vote.\n" +
		"  If the machine is gone for good, take it out of Raft first: `norca operator raft remove-peer -peer-id=id-10.0.0.4` (s4.eu) " +
		"(rolling restart stopped; the remaining servers were not restarted)"
	if run.err == nil || run.err.Error() != want || len(f.events) != 0 {
		t.Errorf("err = %v\nwant  %s\nevents %q", run.err, want, f.events)
	}
	// Without its health the run does not know whether it counts.
	f.healthFails = true
	if run = c.limitedApply(t, nil); run.err == nil || !strings.Contains(run.err.Error(), "autopilot health: HTTP 500") || len(f.events) != 0 {
		t.Errorf("err = %v, events %q", run.err, f.events)
	}
	// One that runs counts until it leaves.
	f.healthFails, f.entry("10.0.0.4").down = false, false
	patience()
	run = c.limitedApply(t, nil, "s1", "s2", "s3")
	f.restartsOnly(t, run, "10.0.0.1", "10.0.0.2", "10.0.0.3")
	if strings.Contains(run.out, notRestartedYet) {
		t.Errorf("it waits:\n%s", run.out)
	}
}

// startedAgain says that the machine of a server started again after its card got another address.
func (f *raftServers) startedAgain(host, addr string) {
	f.move(host, addr)
	f.agents[host], f.entry(host).addr = addr, addr
}

// The first plan with network cards stops at the second server, which gets no vote in time. The
// same command again begins with that server, although each one has a reason to restart.
func TestApply_FirstCardsAgain(t *testing.T) {
	c, f := firstCards(t, serversPlan(3))
	votes := f.votes
	f.votes = func(e *raftEntry) bool { return e.host == "10.0.0.1" && votes(e) }
	moved := movedTimeout
	t.Cleanup(func() { movedTimeout = moved })
	force := func(r *Runner) { r.ForceRestart = true }
	answerFirst(c.hosts["10.0.0.2"], func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "systemctl restart norca") {
			movedTimeout, c.plan.Upgrade.HealthTimeout = 0, 0 // s1 had its time
		}
		return "", nil, false
	})
	run := c.limitedApply(t, force)
	if run.err == nil || !strings.Contains(run.err.Error(), "server [10.0.0.2] is healthy, but not a voter again") {
		t.Fatalf("err = %v", run.err)
	}
	f.restartsOnly(t, &limitedRun{}, "10.0.0.1", "10.0.0.2")
	f.votes, f.entry("10.0.0.2").asked = votes, 0
	answerFirst(c.hosts["10.0.0.2"], func(string) (string, error, bool) {
		movedTimeout, c.plan.Upgrade.HealthTimeout = moved, 60
		return "", nil, false
	})
	f.restartsOnly(t, c.limitedApply(t, force), "10.0.0.2", "10.0.0.3", "10.0.0.1")
}

// Two servers have new addresses, and both machines started again. The agent of s3 is broken, and s2
// misses the leader for one question, so both count as lost. But s2 votes, and with it the
// cluster would lose its leader.
func TestApply_ServerCountsAsLostAndVotes(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(3))
	f.startedAgain("10.0.0.2", "10.8.0.72")
	f.move("10.0.0.3", "10.8.0.73")
	f.starting["10.0.0.2"] = 1
	noPatience(t, c)
	run := c.limitedApply(t, nil)
	const want = "server [10.0.0.2]: not enough voters without it after 0s: only 1 of the 3 voters of Raft would be left. Not among them: s3 (the others do not reach it).\n"
	if run.err == nil || !strings.HasPrefix(run.err.Error(), want) || len(f.events) != 0 {
		t.Errorf("err = %v\nwant  %s\nevents %q", run.err, want, f.events)
	}
}

// The first plan with network cards stopped at s3, which was not healthy and has no vote yet. In the next run an election
// is on when the run looks which servers see a leader, so all count as lost for that moment. There is
// a leader all the same, and the restart of s1 would cost it.
func TestApply_AllCountAsLost(t *testing.T) {
	aclPlan := strings.Replace(serversPlan(3), "tls_enabled: true", "tls_enabled: true, acl: {enabled: true}", 1)
	for _, tt := range []struct{ name, plan, says string }{
		{"the votes can be read", serversPlan(3), "] not restarted yet: only 1 of the 2 voters of Raft would be left. Not among them: s3 (it has no vote)\n"},
		{"nobody can read the votes", aclPlan, "] not restarted yet: s2, s3 can be without a vote, and the run cannot read that"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := firstCards(t, tt.plan)
			if c.plan.Security.ACL != nil {
				c.storeToken(t, "")
				shortVoteUnread(t)
				f.token = "the-management-token"
			}
			stopAgent(c.hosts["10.0.0.3"])
			f.slow, f.votes = 1000, func(*raftEntry) bool { return false }
			patience := noPatience(t, c)
			if run := c.limitedApply(t, nil); run.err == nil || !slices.Equal(f.events, []string{"restart 10.0.0.3"}) {
				t.Fatalf("err = %v, events %q", run.err, f.events)
			}
			patience()
			f.slow = 0
			f.events, f.entry("10.0.0.3").asked = nil, 0
			f.votes = func(e *raftEntry) bool { return e.asked > 9 }
			if f.token != "" {
				f.entry("10.0.0.3").since = time.Now()
				f.votes = func(e *raftEntry) bool { return !e.since.IsZero() && time.Since(e.since) > 30*time.Millisecond }
			}
			for _, m := range c.plan.Inventory.Masters {
				f.starting[m.Host] = 3
			}
			run := c.limitedApply(t, nil)
			f.restartsOnly(t, run, "10.0.0.1", "10.0.0.2", "10.0.0.3")
			if !strings.Contains(run.out, "[10.0.0.1] not restarted yet: no server sees a leader\n") {
				t.Errorf("it does not wait for the end of the election:\n%s", run.out)
			}
		})
	}
}

// The files of all servers have other addresses since an apply that did not come to its end, so all count
// as lost as long as none sees a leader. The run goes on, as its files can be the repair, and says what
// it saw: that the servers have no leader, or that it could not ask them.
func TestApply_NoLeaderOrNoAnswer(t *testing.T) {
	for _, tt := range []struct {
		name, waits, says string
		answers           func(host string) bool // whether the agent of a host answers
	}{
		{"no leader", "no server sees a leader", "no server sees a leader after 0s, so its restart costs none", func(string) bool { return true }},
		{"no answer", "no server says whether it sees a leader (s1: exit status 1)",
			"no server says whether it sees a leader (s1: exit status 1) after 0s: it restarts all the same, as its new files can be the repair", func(string) bool { return false }},
		{"one answer", "no server sees a leader", "no server sees a leader after 0s, so its restart costs none", func(host string) bool { return host == "10.0.0.3" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := firstCards(t, serversPlan(3))
			stopAgent(c.hosts["10.0.0.3"])
			f.slow, f.votes = 1000, func(*raftEntry) bool { return false }
			noPatience(t, c)
			if run := c.limitedApply(t, nil); run.err == nil || !slices.Equal(f.events, []string{"restart 10.0.0.3"}) {
				t.Fatalf("err = %v, events %q", run.err, f.events)
			}
			f.events = nil
			for _, m := range c.plan.Inventory.Masters {
				f.starting[m.Host] = 1000
				answerFirst(c.hosts[m.Host], func(cmd string) (string, error, bool) {
					return "connection refused", errors.New("exit status 1"), !tt.answers(m.Host) && strings.Contains(cmd, "'operator' 'api'")
				})
			}
			run := c.limitedApply(t, nil)
			if run.err == nil || len(f.events) != 1 || !strings.HasPrefix(f.events[0], "restart 10.0.0.1") {
				t.Errorf("err = %v, events %q", run.err, f.events)
			}
			has(t, "the output", run.out, []string{"    [10.0.0.1] not restarted yet: " + tt.waits + "\n", "    [10.0.0.1] " + tt.says + "\n"}, nil)
		})
	}
}

// Without a token only the health of the servers tells whether one may stop. An election is on at the first
// look, so s1 counts as lost for that moment, as s2, which nobody reaches. Then s1 is a part of the quorum
// again, and cannot stop before s2 is back.
func TestApply_NoLongerLost(t *testing.T) {
	c, f := appliedRaftServers(t, strings.Replace(serversPlan(3), "tls_enabled: true", "tls_enabled: true, acl: {enabled: true}", 1))
	c.storeToken(t, "")
	shortVoteUnread(t)
	f.token = "the-management-token"
	f.move("10.0.0.1", "10.8.0.71")
	f.slow = 1000
	patience := noPatience(t, c)
	if run := c.limitedApply(t, nil, "s1"); run.err == nil || !slices.Equal(f.events, []string{"restart 10.0.0.1"}) {
		t.Fatalf("err = %v, events %q", run.err, f.events)
	}
	patience()
	f.slow, f.events = 0, nil
	for _, e := range f.entries {
		e.voter = true
	}
	f.votes = func(e *raftEntry) bool { return time.Since(e.since) > 30*time.Millisecond }
	f.move("10.0.0.2", "10.8.0.72")
	f.starting["10.0.0.1"] = 1
	c.plan.Upgrade.HealthTimeout = 0
	run := c.limitedApply(t, nil, "s1", "s2")
	const want = "server [10.0.0.2] is not healthy (no leader elected yet): restarting [10.0.0.1] now could lose the quorum; bring it back first\n"
	if run.err == nil || !strings.HasPrefix(run.err.Error(), want) || len(f.events) != 0 {
		t.Errorf("err = %v\nwant  %s\nevents %q", run.err, want, f.events)
	}
	patience()
	f.restartsOnly(t, c.limitedApply(t, nil, "s1", "s2"), "10.0.0.2", "10.0.0.1")
}

// All servers count as lost, and then only the one that is about to stop sees a leader: the question to the
// others fails. It cannot stop before they answer again, and then the run asks for the votes.
func TestApply_OnlyItselfSeesLeader(t *testing.T) {
	for _, tt := range []struct {
		name  string
		again bool // the others answer again
		want  string
	}{
		{"they answer again", true, "server [10.0.0.1]: not enough voters without it after 1s: only 1 of the 2 voters of Raft would be left. Not among them: s3 (it has no vote)"},
		{"they do not", false, "server [10.0.0.2] is not healthy (exit status 1): restarting [10.0.0.1] now could lose the quorum"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := firstCards(t, serversPlan(3))
			stopAgent(c.hosts["10.0.0.3"])
			f.slow, f.votes = 1000, func(*raftEntry) bool { return false }
			noPatience(t, c)
			if run := c.limitedApply(t, nil); run.err == nil || !slices.Equal(f.events, []string{"restart 10.0.0.3"}) {
				t.Fatalf("err = %v, events %q", run.err, f.events)
			}
			f.slow, f.events, c.plan.Upgrade.HealthTimeout = 0, nil, 1
			f.starting["10.0.0.1"], f.starting["10.0.0.3"] = 1, 0
			var answer atomic.Bool
			for _, host := range []string{"10.0.0.2", "10.0.0.3"} {
				answerFirst(c.hosts[host], func(cmd string) (string, error, bool) {
					return "connection refused", errors.New("exit status 1"), !answer.Load() && strings.Contains(cmd, "/v1/agent/health")
				})
			}
			run := c.limitedApply(t, func(r *Runner) {
				r.Out = lineReader(func(p []byte) (int, error) {
					if strings.Contains(string(p), "[10.0.0.1] not restarted yet: server [10.0.0.2] is not healthy") {
						answer.Store(tt.again)
					}
					return os.Stdout.Write(p)
				})
			})
			if run.err == nil || !strings.HasPrefix(run.err.Error(), tt.want) || len(f.events) != 0 {
				t.Errorf("err = %v\nwant  %s\nevents %q\n%s", run.err, tt.want, f.events, run.out)
			}
		})
	}
}

// The plan makes the standby a voter, and a limited run leaves it out. It gets no vote before its own restart.
func TestApplyLimit_NewVoterLeftOut(t *testing.T) {
	c, f := appliedRaftServers(t, strings.Replace(serversPlan(3), "hostname: s3,", "hostname: s3, server_settings: {role: standby},", 1))
	f.setRoles(c, map[string]string{"s3": "voter"})
	patience := noPatience(t, c)
	run := c.limitedApply(t, nil, "s1", "s2")
	const want = "only 1 of the 2 voters of Raft would be left. Not among them: s3 (it has no vote, and this run leaves it out: an apply that selects it can give it the vote)"
	if run.err == nil || !strings.Contains(run.err.Error(), want) || len(f.events) != 0 {
		t.Errorf("err = %v\nwant  %s\nevents %q", run.err, want, f.events)
	}
	patience()
	f.restartsOnly(t, c.limitedApply(t, nil, "s1", "s3"), "10.0.0.3", "10.0.0.1")
}

// lookedOnce is what a plan says in place of an apply that waited for a leader.
func lookedOnce(want string) string {
	return strings.Replace(want, "(nothing was changed)",
		"(nothing was changed; this run looked only once and an election can be on, and an apply waits for its end)", 1)
}

// The cards of all servers have other addresses, or those of most. No server reaches another one, and the
// restart of one does not change that. An apply stops before its first change and says the way back, and
// a plan says so too. The way back works to its end.
func TestApply_AllServersMoved(t *testing.T) {
	for _, tt := range []struct {
		name  string
		moved int
		names string
		limit []string
		start bool // with the flag for a stopped cluster, which this one is not
	}{
		{"all", 3, "s1 (10.8.0.1, and 10.8.0.71 now), s2 (10.8.0.2, and 10.8.0.72 now), s3 (10.8.0.3, and 10.8.0.73 now)", nil, false},
		{"most", 2, "s1 (10.8.0.1, and 10.8.0.71 now), s2 (10.8.0.2, and 10.8.0.72 now)", nil, false},
		{"with --start-stopped-cluster", 2, "s1 (10.8.0.1, and 10.8.0.71 now), s2 (10.8.0.2, and 10.8.0.72 now)", nil, true},
		{"a limited run about one that did not", 2, "s1 (10.8.0.1, and 10.8.0.71 now), s2 (10.8.0.2, and 10.8.0.72 now)", []string{"s3"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := appliedRaftServers(t, serversPlan(3))
			hosts := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}
			for i, host := range hosts[:tt.moved] {
				f.move(host, fmt.Sprintf("10.8.0.7%d", i+1))
			}
			patience := noPatience(t, c)
			want := "most servers have another address on their network card than their agents, and no server sees a leader (nothing was changed).\n" +
				"  The agents of these servers still have the addresses from before, so the others do not reach them: " + tt.names + ".\n" +
				"  This run does not repair that: give their network cards the old addresses back and apply again. " +
				"Then change the address of one server at a time, with an apply after each"
			run := c.limitedApply(t, func(r *Runner) { r.StartStoppedCluster = tt.start }, tt.limit...)
			if run.err == nil || run.err.Error() != want || len(f.events) != 0 {
				t.Errorf("err = %v\nwant  %s\nevents %q", run.err, want, f.events)
			}
			for host := range c.hosts {
				if changes := run.logs[host].changesBesideCalls(); len(changes) > 0 {
					t.Errorf("%s was changed: %q", host, changes)
				}
			}
			c.noLongerNew()
			patience() // a plan does not wait
			r := c.runner()
			nodes, err := c.previewWith(t, r)
			if err != nil {
				t.Fatal(err)
			}
			if got := r.Notes().Refusals; !slices.Equal(got, []Refusal{{lookedOnce(want)}}) {
				t.Errorf("the plan refuses with\n%v\nwant\n%s", got, lookedOnce(want))
			}
			for _, n := range nodes {
				if n.Key == "s1" && n.AddressBefore != "10.8.0.1" {
					t.Errorf("the plan has %q for %s before", n.AddressBefore, n.Key)
				}
			}

			for i, host := range hosts[:tt.moved] {
				f.move(host, fmt.Sprintf("10.8.0.%d", i+1))
			}
			f.restartsOnly(t, c.limitedApply(t, nil)) // the agents have these addresses
			for i, host := range hosts[:tt.moved] {
				f.move(host, fmt.Sprintf("10.8.0.7%d", i+1))
				run := c.limitedApply(t, nil)
				f.restartsOnly(t, run, slices.Concat([]string{host}, slices.DeleteFunc(slices.Clone(hosts), func(o string) bool { return o == host }))...)
			}
		})
	}
}

// The plan gives most servers another cluster_address, and their machines no longer have the old ones. No
// restart brings the leader back, so the run stops before its first change. If the machines still have the old
// addresses, there is a leader, and one server moves after the other.
func TestApply_MostPlannedAddressesMoved(t *testing.T) {
	names := func(addrs ...string) string {
		for i := range addrs {
			addrs[i] = fmt.Sprintf("s%d (10.8.0.%d, and %s now)", i+1, i+1, addrs[i])
		}
		return strings.Join(addrs, ", ")
	}
	for _, tt := range []struct {
		name           string
		servers, moved int
		names          string // "" if the run does not stop
		card           bool   // s1 has its address on a card
		here           bool   // the machines still have the old addresses
	}{
		{name: "all", servers: 3, moved: 3, names: names("10.8.0.71", "10.8.0.72", "10.8.0.73")},
		{name: "most", servers: 3, moved: 2, names: names("10.8.0.71", "10.8.0.72")},
		{name: "one of two", servers: 2, moved: 1, names: names("10.8.0.71")},
		{name: "one on its card, and one in the plan", servers: 3, moved: 2, names: names("10.8.0.71", "10.8.0.72"), card: true},
		{name: "the old addresses still work", servers: 3, moved: 3, here: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plan := addressPlan(tt.servers)
			if tt.card {
				plan = strings.Replace(plan, "cluster_address: 10.8.0.1}", "cluster_interface: wg0}", 1)
			}
			c, f := appliedRaftServers(t, strings.Replace(plan, "network: {bind_address: 0.0.0.0}\n", "", 1))
			address := func(i int, addr string) {
				m := &c.plan.Inventory.Masters[i]
				if m.ClusterInterface == "" {
					m.ClusterAddress = addr
				}
				if f.next[m.Host] = addr; !tt.here {
					f.move(m.Host, addr)
				}
			}
			hosts := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}[:tt.servers]
			for i := range hosts[:tt.moved] {
				address(i, fmt.Sprintf("10.8.0.7%d", i+1))
			}
			if tt.here {
				f.restartsOnly(t, c.limitedApply(t, nil), hosts...)
				return
			}
			patience := noPatience(t, c)
			want := "most servers have another address in the plan or on their network card than their agents, and no server sees a leader (nothing was changed).\n" +
				"  The agents of these servers still have the addresses from before, so the others do not reach them: " + tt.names + ".\n" +
				"  This run does not repair that: put the old addresses into the plan and onto the machines, and apply again. " +
				"Then change the address of one server at a time, with an apply after each"
			run := c.limitedApply(t, nil)
			if run.err == nil || run.err.Error() != want || len(f.events) != 0 {
				t.Errorf("err = %v\nwant  %s\nevents %q", run.err, want, f.events)
			}
			for host := range c.hosts {
				if changes := run.logs[host].changesBesideCalls(); len(changes) > 0 {
					t.Errorf("%s was changed: %q", host, changes)
				}
			}
			c.noLongerNew()
			r := c.runner()
			if _, err := c.previewWith(t, r); err != nil {
				t.Fatal(err)
			}
			if got := r.Notes().Refusals; !slices.Equal(got, []Refusal{{lookedOnce(want)}}) {
				t.Errorf("the plan refuses with\n%v\nwant\n%s", got, lookedOnce(want))
			}

			patience()
			for i := range hosts[:tt.moved] {
				address(i, fmt.Sprintf("10.8.0.%d", i+1))
			}
			f.restartsOnly(t, c.limitedApply(t, nil)) // the agents have these addresses
		})
	}
}

// Which address the agent of a server still has when its plan gives it another one.
func TestAddressLeft(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(n *config.NodeConfig, e *state.InstalledNode)
		want   string
	}{
		{"cluster_address", func(n *config.NodeConfig, _ *state.InstalledNode) { n.ClusterAddress = "10.8.0.71" }, "10.8.0.1"},
		{"the same address", func(*config.NodeConfig, *state.InstalledNode) {}, ""},
		{"the same address in another form", func(n *config.NodeConfig, _ *state.InstalledNode) { n.ClusterAddress = "::ffff:10.8.0.1" }, ""},
		{"host", func(n *config.NodeConfig, e *state.InstalledNode) {
			n.ClusterAddress, e.Node.ClusterAddress, n.Host = "", "", "10.0.0.71"
		}, "10.0.0.1"},
		{"a name", func(n *config.NodeConfig, _ *state.InstalledNode) { n.ClusterAddress = "server-1.example.com" }, "10.8.0.1"},
		{"another host only", func(n *config.NodeConfig, _ *state.InstalledNode) { n.Host = "10.0.0.71" }, ""},
		{"it was on a card", func(n *config.NodeConfig, e *state.InstalledNode) {
			n.ClusterAddress, e.Node.ClusterAddress, e.Node.ClusterInterface = "10.8.0.71", "", "wg0"
			e.ClusterAddress, e.AgentAddress = "10.8.0.71", "10.8.0.1" // an apply found the new one there
		}, "10.8.0.1"},
		{"no apply saw it healthy", func(n *config.NodeConfig, e *state.InstalledNode) {
			n.ClusterAddress, e.State = "10.8.0.71", state.StateInstalling
		}, ""},
		{"the first card", func(n *config.NodeConfig, _ *state.InstalledNode) {
			n.ClusterAddress, n.ClusterInterface = "", "wg0"
		}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := appliedRaftServers(t, addressPlan(1))
			r := c.read(t)
			n := &c.plan.Inventory.Masters[0]
			tt.change(n, r.installed.Nodes["s1"])
			if got, left := r.addressLeft(n); left != (tt.want != "") || left && got != tt.want {
				t.Errorf("%q, %t, want %q", got, left, tt.want)
			}
		})
	}
}

// Most cards have another address first, but the old ones still work, so there is a leader. An election
// is on at the first look. The run waits for its end, and one server restarts after the other. A run
// about a client does not ask.
func TestApply_MostServersMovedWithLeader(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(3))
	for i, m := range c.plan.Inventory.Masters {
		next := fmt.Sprintf("10.8.0.7%d", i+1)
		f.next[m.Host], f.starting[m.Host] = next, 3
		hasCards(c.hosts[m.Host], next+" wg0", m.Address()+" wg0")
	}
	const says = "    Not going on yet: most servers have another address on their network card than their agents, and no server sees a leader\n"
	if run := c.limitedApply(t, nil, "c1"); run.err != nil || strings.Contains(run.out, says) || len(f.events) != 0 {
		t.Errorf("a client: err = %v, events %q\n%s", run.err, f.events, run.out)
	}
	run := c.limitedApply(t, nil)
	f.restartsOnly(t, run, "10.0.0.1", "10.0.0.2", "10.0.0.3")
	if strings.Count(run.out, says) != 1 {
		t.Errorf("want once %q in\n%s", says, run.out)
	}
}

// The voters that did not move have to be more than half. An observer has no vote.
func TestMostMoved(t *testing.T) {
	server := func(role string) *target {
		return &target{isMaster: true, node: &config.NodeConfig{ServerSettings: &config.ServerSettings{Role: role}}}
	}
	for _, tt := range []struct {
		name                     string
		voters, moved, observers int
		want                     bool
	}{
		{"one of three", 3, 1, 0, false}, {"two of three", 3, 2, 0, true}, {"two of five", 5, 2, 0, false},
		{"one of two", 2, 1, 0, true}, {"two of four", 4, 2, 0, true}, {"none of two", 2, 0, 0, false},
		{"two of three, and observers", 3, 2, 3, true}, {"the only voter", 1, 1, 2, false},
	} {
		var servers []*target
		moved := map[*target]string{}
		for i := range tt.voters {
			servers = append(servers, server("voter"))
			if i < tt.moved {
				moved[servers[i]] = "10.8.0.1"
			}
		}
		for range tt.observers {
			servers = append(servers, server("observer"))
		}
		if got := mostMoved(servers, moved); got != tt.want {
			t.Errorf("%s: %t", tt.name, got)
		}
	}
}

// Two of three cards have another address, and the last server does not answer. An apply that cannot connect to it
// stops for that alone, and so does a plan. If only its agent does not answer, those of the others say enough.
func TestApply_MostServersMovedOneSilent(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(3))
	f.move("10.0.0.1", "10.8.0.71")
	f.move("10.0.0.2", "10.8.0.72")
	noPatience(t, c)
	silent := true
	answerFirst(c.hosts["10.0.0.3"], func(cmd string) (string, error, bool) {
		return "connection refused", errors.New("exit status 1"), silent && strings.Contains(cmd, "'operator' 'api'")
	})
	if run := c.limitedApply(t, nil); run.err == nil || !strings.HasPrefix(run.err.Error(), "most servers have another address") || len(f.events) != 0 {
		t.Errorf("its agent: err = %v, events %q", run.err, f.events)
	}
	delete(c.hosts, "10.0.0.3")
	c.noLongerNew()
	r := c.runner()
	if _, err := c.previewWith(t, r); err != nil {
		t.Fatal(err)
	}
	if got := r.Notes().Refusals; len(got) != 1 || strings.Contains(got[0].Reason, "most servers have another address") {
		t.Errorf("the plan refuses with %v", got)
	}
}

// One of the two servers that moved does not run. It starts with its new address, and that can bring the leader
// back, so the run does not stop before.
func TestApply_MovedServerStarts(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(3))
	f.move("10.0.0.1", "10.8.0.71")
	f.move("10.0.0.2", "10.8.0.72")
	stopAgent(c.hosts["10.0.0.2"])
	noPatience(t, c)
	run := c.limitedApply(t, nil)
	if !strings.Contains(run.out, "[10.0.0.2] not running: starting it") || len(f.events) == 0 {
		t.Errorf("err = %v, events %q", run.err, f.events)
	}
}

// An interrupt ends the wait for a leader before the first change.
func TestApply_InterruptedWhileMostServersMoved(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(3))
	for i, m := range c.plan.Inventory.Masters {
		f.move(m.Host, fmt.Sprintf("10.8.0.7%d", i+1))
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	run := c.limitedApplyUntil(ctx, t, func(r *Runner) {
		r.Out = lineReader(func(p []byte) (int, error) {
			if strings.Contains(string(p), "Not going on yet") {
				cancel()
			}
			return os.Stdout.Write(p)
		})
	})
	if run.err == nil || run.err.Error() != "interrupted before the first change: context canceled" || len(f.events) != 0 {
		t.Errorf("err = %v, events %q", run.err, f.events)
	}
}

// Nobody could ask the servers before the first change, and most of them moved. Then the run stops before
// the first restart, with the same way back.
func TestApply_MostServersMovedAskedLater(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(3))
	for i, m := range c.plan.Inventory.Masters {
		f.move(m.Host, fmt.Sprintf("10.8.0.7%d", i+1))
		h := c.hosts[m.Host]
		answerFirst(h, func(cmd string) (string, error, bool) {
			file, _ := h.file(agentConfig)
			return "connection refused", errors.New("exit status 1"), strings.Contains(cmd, "/v1/agent/health") && !strings.Contains(string(file), "10.8.0.71")
		})
	}
	noPatience(t, c)
	run := c.limitedApply(t, nil)
	const want = "server [10.0.0.1]: most servers have another address on their network card than their agents, and no server sees a leader.\n"
	if run.err == nil || !strings.HasPrefix(run.err.Error(), want) || !strings.Contains(run.err.Error(), "give their network cards the old addresses back and apply again") || len(f.events) != 0 {
		t.Errorf("err = %v\nwant  %s\nevents %q", run.err, want, f.events)
	}
}

// Autopilot gave the vote of a stopped server to a standby. That one moves, and nobody waits for its
// vote. The stopped server is back and has no vote yet, so the next voter waits.
func TestApply_PromotedStandbyMoved(t *testing.T) {
	c, f := appliedRaftServers(t, standbyPlan)
	stopAgent(c.hosts["10.0.0.3"])
	f.entry("10.0.0.4").voter = true
	f.entries = slices.DeleteFunc(f.entries, func(e *raftEntry) bool { return e.host == "10.0.0.3" })
	votes := f.votes
	f.votes = func(e *raftEntry) bool { return e.host == "10.0.0.3" && votes(e) }
	f.move("10.0.0.4", "10.8.0.74")
	run := c.limitedApply(t, nil)
	f.restartsOnly(t, run, "10.0.0.3", "10.0.0.4", "10.0.0.1", "10.0.0.2")
	if !strings.Contains(run.out, notRestartedYet) {
		t.Errorf("nothing waits for the vote of s3:\n%s", run.out)
	}
}

// A running server that answers nothing is repaired: the others are asked for the votes.
func TestApplyLimit_BrokenServerRestarts(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(3))
	c.hosts["10.0.0.2"].remove(agentConfig)
	broken := true
	answerFirst(c.hosts["10.0.0.2"], func(cmd string) (string, error, bool) {
		broken = broken && !strings.Contains(cmd, "systemctl restart norca")
		return "connection refused", errors.New("exit status 1"), broken && strings.Contains(cmd, "'operator' 'api'")
	})
	f.restartsOnly(t, c.limitedApply(t, nil, "s2"), "10.0.0.2")
}

// An interrupt while a run waits for the votes stops it before the next restart.
func TestApplyLimit_InterruptedBeforeVotes(t *testing.T) {
	c, f, patience := voteOfServer2(t, serversPlan(3))
	patience()
	ctx, cancel := context.WithCancel(t.Context())
	votes := f.votes
	f.votes = func(e *raftEntry) bool {
		if votes(e) {
			cancel()
		}
		return votes(e)
	}
	run := c.limitedApplyUntil(ctx, t, nil, "s1")
	if !errors.Is(run.err, context.Canceled) || len(f.events) != 0 {
		t.Errorf("err = %v, events %q\n%s", run.err, f.events, run.out)
	}
}

// lineReader sees what a run prints.
type lineReader func(p []byte) (int, error)

func (f lineReader) Write(p []byte) (int, error) { return f(p) }

// The first interrupt ends each wait before a stop, and the error tells of it. What the run waits for
// does not come here, so only the interrupt ends the wait.
func TestApplyLimit_InterruptedWhileWaiting(t *testing.T) {
	for _, tt := range []struct {
		name, plan, says string
		change           func(c *readCluster, f *raftServers)
	}{
		{"for a vote", serversPlan(3), "] not restarted yet: only 1 of the 2 voters of Raft would be left. Not among them: s2 (it has no vote" + leftOutVoter + ")\n",
			func(_ *readCluster, f *raftServers) {
				f.noVote("10.0.0.2")
				f.votes = func(*raftEntry) bool { return false }
			}},
		{"for the health of another one", serversPlan(3), "] not restarted yet: server [10.0.0.2] is not healthy (no leader elected yet)\n",
			func(_ *readCluster, f *raftServers) { f.starting["10.0.0.2"] = 1 << 30 }},
		{"for a vote that it cannot read", strings.Replace(serversPlan(3), "tls_enabled: true", "tls_enabled: true, acl: {enabled: true}", 1),
			"] not restarted yet: s2 can be without a vote, and the run cannot read that",
			func(c *readCluster, _ *raftServers) {
				c.storeToken(t, "")
				c.hosts["10.0.0.2"].files["/var/lib/norca-deployer/restart-pending"] = nil
				old := voteUnread
				voteUnread = time.Hour
				t.Cleanup(func() { voteUnread = old })
			}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := appliedRaftServers(t, tt.plan)
			c.hosts["10.0.0.1"].remove(agentConfig)
			tt.change(c, f)
			c.plan.Upgrade.HealthTimeout = 3600
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			run := c.limitedApplyUntil(ctx, t, func(r *Runner) {
				r.Out = lineReader(func(p []byte) (int, error) {
					if strings.Contains(string(p), tt.says) {
						cancel()
					}
					return os.Stdout.Write(p)
				})
			}, "s1")
			const want = "interrupted before the restart of 10.0.0.1: context canceled (rolling restart stopped; the remaining servers were not restarted)"
			if run.err == nil || run.err.Error() != want || len(f.events) != 0 {
				t.Errorf("err = %v\nwant  %s\nevents %q", run.err, want, f.events)
			}
			if strings.Count(run.out, notRestartedYet) != 1 {
				t.Errorf("want one line %q in\n%s", tt.says, run.out)
			}
		})
	}
}

// Another server needs some time to see a leader. The run says once that it waits for it.
func TestApplyLimit_OtherServerSeesLeaderLater(t *testing.T) {
	c, f := appliedRaftServers(t, serversPlan(3))
	c.hosts["10.0.0.1"].remove(agentConfig)
	f.starting["10.0.0.2"] = 10
	run := c.limitedApply(t, nil, "s1")
	f.restartsOnly(t, run, "10.0.0.1")
	if want := "    [10.0.0.1] not restarted yet: server [10.0.0.2] is not healthy (no leader elected yet)\n"; strings.Count(run.out, want) != 1 || strings.Count(run.out, notRestartedYet) != 1 {
		t.Errorf("want once %q in\n%s", want, run.out)
	}
}

// Nobody can read the votes without a management token. A server that can have lost its vote before
// the run gets the time of autopilot before the first restart.
func TestApply_VotesUnreadBeforeFirstRestart(t *testing.T) {
	aclPlan := strings.Replace(standbyPlan, "tls_enabled: true", "tls_enabled: true, acl: {enabled: true}", 1)
	marked := func(c *readCluster, host string) {
		c.hosts[host].files["/var/lib/norca-deployer/restart-pending"] = nil
	}
	for _, tt := range []struct {
		name   string
		change func(c *readCluster, f *raftServers)
		limit  []string
		order  []string
		who    string // of the warning, "" for none
	}{
		{"a restart that is open, left out", func(c *readCluster, f *raftServers) {
			marked(c, "10.0.0.2")
			f.noVote("10.0.0.2")
		}, []string{"s1", "s3"}, []string{"10.0.0.1", "10.0.0.3"}, "s2"},
		{"a restart that is open", func(c *readCluster, f *raftServers) {
			marked(c, "10.0.0.2")
			f.noVote("10.0.0.2")
		}, nil, []string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4"}, "s2"},
		{"started again with another address", func(_ *readCluster, f *raftServers) {
			f.startedAgain("10.0.0.2", "10.8.0.72")
			f.startedAgain("10.0.0.3", "10.8.0.73")
			f.noVote("10.0.0.3")
		}, nil, []string{"10.0.0.2", "10.0.0.3", "10.0.0.1", "10.0.0.4"}, "s3"},
		{"started by this run", func(c *readCluster, f *raftServers) {
			stopAgent(c.hosts["10.0.0.3"])
			f.noVote("10.0.0.3")
		}, nil, []string{"10.0.0.3", "10.0.0.1", "10.0.0.2", "10.0.0.4"}, "s3"},
		{"started by this run with another address", func(c *readCluster, f *raftServers) { // it had its wait
			stopAgent(c.hosts["10.0.0.3"])
			f.move("10.0.0.3", "10.8.0.73")
		}, nil, []string{"10.0.0.3", "10.0.0.1", "10.0.0.2", "10.0.0.4"}, ""},
		{"only the server that restarts", func(_ *readCluster, f *raftServers) { f.move("10.0.0.2", "10.8.0.72") },
			[]string{"s2"}, []string{"10.0.0.2"}, ""},
		{"only a standby", func(c *readCluster, _ *raftServers) { marked(c, "10.0.0.4") },
			[]string{"s1"}, []string{"10.0.0.1"}, ""},
		{"no server", func(*readCluster, *raftServers) {}, nil, []string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := appliedRaftServers(t, aclPlan)
			c.storeToken(t, "")
			shortVoteUnread(t)
			f.token = "the-management-token"
			f.votes = func(e *raftEntry) bool { return e.host != "10.0.0.4" && time.Since(e.since) > 30*time.Millisecond }
			for host, h := range c.hosts {
				if host != "10.0.0.9" {
					h.remove(agentConfig)
				}
			}
			tt.change(c, f)
			run := c.limitedApply(t, nil, tt.limit...)
			f.restartsOnly(t, run, tt.order...)
			says := "[WARN] [" + first(tt.order, tt.who) + "] not restarted yet: " + tt.who + " can be without a vote, and the run cannot read that " +
				"(the deployer has no management token of this cluster): waiting 60ms, as long as autopilot needs by default\n"
			if got := strings.Count(run.out, "not restarted yet"); got != 0 && tt.who == "" || tt.who != "" && (got != 1 || !strings.Contains(run.out, says)) {
				t.Errorf("want %q in\n%s", says, run.out)
			}
		})
	}
}

// Time does not bring back the vote of a server that nobody reaches, so nobody waits for it before the
// restart of another one.
func TestApply_VotesUnreadOfLostServers(t *testing.T) {
	c, f := appliedRaftServers(t, strings.Replace(serversPlan(5), "tls_enabled: true", "tls_enabled: true, acl: {enabled: true}", 1))
	c.storeToken(t, "")
	shortVoteUnread(t)
	f.token = "the-management-token"
	f.votes = func(e *raftEntry) bool { return time.Since(e.since) > 30*time.Millisecond }
	f.move("10.0.0.2", "10.8.0.72")
	f.move("10.0.0.3", "10.8.0.73")
	run := c.limitedApply(t, nil)
	f.restartsOnly(t, run, "10.0.0.2", "10.0.0.3", "10.0.0.1", "10.0.0.4", "10.0.0.5")
	if strings.Contains(run.out, notRestartedYet) {
		t.Errorf("it waits:\n%s", run.out)
	}
}

// first is the first server that restarts, or the one after it, if the run started that one itself.
func first(order []string, started string) string {
	if order[0] == "10.0.0.3" && started == "s3" {
		return order[1]
	}
	return order[0]
}

// noVote takes the vote of a server.
func (f *raftServers) noVote(host string) {
	e := f.entry(host)
	e.voter, e.since = false, time.Now()
}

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

// How many voters are left without a server.
func TestVotersWithout(t *testing.T) {
	voter := func(name, addr string) raftServer {
		return raftServer{Node: name, Address: addr + ":4647", Voter: true}
	}
	s1, s2, s3 := voter("s1.eu", "10.8.0.1"), voter("s2.eu", "10.8.0.2"), voter("s3.eu", "10.8.0.3")
	mute := func(s raftServer) raftServer {
		s.Voter = false
		return s
	}
	for _, tt := range []struct {
		name    string
		servers []raftServer
		noName  bool   // of s1 in the plan
		card    string // the address that the card of s3 has since its agent started
		noCard  bool   // in the plan
		down    string // the address of a server that is not healthy
		why     string
		gone    []string // what the way out can take out of Raft
	}{
		{name: "all vote", servers: []raftServer{s1, s2, s3}},
		{name: "one whose card has another address", servers: []raftServer{s1, s2, s3}, card: "10.8.0.73"},
		{name: "one has none", servers: []raftServer{s1, s2, mute(s3)},
			why: "only 1 of the 2 voters of Raft would be left. Not among them: s3 (it has no vote)"},
		{name: "one is not there", servers: []raftServer{s1, s2},
			why: "only 1 of the 2 voters of Raft would be left. Not among them: s3 (it has no vote)"},
		{name: "it has no vote itself", servers: []raftServer{mute(s1), s2, s3}},
		{name: "it is not there itself", servers: []raftServer{s2, s3}},
		{name: "twice there", servers: []raftServer{s1, voter("(unknown)", "10.0.0.1"), s2, s3},
			why: "only 2 of the 4 voters of Raft would be left. Not among them: 10.0.0.1:4647 (no server is there any more)", gone: []string{"10.0.0.1:4647"}},
		{name: "another one is twice there", servers: []raftServer{s1, s2, voter("s3.eu", "10.0.0.33"), voter("(unknown)", "10.0.0.3")}, noCard: true,
			why: "only 2 of the 4 voters of Raft would be left. Not among them: 10.0.0.3:4647 (no server is there any more)", gone: []string{"10.0.0.3:4647"}},
		{name: "one that is not healthy and not in the plan", servers: []raftServer{s1, s2, s3, voter("s8.eu", "10.8.0.8")}, down: "10.8.0.8:4647",
			why: "only 2 of the 4 voters of Raft would be left. Not among them: s8.eu (it is not healthy)", gone: []string{"10.8.0.8:4647"}},
		{name: "others that leave the plan", servers: []raftServer{s1, mute(s2), mute(s3), voter("s8.eu", "10.8.0.8"), voter("s9.eu", "10.8.0.9")}},
		{name: "one that is gone", servers: []raftServer{s1, s2, s3, voter("(unknown)", "10.7.0.9")},
			why: "only 2 of the 4 voters of Raft would be left. Not among them: 10.7.0.9:4647 (no server is there any more)", gone: []string{"10.7.0.9:4647"}},
		{name: "one that is gone, of five", servers: []raftServer{s1, s2, s3, voter("s8.eu", "10.8.0.8"), voter("(unknown)", "10.7.0.9")}},
		{name: "half is not enough", servers: []raftServer{s1, s2, mute(s3), voter("s8.eu", "10.8.0.8"), voter("s1.eu", "10.8.0.99")},
			why: "only 2 of the 4 voters of Raft would be left. Not among them: s3 (it has no vote)"},
		{name: "one with the address of before", servers: []raftServer{s1, s2, voter("s3.eu", "10.0.0.3")},
			why: "only 1 of the 3 voters of Raft would be left. Not among them: s3 (the others still have its old address)"},
		{name: "nobody knows its name", servers: []raftServer{voter("machine-1.eu", "10.7.0.1"), s2, mute(s3)}, noName: true,
			why: "only 1 of the 2 voters of Raft would be left. Not among them: s3 (it has no vote)"},
		{name: "nobody knows its name, and it has no vote", servers: []raftServer{mute(voter("machine-1.eu", "10.8.0.1")), s2, s3}, noName: true},
		{name: "nobody knows its name, and all vote", servers: []raftServer{voter("machine-1.eu", "10.7.0.1"), s2, s3}, noName: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plan := serversPlan(3)
			if tt.noCard {
				plan = strings.ReplaceAll(plan, ", cluster_interface: wg0", "")
			}
			c := appliedCardCluster(t, plan)
			r := c.runner()
			var err error
			if r.installed, err = state.OpenReadOnly(c.plan, nil).LoadInstalled("eu"); err != nil {
				t.Fatal(err)
			}
			if tt.noName {
				c.plan.Inventory.Masters[0].Hostname = ""
			}
			if tt.card != "" {
				c.plan.Inventory.Masters[2].FoundAddress = tt.card
			}
			masters := r.targets(c.plan.Inventory.Masters, true)
			for i, s := range tt.servers {
				tt.servers[i].down = s.Address == tt.down
			}
			got, gone := r.votersMissing(tt.servers, masters[0], masters, nil)
			var addrs []string
			for _, s := range gone {
				addrs = append(addrs, s.Address)
			}
			if got != tt.why || !slices.Equal(addrs, tt.gone) {
				t.Errorf("got  %q, gone %q\nwant %q, gone %q", got, addrs, tt.why, tt.gone)
			}
		})
	}
}
