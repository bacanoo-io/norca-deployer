// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"path/filepath"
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
		want    []string // of the refusal, none if the run goes on
		starts  []string
	}{
		{name: "the voter is selected", limit: []string{"s1"}, stopped: []string{voter},
			want: []string{"no voter of the plan runs, and a run with --limit never starts a cluster (nothing was changed)", "have no vote: s2, s3", beside, "--start-stopped-cluster"}},
		{name: "all servers are selected", limit: []string{"role=master"}, stopped: []string{voter, standby},
			want: []string{"no voter of the plan runs", "have no vote: s2.", beside}},
		{name: "no apply installed the voter that is selected", limit: []string{"s1"}, stopped: []string{voter},
			list: func(nodes map[string]*state.InstalledNode) { delete(nodes, "s1") },
			want: []string{"no voter of the plan runs", beside}},
		{name: "a limited run that starts an observer", limit: []string{"s2"}, stopped: []string{observer}, starts: []string{observer}},
		{name: "a limited run that starts an observer and leaves out the voter", limit: []string{"s2"}, stopped: []string{voter, observer}, starts: []string{observer}},
		{name: "a limited run that starts no server", limit: []string{"c1"}, stopped: []string{voter}},
		{name: "another voter runs", plan: threeServersPlan, limit: []string{"s1"}, stopped: []string{voter, observer}, starts: []string{voter}},

		{name: "a full run", stopped: []string{voter},
			want: []string{"no voter of the plan runs, and an earlier apply installed s1, s2, s3 (nothing was changed)", "have no vote: s2, s3", beside, "--start-stopped-cluster"}},
		{name: "a full run, and no apply installed the voter", stopped: []string{voter},
			list: func(nodes map[string]*state.InstalledNode) { nodes["s1"].State = state.StateInstalling },
			want: []string{"an earlier apply installed s2, s3 (nothing was changed)", beside}},
		{name: "a full run with the word of the operator", stopped: []string{voter, standby}, flag: true, starts: []string{voter, standby}},
		{name: "a full run, and no apply installed a server", stopped: []string{voter}, list: never, starts: []string{voter}},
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
				if got := l.changes(); len(got) > 0 {
					t.Errorf("%s was changed: %q", host, got)
				}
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
