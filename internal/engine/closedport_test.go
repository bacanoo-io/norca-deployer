// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const (
	closedPortFile    = "/var/lib/norca-deployer/closed-port"
	closedPortWindows = `C:\ProgramData\norca-deployer\closed-port`
	closedPortText    = "restore 0a1b2c3d\nregion eu-1\nsince 2026-12-30T09:15:00Z\nport 4647\nprogram nft\n"
	portIsOpenAgain   = "firewall: the port that a restore closed is open again"
)

// opensPort says whether a command takes the rule of a restore away.
func opensPort(cmd string) bool { return strings.Contains(cmd, "echo 'norca removed'") }

// closedCluster is a cluster after an apply whose server has a port that a restore closed. The
// client has the same file, which nobody made there.
func closedCluster(t *testing.T) *readCluster {
	t.Helper()
	c := newReadCluster(t, readOnlyPlan)
	c.apply(t)
	for _, h := range c.hosts {
		h.files[closedPortFile] = []byte(closedPortText)
	}
	return c
}

// endedRestore makes the directory of the plan the one of the restore, which came to its end.
func (c *readCluster) endedRestore(t *testing.T) {
	t.Helper()
	c.endedRestoreOf(t, "0a1b2c3d")
}

func (c *readCluster) endedRestoreOf(t *testing.T, id string) {
	t.Helper()
	store, err := state.Open(c.plan, nil)
	if err == nil {
		err = store.EndRestore(&state.Restore{ID: id, Region: c.plan.Metadata.Region})
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) { // no restore ran here
		t.Fatal(err)
	}
}

// An apply takes away what a restore left closed, whether or not the plan has firewall rules, and
// a plan says so before.
func TestApply_OpensClosedPort(t *testing.T) {
	c := closedCluster(t)
	c.endedRestore(t)
	if c.plan.Tuning.ApplyFirewallRules {
		t.Fatal("the plan of the test has firewall rules")
	}
	for _, n := range c.preview(t) {
		has := slices.ContainsFunc(n.Changes, func(ch PlanChange) bool { return ch.Kind == "run" && ch.What == portIsOpenAgain })
		if server := n.Host == "10.0.0.1"; has != server {
			t.Errorf("the plan of %s: %v, want %v: %+v", n.Host, has, server, n.Changes)
		}
	}

	server := c.hosts["10.0.0.1"]
	server.answer = func(cmd string) (string, error, bool) {
		if opensPort(cmd) {
			delete(server.files, closedPortFile)
			return "norca removed\n", nil, true
		}
		return healthyAgent(cmd)
	}
	const says = "[10.0.0.1] a restore left the RPC port closed: it is open again"
	if out := c.applyKeep(t); !strings.Contains(out, says) {
		t.Errorf("the apply says nothing of the port:\n%s", out)
	}
	if slices.ContainsFunc(c.hosts["10.0.0.4"].cmds, opensPort) {
		t.Error("the apply opens a port on a client")
	}
	server.cmds = nil
	if out := c.applyKeep(t); strings.Contains(out, "a restore left") || slices.ContainsFunc(server.cmds, opensPort) {
		t.Errorf("the next apply does it again:\n%s", out)
	}
}

// A server whose port stays closed cannot join, so no agent restarts.
func TestApply_ClosedPortStays(t *testing.T) {
	c := closedCluster(t)
	c.endedRestore(t)
	c.hosts["10.0.0.1"].answer = func(cmd string) (string, error, bool) {
		if opensPort(cmd) {
			return "Error: no lock", errors.New("exit status 1"), true
		}
		return healthyAgent(cmd)
	}
	var err error
	out := captureStdout(t, func() { err = c.runner().Apply(t.Context()) })
	if err == nil || !strings.Contains(err.Error(), "no agent was restarted") || !strings.Contains(err.Error(), "may still be closed") ||
		!strings.Contains(err.Error(), "no lock") {
		t.Errorf("got %v\n%s", err, out)
	}
}

// A restore that another directory runs is over when that directory says so. Until then no run
// changes a server, also not one about the clients, and a plan says it before.
func TestApply_RestoreOfOtherDirectory(t *testing.T) {
	want := []string{"10.0.0.1", "the restore 0a1b2c3d of the region eu-1, which began on 2026-12-30 09:15 UTC", "nothing was changed",
		"goes on from its own directory", "systemctl stop norca", "mv '/var/lib/norca' '/var/lib/norca.restore-0a1b2c3d'", "is a disk of its own", "nft delete table inet norca_restore", "rm " + closedPortFile}
	says := func(t *testing.T, err error) {
		t.Helper()
		for _, w := range want {
			if err == nil || !strings.Contains(err.Error(), w) {
				t.Errorf("no %q in: %v", w, err)
			}
		}
	}
	for name, marker := range map[string]string{"this directory knows no restore": "", "it had another one": "ffff"} {
		for _, limit := range [][]string{nil, {"role=client"}} {
			t.Run(fmt.Sprintf("%s, limit %v", name, limit), func(t *testing.T) {
				c := closedCluster(t)
				if marker != "" {
					c.endedRestoreOf(t, marker)
				}
				if limit == nil {
					r := c.runner()
					_, _ = c.previewWith(t, r)
					if n := r.Notes(); len(n.Refusals) != 1 {
						t.Errorf("the plan refuses %+v", n.Refusals)
					} else {
						says(t, errors.New(n.Refusals[0].Reason))
					}
				}
				before := map[string]map[string][]byte{}
				for host, h := range c.hosts {
					before[host], h.writes = filesOf(h), 0
				}
				run := c.limitedApply(t, nil, limit...)
				says(t, run.err)
				for host, h := range c.hosts {
					if h.writes > 0 || !maps.EqualFunc(before[host], filesOf(h), slices.Equal[[]byte]) || slices.ContainsFunc(h.cmds, opensPort) {
						t.Errorf("%s was changed", host)
					}
				}
			})
		}
	}
}

// The port opens last: the server can run with an empty state, and a client that reaches it drops
// its tasks. The plan here can have another data directory than the server.
func TestApply_RestoreByHand(t *testing.T) {
	c := closedCluster(t)
	h := c.hosts["10.0.0.1"]
	h.files[agentConfig] = []byte("data_dir = \"/mnt/norca data\"\n")
	run := c.limitedApply(t, nil)
	rest := fmt.Sprint(run.err)
	for _, want := range []string{"run these commands", "systemctl stop norca", "mv '/mnt/norca data' '/mnt/norca data.restore-0a1b2c3d'",
		"nft delete table inet norca_restore", "rm " + closedPortFile, "Leave them out only if the restore had reached step 10", "begin a new restore"} {
		_, after, ok := strings.Cut(rest, want)
		if !ok {
			t.Fatalf("no %q at its place in: %v", want, run.err)
		}
		rest = after
	}
	h.files[agentConfig] = []byte("data_dir = {")
	if run := c.limitedApply(t, nil); !strings.Contains(fmt.Sprint(run.err), "mv '/var/lib/norca' ") {
		t.Errorf("nobody can read the file: %v", run.err)
	}
}

// A run about clients does not open the port, so it says that the server is still closed.
func TestApply_LimitedLeavesClosedPort(t *testing.T) {
	const says = "The server s1 keeps its closed RPC port"
	c := closedCluster(t)
	c.endedRestore(t)
	run := c.limitedApply(t, nil, "role=client")
	if run.err != nil || !strings.Contains(run.out, says) || len(c.hosts["10.0.0.1"].files[closedPortFile]) == 0 {
		t.Errorf("got %v\n%s", run.err, run.out)
	}
	delete(c.hosts["10.0.0.1"].files, closedPortFile)
	if run := c.limitedApply(t, nil, "role=client"); run.err != nil || strings.Contains(run.out, "closed RPC port") {
		t.Errorf("nothing is closed: %v\n%s", run.err, run.out)
	}
}

// status says of a server that a restore closed it, and whether the next apply opens it.
func TestStatus_ClosedPort(t *testing.T) {
	c := closedCluster(t)
	lines := func() map[string]StatusLine {
		t.Helper()
		rep, err := c.runner().Status(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		res := map[string]StatusLine{}
		for _, l := range rep.Nodes {
			res[l.Host] = l
		}
		return res
	}
	const text = "closed its RPC port"
	got := lines()
	if l := got["10.0.0.1"]; l.Level != LevelWarn || !strings.Contains(l.Detail, "the restore 0a1b2c3d of the region eu-1") || !strings.Contains(l.Detail, text) || strings.Contains(l.Detail, "next apply") {
		t.Errorf("the restore runs: %+v", l)
	}
	if l := got["10.0.0.4"]; strings.Contains(l.Detail, text) {
		t.Errorf("a client: %+v", l)
	}
	c.endedRestore(t)
	if l := lines()["10.0.0.1"]; l.Level != LevelWarn || !strings.Contains(l.Detail, text+", and the next apply opens it") {
		t.Errorf("the restore is over: %+v", l)
	}
	c.hosts["10.0.0.1"].files[closedPortFile] = []byte("port")
	if l := lines()["10.0.0.1"]; l.Level != LevelWarn || !strings.Contains(l.Detail, "is damaged") {
		t.Errorf("a damaged file: %+v", l)
	}
	delete(c.hosts["10.0.0.1"].files, closedPortFile)
	if l := lines()["10.0.0.1"]; strings.Contains(l.Detail, "RPC port") {
		t.Errorf("nothing is closed: %+v", l)
	}
}

// A file that nobody can read tells of a rule all the same.
func TestApply_ClosedPortDamaged(t *testing.T) {
	c := closedCluster(t)
	c.endedRestore(t)
	c.hosts["10.0.0.1"].files[closedPortFile] = []byte("port")
	run := c.limitedApply(t, nil)
	if run.err == nil || !strings.Contains(run.err.Error(), "nothing was changed") || !strings.Contains(run.err.Error(), closedPortFile+" is damaged") {
		t.Errorf("got %v", run.err)
	}
}

// The rule goes before the directory of the deployer, where the file is that tells of it. The
// other firewall rules of a node stay when it leaves, but nobody would look for this one again.
func TestUninstall_OpensClosedPort(t *testing.T) {
	plan := loadPlan(t, restartPendingPlan)
	for platformName, file := range map[string]string{"linux": closedPortFile, "windows": closedPortWindows} {
		windows := platformName == "windows"
		d := &config.DecommissionNode{Hostname: "s2", Host: "10.9.0.2"}
		d.Platform = platformName
		conn := connector.NewFakeConnector()
		conn.Responses["if (Get-Service -Name norca"] = "absent"
		conn.Files[file] = []byte(closedPortText)
		n := &decomNode{conn: conn, drivers: &platform.Drivers{Service: service.For(windows)}, paths: storage.ResolveNodePaths(&d.NodeConfig, plan)}
		if err := NewRunner(plan, nil).removeNorca(n, d); err != nil {
			t.Errorf("%s: %v", platformName, err)
		}
		all := strings.Join(conn.Commands, "\n")
		open, files := strings.Index(all, "delete table inet norca_restore"), strings.Index(all, "rmdir /var/lib/norca-deployer")
		if windows {
			open, files = strings.Index(all, "Remove-NetFirewallRule"), strings.Index(all, "Remove-All")
		}
		if open < 0 || files < open {
			t.Errorf("%s: the rule at %d, the files at %d of\n%s", platformName, open, files, all)
		}
	}
}

// A server of a restore that another directory runs is not taken out of the cluster either.
func TestDecommission_RestoreOfOtherDirectory(t *testing.T) {
	c := closedCluster(t)
	r := c.runner()
	r.store = state.New(c.plan, nil)
	var err error
	if r.installed, err = r.store.LoadInstalled(c.plan.Metadata.Region); err != nil {
		t.Fatal(err)
	}
	d := &config.DecommissionNode{NodeConfig: c.plan.Inventory.Masters[0], Role: config.RoleMaster}
	if n, err := r.openDecommissioned(d); err == nil || n != nil || !strings.Contains(err.Error(), "goes on from its own directory") {
		t.Errorf("got %v", err)
	}
	c.endedRestore(t)
	if n, err := r.openDecommissioned(d); err != nil || n == nil {
		t.Errorf("the restore is over: %v", err)
	}
}
