// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const (
	closedPortFile    = "/var/lib/norca-deployer/closed-port"
	closedPortWindows = `C:\ProgramData\norca-deployer\closed-port`
	closedPortText    = "port 4647\nprogram nft\n"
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

// An apply takes away what a restore left closed, whether or not the plan has firewall rules, and
// a plan says so before.
func TestApply_OpensClosedPort(t *testing.T) {
	c := closedCluster(t)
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
