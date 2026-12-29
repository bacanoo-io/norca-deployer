// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// oneVoterPlan is threeServersPlan with one server that can start a cluster.
var oneVoterPlan = strings.NewReplacer(
	"hostname: s2}", "hostname: s2, server_settings: {role: observer}}",
	"hostname: s3,", "hostname: s3, server_settings: {role: standby},",
).Replace(threeServersPlan)

// A voter with an empty disk makes a new cluster, also beside a standby or an observer that
// still has the state. So no run starts one while no other voter runs.
func TestApply_NoVoterRuns(t *testing.T) {
	const (
		voter, observer, standby = "10.0.0.1", "10.0.0.2", "10.0.0.3"

		beside = "A voter with an empty disk makes a new cluster beside the server that still has the state"
	)
	const (
		raftDir  = "/var/lib/norca/server/raft"
		none     = "it knows no cluster"
		leads    = "it knows only a leader"
		noLeader = "its cluster has no leader"
		silent   = "its API does not answer"
		broken   = "its API answers with an error"
		empty    = "no voter of the plan runs, %s, and %s has no /var/lib/norca/server/raft (nothing was changed).\n"
	)
	twoVoters := strings.Replace(threeServersPlan, "hostname: s2}", "hostname: s2, server_settings: {role: observer}}", 1)
	never := func(nodes map[string]*state.InstalledNode) {
		for _, key := range []string{"s1", "s2", "s3"} {
			delete(nodes, key)
		}
	}
	for _, tt := range []struct {
		name    string
		plan    string
		limit   []string
		stopped []string
		list    func(nodes map[string]*state.InstalledNode)
		leaving []config.DecommissionNode
		flag    bool
		state   []string          // the hosts whose disk has the state of a server
		says    map[string]string // what a running server says of its cluster, if not its servers
		badDisk bool              // the one of the voter cannot be read
		want    []string          // of the refusal, none if the run goes on
		starts  []string
	}{
		{name: "the voter is selected", limit: []string{"s1"}, stopped: []string{voter},
			want: []string{"no voter of the plan runs, and a run with --limit never starts a cluster (nothing was changed)", "The servers that run are no voters in the plan: s2, s3.\n", beside, "--start-stopped-cluster"}},
		{name: "all servers are selected", limit: []string{"role=master"}, stopped: []string{voter, standby},
			want: []string{"no voter of the plan runs", "The servers that run are no voters in the plan: s2.\n", beside}},
		{name: "no apply installed the voter that is selected", limit: []string{"s1"}, stopped: []string{voter},
			list: func(nodes map[string]*state.InstalledNode) { delete(nodes, "s1") },
			want: []string{"no voter of the plan runs", beside}},
		{name: "a limited run that starts an observer", limit: []string{"s2"}, stopped: []string{observer}, starts: []string{observer}},
		{name: "a limited run that starts an observer and leaves out the voter", limit: []string{"s2"}, stopped: []string{voter, observer}, starts: []string{observer}},
		{name: "a limited run that starts no server", limit: []string{"c1"}, stopped: []string{voter}},
		{name: "another voter runs", plan: threeServersPlan, limit: []string{"s1"}, stopped: []string{voter, observer}, starts: []string{voter}},

		{name: "a full run", stopped: []string{voter},
			want: []string{"no voter of the plan runs, and an earlier apply installed s1, s2, s3 (nothing was changed)", "The servers that run are no voters in the plan: s2, s3.\n", beside, "--start-stopped-cluster"}},
		{name: "a full run, and no apply installed the voter", stopped: []string{voter},
			list: func(nodes map[string]*state.InstalledNode) { nodes["s1"].State = state.StateInstalling },
			want: []string{"an earlier apply installed s2, s3 (nothing was changed)", beside}},
		{name: "a full run with the word of the operator", stopped: []string{voter, standby}, flag: true,
			state: []string{voter}, starts: []string{voter, standby}},
		{name: "a full run with the word of the operator, and the disk is empty", stopped: []string{voter, standby}, flag: true,
			want: []string{fmt.Sprintf(empty, "s2 already belongs to a cluster", "s1"), beside, "start its agent by hand and apply again", "stop the agent on s2, remove its data directory"}},

		{name: "a new list, and the disk of the voter is empty", stopped: []string{voter}, list: never,
			want: []string{fmt.Sprintf(empty, "s2, s3 already belong to a cluster", "s1"), beside, "stop the agents on s2, s3, remove their data directories"}},
		{name: "a new list, and only one of the others belongs to a cluster", stopped: []string{voter}, list: never,
			says: map[string]string{observer: none}, want: []string{fmt.Sprintf(empty, "s3 already belongs to a cluster", "s1")}},
		{name: "a new list, and one of the others knows only a leader", stopped: []string{voter}, list: never,
			says: map[string]string{observer: leads, standby: none}, want: []string{fmt.Sprintf(empty, "s2 already belongs to a cluster", "s1")}},
		{name: "a new list, and the voter has its state", stopped: []string{voter}, list: never, state: []string{voter}, starts: []string{voter}},
		{name: "a first installation goes on", stopped: []string{voter}, list: never,
			says: map[string]string{observer: none, standby: none}, starts: []string{voter}},
		{name: "a new list, and the cluster of the others has no leader", stopped: []string{voter}, list: never,
			says: map[string]string{observer: noLeader, standby: noLeader}, want: []string{fmt.Sprintf(empty, "s2, s3 already belong to a cluster", "s1")}},
		{name: "a new list, and a server answers with an error", stopped: []string{voter}, list: never, says: map[string]string{standby: broken},
			want: []string{"cannot tell whether s3 belongs to a cluster (nothing was changed): ", "HTTP 500: out of order"}},
		{name: "a new list, and a server does not say it", stopped: []string{voter}, list: never, says: map[string]string{observer: silent},
			want: []string{"cannot tell whether s2 belongs to a cluster (nothing was changed): ", "connection refused", "stop its agent and apply again"}},
		{name: "a new list, and the disk cannot be read", stopped: []string{voter}, list: never, badDisk: true,
			want: []string{"cannot tell whether s1 has the state of a cluster (nothing was changed): ", "permission denied"}},
		{name: "one of two voters has its state", plan: twoVoters, stopped: []string{voter, standby}, list: never, state: []string{voter},
			want: []string{fmt.Sprintf(empty, "s2 already belongs to a cluster", "s3")}},
		{name: "both voters have their state", plan: twoVoters, stopped: []string{voter, standby}, list: never, state: []string{voter, standby},
			starts: []string{voter, standby}},
		{name: "a new list, and one of two voters runs", plan: twoVoters, stopped: []string{standby}, list: never, starts: []string{standby}},
		{name: "a full run that starts an observer", stopped: []string{observer}, starts: []string{observer}},
		{name: "a full run, and another voter runs", plan: threeServersPlan, stopped: []string{voter, observer}, starts: []string{voter, observer}},
		{name: "a full run that replaces the voter", stopped: []string{voter}, flag: true,
			leaving: []config.DecommissionNode{{Host: "10.0.0.9", Hostname: "old", Connection: config.ConnectionConfig{SSHUser: "root"}, Role: config.RoleMaster}},
			want:    []string{"no voter of the plan runs, and inventory.decommission has the servers old", "(nothing was changed)"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.plan == "" {
				tt.plan = oneVoterPlan
			}
			c, f := appliedThreeServers(t, tt.plan)
			f.applies = true
			c.plan.Inventory.Decommission = tt.leaving
			if tt.list != nil {
				c.changeList(t, tt.list)
			}
			for _, host := range tt.stopped {
				stopAgent(c.hosts[host])
			}
			for _, host := range tt.state {
				c.hosts[host].dirs[raftDir] = true
			}
			if tt.badDisk {
				c.hosts[voter].unreadable = raftDir
			}
			for host, says := range tt.says {
				answerFirst(c.hosts[host], func(cmd string) (string, error, bool) {
					leader := strings.Contains(cmd, "/v1/status/leader?stale")
					switch {
					case !leader && (says == noLeader || !strings.Contains(cmd, "/v1/status/peers?stale")):
						return "", nil, false
					case says == broken:
						return "< HTTP/1.1 500 Internal Server Error\nout of order", nil, true
					case says == silent:
						return "connection refused", errors.New("exit status 1"), true
					case !leader:
						return answer200 + "[]", nil, true
					case says == leads:
						return answer200 + `"10.0.0.1:4647"`, nil, true
					}
					return answer200 + `""`, nil, true
				})
			}

			var notes Notes
			if !tt.flag { // plan has no such flag
				_, notes, _ = c.limitedPreview(t, tt.limit...)
			}
			run := c.limitedApply(t, func(r *Runner) { r.StartStoppedCluster = tt.flag }, tt.limit...)
			if len(tt.want) == 0 {
				// The plan asks for --yes, as the release of the test has no version.
				if run.err != nil || len(notes.Refusals) > 0 && strings.Contains(notes.Refusals[0].Reason, "voter") {
					t.Fatalf("err %v, the plan refuses %q\n%s", run.err, notes.Refusals, run.out)
				}
				for _, host := range []string{voter, observer, standby} {
					want := 0
					for _, s := range tt.starts {
						if s == host {
							want = 1
						}
					}
					if n := run.logs[host].restarts(); n != want {
						t.Errorf("%s: %d restarts, want %d", host, n, want)
					}
				}
				if aside, _ := filepath.Glob(filepath.Join(c.plan.BaseDir(), config.StateDirName, "*.before-*")); len(aside) > 0 {
					t.Errorf("records were set aside: %q", aside)
				}
				return
			}
			for _, want := range tt.want {
				if run.err == nil || !strings.Contains(run.err.Error(), want) {
					t.Fatalf("err %v, want %q", run.err, want)
				}
			}
			if !tt.flag && (len(notes.Refusals) != 1 || notes.Refusals[0].Reason != run.err.Error()) {
				t.Errorf("the plan refuses %q, and the apply says %v", notes.Refusals, run.err)
			}
			for host, l := range run.logs {
				got := slices.DeleteFunc(l.changes(), func(line string) bool { // the private file of a question to the API
					return line == "> /var/lib/norca-deployer/ 0700" || strings.HasPrefix(line, "$ rm -f '/var/lib/norca-deployer/X.env' #")
				})
				if len(got) > 0 {
					t.Errorf("%s was changed: %q", host, got)
				}
			}
		})
	}
}

// A server that is an observer in the plan and was a voter until now still votes. The text does not
// say that it has no vote, and says how its role can change.
func TestApply_RoleOfRunningVoterChanges(t *testing.T) {
	const how = "  The last apply installed these as voters, and they vote until they start again with their new role: s1.\n" +
		"  To replace a voter, add the new one to the plan first, and change the role of the old one in a later apply.\n"
	for _, tt := range []struct {
		name  string
		limit []string
		list  func(nodes map[string]*state.InstalledNode)
		want  bool
	}{
		{name: "a full run", want: true},
		{name: "a limited run", limit: []string{"s2"}, want: true},
		{name: "it is an observer in the list too", list: func(nodes map[string]*state.InstalledNode) {
			nodes["s1"].Node.ServerSettings = &config.ServerSettings{Role: config.ServerRoleObserver}
		}},
		{name: "no apply ended with it", list: func(nodes map[string]*state.InstalledNode) {
			nodes["s1"].State = state.StateInstalling
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := appliedThreeServers(t, oneVoterPlan)
			if tt.list != nil {
				c.changeList(t, tt.list)
			}
			c.plan.Inventory.Masters[0].ServerSettings = &config.ServerSettings{Role: config.ServerRoleObserver}
			c.plan.Inventory.Masters[1].ServerSettings = nil // the new voter
			for _, host := range []string{"10.0.0.2", "10.0.0.3"} {
				stopAgent(c.hosts[host])
			}
			err := c.limitedApply(t, nil, tt.limit...).err
			if err == nil || !strings.Contains(err.Error(), "The servers that run are no voters in the plan: s1.\n") {
				t.Fatalf("err %v", err)
			}
			if strings.Contains(err.Error(), how) != tt.want || strings.Contains(err.Error(), "have no vote") {
				t.Errorf("want the way to change the role: %t, err %v", tt.want, err)
			}
		})
	}
}

// The last voter stops between the check and the start: the run starts none then either, and
// does not say that nothing was changed.
func TestApply_NoVoterRunsAnyMore(t *testing.T) {
	for _, limited := range []bool{true, false} {
		r, masters, _, cluster := testRunner(t, 3, 0)
		r.store = state.New(r.plan, nil)
		r.installed = &state.Installed{Nodes: map[string]*state.InstalledNode{"10.0.0.3": {State: state.StateInstalled}}}
		masters[2].node.ServerSettings = &config.ServerSettings{Role: config.ServerRoleObserver}
		masters[2].wasRunning = true
		if limited {
			r.Selection = selected(t, r.plan, "10.0.0.2")
			masters[0].leftOut, masters[2].leftOut = true, true
		}
		err := r.restartMasters(t.Context(), masters)
		if err == nil || !strings.Contains(err.Error(), "no voter of the plan runs") || !strings.Contains(err.Error(), "(no agent was started)") || len(cluster.events) > 0 {
			t.Errorf("limited %t: err %v, events %q", limited, err, cluster.events)
		}
	}
}

// The same for a voter with an empty disk, which no list of installed nodes stops.
func TestApply_EmptyVoterBeforeStart(t *testing.T) {
	for _, full := range []bool{false, true} {
		r, masters, _, cluster := testRunner(t, 2, 0)
		r.installed = &state.Installed{Nodes: map[string]*state.InstalledNode{}}
		masters[1].node.ServerSettings = &config.ServerSettings{Role: config.ServerRoleObserver}
		masters[1].wasRunning = true
		if full {
			if err := masters[0].conn.MkdirAll("/var/lib/norca/server/raft", 0); err != nil {
				t.Fatal(err)
			}
		}
		err := r.restartMasters(t.Context(), masters)
		if full {
			if err != nil || !slices.Contains(cluster.events, "restart 10.0.0.1") {
				t.Errorf("with its state: err %v, events %q", err, cluster.events)
			}
		} else if err == nil || !strings.Contains(err.Error(), "10.0.0.1 has no /var/lib/norca/server/raft (no agent was started)") || len(cluster.events) > 0 {
			t.Errorf("err %v, events %q", err, cluster.events)
		}
	}
}
