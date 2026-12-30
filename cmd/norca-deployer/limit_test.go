// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/engine"
)

// writesOf are the files that were written on a node.
func (c *fakeCluster) writesOf(name string) []string {
	h := c.nodes[name]
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.writes)
}

// A client that lost its configuration is repaired, and nothing else is touched.
func TestLimit_Apply(t *testing.T) {
	c := appliedPlan(t, 2)
	good := c.nodes["c1"].content(nodeHCL)
	c.nodes["c1"].mu.Lock()
	delete(c.nodes["c1"].files, nodeHCL)
	c.nodes["c1"].mu.Unlock()
	c.forgetWrites()
	before := c.nodes["c2"].Accepted.Load()

	// The release of the plan is a local file, so nobody can compare it.
	code, stdout, stderr, _ := c.applyWith("--limit", "c1")
	if code != exitError || stdout != "Limited to 1 node: c1\n" || !strings.Contains(stderr, "--yes") {
		t.Errorf("exit code %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	for name := range c.nodes {
		if got := c.writesOf(name); len(got) > 0 {
			t.Errorf("the refused run wrote on %s: %q", name, got)
		}
	}

	code, stdout, stderr, said := c.applyWith("--limit", "c1", "--yes")
	if code != exitOK || stdout != "Limited to 1 node: c1\n" || stderr != "" {
		t.Errorf("exit code %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if got := c.nodes["c1"].content(nodeHCL); got != good || good == "" {
		t.Errorf("the configuration of c1 is %q", got)
	}
	for _, name := range []string{"s1", "c2"} {
		if got := c.writesOf(name); len(got) > 0 {
			t.Errorf("%s was written: %q", name, got)
		}
	}
	if c.nodes["c2"].Accepted.Load() != before {
		t.Error("c2 was connected")
	}
	for _, want := range []string{"\n    Left out: s1, c2\n", "without --limit", "[SUCCESS] The selected nodes are deployed: c1\n"} {
		if !strings.Contains(said, want) {
			t.Errorf("no %q in:\n%s", want, said)
		}
	}
	if code, stdout, _ := c.readPlan("--detailed-exitcode"); code != exitOK {
		t.Errorf("after it: exit code %d\n%s", code, stdout)
	}
}

// A client is repaired while one of three servers does not answer. Nobody can compare its release,
// so the run needs --yes, and a plan says so with the words of the apply. With two such servers
// the run stops in any case.
func TestLimit_SilentServer(t *testing.T) {
	c := newFakeServers(t, readHead, 3, 1, nil)
	for _, h := range c.nodes {
		h.set(func(cmd string) (string, uint32, bool) {
			return httpOK + `["127.0.0.1:4647","127.0.0.2:4647","127.0.0.3:4647"]`, 0, strings.Contains(cmd, "/v1/status/peers")
		})
	}
	c.apply()
	good := c.nodes["c1"].content(nodeHCL)
	c.nodes["c1"].edit(t, nodeHCL, good, "")
	stop := func(name string) {
		c.nodes[name].Stop()
		c.nodes[name].Break()
	}
	refused := func(says string, args ...string) {
		t.Helper()
		c.forgetWrites()
		code, _, stderr, _ := c.applyWith(append(args, "--limit", "c1")...)
		if code != exitError || !strings.Contains(stderr, says) {
			t.Errorf("exit code %d, stderr %q, want %q", code, stderr, says)
		}
		for name := range c.nodes {
			if got := c.writesOf(name); len(got) > 0 {
				t.Errorf("the refused run wrote on %s: %q", name, got)
			}
		}
		code, stdout, _ := c.readPlan("--limit", "c1", "--detailed-exitcode")
		if code != exitBlocked || !strings.Contains(stdout, "\nAn apply stops:\n  ! ") || !strings.Contains(stdout, says) {
			t.Errorf("the plan: exit code %d, want %q in\n%s", code, says, stdout)
		}
	}

	stop("s2")
	refused("release.source local-path has no version to compare; the server s2 does not answer.\n")
	if _, _, stderr := c.readPlan("--limit", "c1"); !strings.Contains(stderr, "the server s2 does not answer, and the run goes on without it") {
		t.Errorf("the plan has no warning: %q", stderr)
	}
	code, _, stderr, said := c.applyWith("--limit", "c1", "--yes")
	if code != exitOK || stderr != "" || c.nodes["c1"].content(nodeHCL) != good {
		t.Errorf("exit code %d, stderr %q\n%s", code, stderr, said)
	}
	for _, want := range []string{"[WARN] the server s2 does not answer, and the run goes on without it, as 2 of 3 servers answer and the cluster has a leader: ",
		"\n    Left out: s1, s2, s3\n    Without an answer: s2. "} {
		if !strings.Contains(said, want) {
			t.Errorf("no %q in:\n%s", want, said)
		}
	}

	stop("s3")
	refused("Here 1 of 3 servers answers", "--yes")
}

// A command line that has no meaning ends before anything is read.
func TestLimit_Usage(t *testing.T) {
	for _, tt := range []struct{ args, says string }{
		{"apply|--limit|", "names no node"},
		{"apply|--limit|c1,c2", "--limit"},
		{"apply|--limit|zone=a", `unknown key "zone"`},
		{"plan|--limit|", "names no node"},
		{"plan|--limit|zone=a", `unknown key "zone"`},
		{"status|--limit|", "names no node"},
		{"status|--limit|zone=a", `unknown key "zone"`},
		{"apply|--limit|c1|--adopt", "--adopt does not go with --limit"},
		{"apply|--limit|c1|--start-stopped-cluster", "--start-stopped-cluster does not go with --limit"},
		{"apply|--yes", "--yes goes with --limit only"},
		{"apply|--limit|c1|--ca-rotation-confirm|trust", "--ca-rotation-confirm does not go with --limit"},
		{"apply|--limit|c1|--replace-machines", "--replace-machines does not go with --limit"},
		{"apply|--limit|c1|--after-restore", "--after-restore does not go with --limit"},
		{"apply|--ca-rotation-confirm|drop", `trust or issue, and not "drop"`},
		{"plan|--offline|--limit|c1", "--limit does not go with --offline"},
	} {
		code, stdout, stderr := execute(t, append(strings.Split(tt.args, "|"), "-c", "no-such-plan.yaml")...)
		if code != exitUsage || stdout != "" || !strings.Contains(stderr, tt.says) {
			t.Errorf("%s: exit code %d, stdout %q, stderr %q", tt.args, code, stdout, stderr)
		}
	}
}

// A value that fits no node of the plan stops each command before it connects to one.
func TestLimit_NoSuchNode(t *testing.T) {
	c := newFakeCluster(t, readHead, 1, nil)
	const says = `--limit "c9": the plan has no such node`
	for _, command := range []string{"apply", "plan", "status"} {
		code, stdout, stderr := execute(t, command, "-c", c.plan, "--limit", "c1", "--limit", "c9")
		if code != exitError || stdout != "" || !strings.Contains(stderr, says) {
			t.Errorf("%s: exit code %d, stdout %q, stderr %q", command, code, stdout, stderr)
		}
	}
	code, stdout, _ := execute(t, "plan", "-c", c.plan, "--limit", "c9", "-o", "json")
	if res := readDocument(t, stdout); code != exitError || !strings.Contains(res.Error, says) || res.LimitedTo != nil {
		t.Errorf("plan: exit code %d\n%s", code, stdout)
	}
	code, stdout, _ = execute(t, "status", "-c", c.plan, "--limit", "c9", "-o", "json")
	if res := readStatus(t, stdout); code != exitError || !strings.Contains(res.Error, says) || res.LimitedTo != nil {
		t.Errorf("status: exit code %d\n%s", code, stdout)
	}
	for name, h := range c.nodes {
		if n := h.Accepted.Load(); n > 0 {
			t.Errorf("%s was connected %d times", name, n)
		}
	}
}

// The variables are replaced in the whole plan before a node is selected: a name can come from one, and
// a mistake at another node stops the run.
func TestLimit_Variables(t *testing.T) {
	c := newFakeCluster(t, "variables: {kind: c}\n"+readHead, 2, nil)
	c.changePlan("hostname: c1", `hostname: "${var.kind}1"`)
	for _, command := range []string{"plan", "status"} {
		if _, stdout, stderr := execute(t, command, "-c", c.plan, "--limit", "c1"); !strings.HasPrefix(stdout, "Limited to 1 node: c1\n") {
			t.Errorf("%s: stdout %q, stderr %q", command, stdout, stderr)
		}
	}

	before := c.nodes["c1"].Accepted.Load()
	c.changePlan("hostname: c2", `hostname: "${var.knd}2"`)
	for _, command := range []string{"apply", "plan", "status"} {
		code, _, stderr := execute(t, command, "-c", c.plan, "--limit", "c1")
		if code != exitError || !strings.Contains(stderr, "inventory.clients[1].hostname") || !strings.Contains(stderr, `"knd"`) {
			t.Errorf("%s: exit code %d, stderr %q", command, code, stderr)
		}
	}
	if after := c.nodes["c1"].Accepted.Load(); after != before {
		t.Errorf("c1 was connected %d times", after-before)
	}
}

// A plan with a limit has the selected nodes, and says that an apply with it leaves the cluster
// alone. It stops where that apply stops.
func TestLimit_Plan(t *testing.T) {
	c := changedPlan(t)
	const refusal = "cannot tell whether the clients of this run get a newer Norca than the servers run (nothing was changed): " +
		"release.source local-path has no version to compare.\n" +
		"      Servers are upgraded before clients. If the servers have this release already, add --yes to the apply"
	code, stdout, stderr := c.readPlan("--limit", "c2", "--limit", "s1", "--detailed-exitcode")
	const want = `Nodes (2):
  s1   no change
  c2   1 change
    ~ /etc/sysctl.d/99-norca-production.conf
        -  vm.swappiness = 60
        +  vm.swappiness = 1
  At every apply, without a comparison: kernel modules, sysctl

Cluster:
  left out: an apply with --limit changes nothing in the cluster

Plan: 1 node to change.
`
	if got := afterHead(t, stdout); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if code != exitChanges || stderr != "" || !strings.HasPrefix(stdout, "Limited to 2 nodes: s1, c2\n") {
		t.Errorf("exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
	if !strings.Contains(stdout, "\nNode Status (2):\n") || strings.Contains(stdout, "  - c1  ") {
		t.Errorf("the status of the nodes:\n%s", stdout)
	}

	code, stdout, _ = c.readPlan("--limit", "c1", "--detailed-exitcode")
	if code != exitBlocked || !strings.Contains(stdout, "\nAn apply stops:\n  ! "+refusal+"\n") {
		t.Errorf("exit code %d\n%s", code, stdout)
	}
	code, stdout, _ = c.readPlan("--limit", "c1", "--detailed-exitcode", "-o", "json")
	res := readDocument(t, stdout)
	if want := (planSummary{Result: resultRefused, Complete: true, NodesToChange: 1, AgentsToRestart: 1, Refusals: 1}); code != exitBlocked || res.Summary != want {
		t.Errorf("exit code %d, summary %+v, want %+v", code, res.Summary, want)
	}
	if !slices.Equal(res.LimitedTo, []string{"c1"}) || len(res.Nodes) != 1 || res.Nodes[0].Key != "c1" || len(res.ClusterChanges) != 0 || len(res.Clients) != 3 {
		t.Errorf("%s", stdout)
	}
	if _, stdout, _ := c.readPlan("-o", "json"); strings.Contains(stdout, "limited_to") {
		t.Errorf("a plan without a limit:\n%s", stdout)
	}

	// Nothing to change on the selected node says nothing of the others.
	code, stdout, _ = c.readPlan("--limit", "s1", "--detailed-exitcode")
	if code != exitOK || !strings.HasSuffix(stdout, "\n\nPlan: nothing to change on the selected node.\n") {
		t.Errorf("exit code %d\n%s", code, stdout)
	}
}

// The user gives plan a good token, and the stored one is of no use. The apply has only that one and
// stops, so the plan says it, with the exit code of a refused plan.
func TestLimit_PlanWithoutStoredToken(t *testing.T) {
	const given, usual = "the-token-given", "the-token-stored"
	c := newFakeCluster(t, strings.Replace(readHead, "security: {", "security: {acl: {enabled: true, auto_bootstrap: false},", 1), 1, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := os.ReadFile(filepath.Join(c.dir, "norca.tar.gz"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if strings.HasSuffix(r.URL.Path, "_SHA256SUMS") {
			fmt.Fprintf(w, "%x  norca_0.3.0_linux_amd64.tar.gz\n", sha256.Sum256(data))
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)
	c.changePlan("source: local-path, local_binary_path: norca.tar.gz", "source: custom-url, download_base_url: "+srv.URL)
	c.apply() // the archive is in the cache then
	c.nodes["s1"].set(func(cmd string) (string, uint32, bool) {
		if !strings.Contains(cmd, "/v1/agent/self") {
			return "", 0, false
		}
		_, name, _ := strings.Cut(cmd, "/cli-")
		env := c.nodes["s1"].content("/var/lib/norca-deployer/cli-" + name[:len("0123456789abcdef.env")])
		if strings.Contains(env, "'"+given+"'") || strings.Contains(env, "'"+usual+"'") {
			return httpOK + `{"norca_version":"0.3.0"}`, 0, true
		}
		return "< HTTP/1.1 403 Forbidden\nACL token not found", 0, true
	})
	for _, tt := range []struct{ name, stored, says string }{
		{"empty", "", "the deployer has no management token of this cluster"},
		{"refused", "the-token-old", "s1: the version of its agent: HTTP 403: ACL token not found"},
		{"good", usual, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c.write(".norca-deployer/management-token-eu", tt.stored)
			t.Setenv("NORCA_TOKEN", given)
			code, stdout, stderr := c.readPlan("--limit", "c1", "--detailed-exitcode")
			applyCode, _, applyErr, _ := c.applyWith("--limit", "c1")
			if strings.Contains(stdout+stderr+applyErr, "the-token-") {
				t.Errorf("a token is shown:\n%s\n%s\n%s", stdout, stderr, applyErr)
			}
			if tt.says == "" {
				if code == exitBlocked || strings.Contains(stdout, "An apply stops:") || applyCode != exitOK {
					t.Errorf("plan: exit code %d\n%s\napply: exit code %d, stderr %q", code, stdout, applyCode, applyErr)
				}
				return
			}
			if code != exitBlocked || !strings.Contains(stdout, "\nAn apply stops:\n  ! ") || !strings.Contains(stdout, tt.says) {
				t.Errorf("plan: exit code %d, stderr %q, want %q in\n%s", code, stderr, tt.says, stdout)
			}
			if applyCode != exitError || !strings.Contains(applyErr, tt.says) {
				t.Errorf("apply: exit code %d, stderr %q", applyCode, applyErr)
			}
		})
	}
}

// A node that leaves is none of a limited run, which does not connect it.
func TestLimit_PlanWithDecommission(t *testing.T) {
	c := leavingPlan(t, "{hostname: c2}")
	before := c.nodes["c2"].Accepted.Load()
	code, stdout, _ := c.readPlan("--limit", "s1", "-o", "json")
	res := readDocument(t, stdout)
	if code != exitOK || len(res.Nodes) != 1 || res.Summary.NodesToRemove != 0 || len(res.ClusterChanges) != 0 {
		t.Errorf("exit code %d\n%s", code, stdout)
	}
	if code, _, stderr, said := c.applyWith("--limit", "s1"); code != exitOK || !strings.Contains(said, "    Still to do: the decommission of c2\n") {
		t.Errorf("apply: exit code %d, stderr %q\n%s", code, stderr, said)
	}
	if now := c.nodes["c2"].Accepted.Load(); now != before {
		t.Errorf("%d connections to the node that a limited apply does not decommission", now-before)
	}
}

// A cluster whose servers all stopped: plan and apply say the same, and the flag starts it.
func TestApply_StoppedCluster(t *testing.T) {
	c := appliedPlan(t, 1)
	c.nodes["s1"].halt()
	const says = "no server of the plan runs, and an earlier apply installed s1"
	code, stdout, _ := c.readPlan("--detailed-exitcode")
	if code != exitBlocked || !strings.Contains(stdout, "\nAn apply stops:\n  ! "+says) || !strings.Contains(stdout, "--start-stopped-cluster") {
		t.Errorf("plan: exit code %d\n%s", code, stdout)
	}
	code, _, stderr, _ := c.applyWith()
	if code != exitError || !strings.Contains(stderr, says) || !strings.Contains(stderr, "--start-stopped-cluster") {
		t.Errorf("apply: exit code %d, stderr %q", code, stderr)
	}
	running := func() bool {
		c.nodes["s1"].mu.Lock()
		defer c.nodes["s1"].mu.Unlock()
		return c.nodes["s1"].running
	}
	if running() {
		t.Error("the refused apply started s1")
	}
	if code, _, stderr, said := c.applyWith("--start-stopped-cluster"); code != exitOK || !running() {
		t.Errorf("apply with the flag: exit code %d, stderr %q\n%s", code, stderr, said)
	}
}

// The lines of the nodes and of their certificates are those of the selected nodes. All other
// lines are there, and so are the servers.
func TestLimit_Status(t *testing.T) {
	c := newStatusCluster(t, 2)
	before := c.nodes["c2"].Accepted.Load()
	code, stdout, stderr := c.status("--limit", "c1")
	const want = `Limited to 1 node: c1
The lines of the other nodes and of their certificates are left out.
Cluster prod, region eu, datacenter dc1

Nodes (1):
  ok        c1   running, v0.3.0

Servers (4):
  ok        leader      s1
  ok        peers       1, as in the plan
  ok        autopilot   healthy, 0 servers can fail
  ok        s1          leader, voter, not sealed

Clients (2):
  ok        c1   ready, eligible
  ok        c2   ready, eligible

Certificates (2):
  ok        cluster CA   ends on DATE
  ok        node c1      ends on DATE

Backup (1):
  ok        last backup   complete, 5 hours ago

Status: all is well.
`
	if got := dateRe.ReplaceAllString(stdout, "DATE"); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if code != exitOK || stderr != "" || c.nodes["c2"].Accepted.Load() != before {
		t.Errorf("exit code %d, stderr %q, %d new connections of c2", code, stderr, c.nodes["c2"].Accepted.Load()-before)
	}

	code, stdout, _ = c.status("--limit", "c1", "--limit", "role=master", "-o", "json")
	res := readStatus(t, stdout)
	if code != exitOK || !slices.Equal(res.LimitedTo, []string{"s1", "c1"}) || len(res.Nodes) != 2 || len(res.Certificates) != 3 || len(res.Clients) != 2 || res.Level != engine.LevelOK {
		t.Errorf("exit code %d\n%s", code, stdout)
	}
	if _, stdout, _ := c.status("-o", "json"); strings.Contains(stdout, "limited_to") {
		t.Errorf("a status without a limit:\n%s", stdout)
	}
}

// The help of each command names the values, and what is left out.
func TestLimit_Help(t *testing.T) {
	for command, want := range map[string][]string{
		"apply": {"--limit", "role=client,datacenter=dc2", "--start-stopped-cluster", "--yes", "Nothing is changed on another node or in the cluster",
			"goes on without a server that does not answer"},
		"plan":   {"--limit", "role=client,datacenter=dc2", "With --limit, plan shows what an apply with the same --limit would change"},
		"status": {"--limit", "role=client,datacenter=dc2", "With --limit, the lines of the nodes and of their certificates are those of the selected nodes"},
	} {
		_, stdout, _ := execute(t, command, "--help")
		text := strings.Join(strings.Fields(stdout), " ")
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("%s: no %q in:\n%s", command, w, stdout)
			}
		}
	}
}
