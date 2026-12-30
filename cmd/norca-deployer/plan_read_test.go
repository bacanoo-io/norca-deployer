// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/engine"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const (
	nodeHCL = "/etc/norca.d/norca.hcl"
	unitOf  = "/etc/systemd/system/norca.service"
)

// readHead are the blocks of a plan for the fake nodes.
const readHead = `
metadata: {name: prod, region: eu}
security: {tls_enabled: true, gossip_encryption_key: AUTO_GENERATE}
tuning: {apply_sysctl: true}
node_pools:
  - {name: gpu, description: with a GPU}
`

// clientLines are settings of the client c1.
const clientLines = `      client_settings:
        gc_disk_usage_threshold: 80
        meta: {rack: r1, db_password: old-Zq7Mark-meta}
`

// appliedPlan is a cluster of a server and clients that an apply set up.
func appliedPlan(t *testing.T, clients int) *fakeCluster {
	t.Helper()
	c := newFakeCluster(t, readHead, clients, map[string]string{"c1": clientLines})
	c.apply()
	return c
}

// changedPlan is a cluster in which each part of the output has something to tell: c1
// gets another configuration, c2 has a file that somebody changed, c3 does not answer, a
// node pool changed, and a GitOps binding runs at each apply.
func changedPlan(t *testing.T) *fakeCluster {
	t.Helper()
	c := appliedPlan(t, 3)
	c.changePlan("gc_disk_usage_threshold: 80", "gc_disk_usage_threshold: 70")
	c.changePlan("old-Zq7Mark-meta", "new-Zq7Mark-meta")
	c.changePlan("with a GPU", "with two GPUs")
	c.changePlan("inventory:\n", "rigger:\n  gitops:\n    enabled: true\n    bindings:\n      - {name: shop, namespace: shop, forgejo: {url: \"https://git.example/shop.git\"}}\ninventory:\n")
	c.nodes["c2"].edit(t, "/etc/sysctl.d/99-norca-production.conf", "vm.swappiness = 1\n", "vm.swappiness = 60\n")
	c.nodes["c3"].Stop()
	return c
}

// afterHead is what plan prints after the part that plan --offline has too.
func afterHead(t *testing.T, stdout string) string {
	t.Helper()
	head, rest, ok := strings.Cut(stdout, "\n\nNodes (")
	if !ok || !strings.Contains(head, "=== Norca Deployment Plan (Dry-Run) ===\n") || !strings.Contains(head, "\nNode Status (") {
		t.Fatalf("no plan and nodes in:\n%s", stdout)
	}
	return "Nodes (" + rest
}

func TestPlan_Text(t *testing.T) {
	c := changedPlan(t)
	code, stdout, stderr := c.readPlan()
	got := afterHead(t, stdout)
	// The end of the line depends on the system of this machine.
	const refused = "  c3   not reached: "
	if i := strings.Index(got, refused); i >= 0 {
		line, rest, _ := strings.Cut(got[i:], "\n")
		if !strings.Contains(line, c.nodes["c3"].Host) {
			t.Errorf("the error of c3: %q", line)
		}
		got = got[:i] + refused + "...\n" + rest
	}
	const want = `Nodes (4):
  s1   no change
  c1   1 change, the agent restarts
    ~ /etc/norca.d/norca.hcl
        -    gc_disk_usage_threshold = 80
        +    gc_disk_usage_threshold = 70
        differs too, but is not shown: client.meta.db_password
  c2   1 change
    ~ /etc/sysctl.d/99-norca-production.conf
        -  vm.swappiness = 60
        +  vm.swappiness = 1
  c3   not reached: ...
  At every apply, without a comparison: kernel modules, sysctl

Cluster:
  ~ node pool gpu         changed since the last apply
  * GitOps binding shop   not compared: it runs at every apply

Plan: 2 nodes to change, 1 not reached. The agent of 1 node restarts. 1 change in the cluster.
`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if code != exitOK || stderr != "" {
		t.Errorf("exit code %d, stderr %q", code, stderr)
	}
}

// readDocument reads the document of plan -o json, which must be the only thing on the
// standard output.
func readDocument(t *testing.T, stdout string) readResult {
	t.Helper()
	var res readResult
	dec := json.NewDecoder(strings.NewReader(stdout))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&res); err != nil {
		t.Fatalf("no JSON: %v\n%s", err, stdout)
	}
	if dec.More() {
		t.Fatalf("more than one document:\n%s", stdout)
	}
	return res
}

func TestPlan_JSON(t *testing.T) {
	c := changedPlan(t)
	code, stdout, stderr := c.readPlan("-o", "json")
	if code != exitOK || stderr != "" {
		t.Errorf("exit code %d, stderr %q", code, stderr)
	}
	res := readDocument(t, stdout)
	if res.Cluster != "prod" || len(res.Masters) != 1 || len(res.Clients) != 3 || len(res.Nodes) != 4 {
		t.Errorf("the present keys: %+v", res)
	}
	for _, n := range res.Nodes {
		if !strings.HasPrefix(n.Status, "installed v0.3.0") {
			t.Errorf("%s: status %q", n.Key, n.Status)
		}
	}
	s1, c1, c3 := res.Nodes[0], res.Nodes[1], res.Nodes[3]
	if s1.Error != "" || s1.Restart || len(s1.Changes) != 2 || !s1.Changes[0].EveryTime {
		t.Errorf("s1: %+v", s1)
	}
	if !c1.Restart || c1.Reason != "the configuration changes" || c1.Starts {
		t.Errorf("c1: %+v", c1)
	}
	i := slices.IndexFunc(c1.Changes, func(c nodeChange) bool { return !c.EveryTime })
	if i < 0 {
		t.Fatalf("c1 has no change: %+v", c1)
	}
	ch := c1.Changes[i]
	if ch.Kind != "update" || ch.What != nodeHCL || len(ch.Diff) != 2 || ch.Diff[0] != (diffLine{"-", "  gc_disk_usage_threshold = 80"}) ||
		!ch.Secret || len(ch.Hidden) != 1 || ch.Hidden[0] != "client.meta.db_password" {
		t.Errorf("the change of c1: %+v", ch)
	}
	if !strings.HasPrefix(c3.Error, "not reached: ") || c3.Changes == nil {
		t.Errorf("c3: %+v", c3)
	}
	if len(res.ClusterChanges) != 2 || res.ClusterChanges[0] != (clusterChange{"update", "node pool gpu", "changed since the last apply"}) {
		t.Errorf("the cluster: %+v", res.ClusterChanges)
	}
	want := planSummary{Result: resultChanges, Complete: true, NodesToChange: 2, NodesUnchanged: 1, NodesNotReached: 1, AgentsToRestart: 1, ClusterToChange: 1}
	if res.Summary != want {
		t.Errorf("summary %+v, want %+v", res.Summary, want)
	}
	if !strings.Contains(stdout, `"refusals": []`) || strings.Contains(stdout, `\u003c`) {
		t.Errorf("refusals or the text:\n%s", stdout)
	}
}

// leavingPlan is a cluster after an apply, whose plan takes c2 out with entry.
func leavingPlan(t *testing.T, entry string) *fakeCluster {
	t.Helper()
	c := appliedPlan(t, 2)
	data, err := os.ReadFile(c.plan)
	if err != nil {
		t.Fatal(err)
	}
	text, _, ok := strings.Cut(string(data), fmt.Sprintf("    - host: %s\n", c.nodes["c2"].Host))
	if !ok {
		t.Fatalf("no entry of c2 in:\n%s", data)
	}
	c.write("plan.yaml", strings.Replace(text, "  clients:\n", "  decommission:\n    - "+entry+"\n  clients:\n", 1))
	return c
}

// A node that leaves the cluster is no node to change and no change of the cluster. The
// last line and the entry of the node say what happens to it.
func TestPlan_NodeToRemove(t *testing.T) {
	c := leavingPlan(t, "{hostname: c2}")
	c.nodes["c2"].set(func(cmd string) (string, uint32, bool) {
		return "removed /usr/local/bin/norca\nlog the containers that the agent started are removed\n", 0, strings.HasPrefix(cmd, "# preview: norca files removed\n")
	})
	const line = "\n\nCluster:\n  - node c2   the apply decommissions it and removes Norca from the machine (files and directories: 1); its data, logs and applications stay, and so do its firewall rules\n"
	const more = "    - /usr/local/bin/norca\n    * the containers that the agent started are removed\n"
	for flag, want := range map[string]string{"--full=false": line, "--full": line + more} {
		code, stdout, stderr := c.readPlan("--detailed-exitcode", flag)
		if code != exitChanges || stderr != "" || !strings.HasSuffix(stdout, want+"\nPlan: no node to change, 1 node to remove.\n") {
			t.Errorf("exit code %d, stderr %q\n%s", code, stderr, stdout)
		}
	}
	code, stdout, stderr := c.readPlan("--detailed-exitcode", "-o", "json")
	res := readDocument(t, stdout)
	if want := (planSummary{Result: resultChanges, Complete: true, NodesUnchanged: 2, NodesToRemove: 1}); code != exitChanges || stderr != "" || res.Summary != want {
		t.Errorf("exit code %d, stderr %q, summary %+v, want %+v", code, stderr, res.Summary, want)
	}
	for _, n := range res.Nodes {
		if leaves := n.Key == "c2"; n.Remove != leaves || strings.HasPrefix(n.Status, "decommission") != leaves || n.Error != "" ||
			leaves && (len(n.Changes) != 3 || n.Changes[0].Kind != "delete" || n.Changes[0].What != "node c2" || n.Changes[1].What != "/usr/local/bin/norca" || n.Changes[2].Kind != "run") {
			t.Errorf("%+v", n)
		}
	}
	if len(res.Nodes) != 3 || len(res.ClusterChanges) != 1 || res.ClusterChanges[0].Name != "node c2" || strings.Count(stdout, `"remove": `) != 1 {
		t.Errorf("%s", stdout)
	}
}

// An apply stops at a node that leaves and does not answer, so the plan has the exit code
// of a refusal. An entry that says that the machine is gone has none.
func TestPlan_NodeToRemoveDoesNotAnswer(t *testing.T) {
	c := leavingPlan(t, "{hostname: c2}")
	c.changePlan("with a GPU", "with two GPUs")
	c.nodes["c2"].Stop()
	code, stdout, stderr := c.readPlan("--detailed-exitcode")
	i := strings.Index(stdout, "\n\nCluster:\n")
	for _, want := range []string{
		"\n  ! node c2         an apply stops here: " + c.nodes["c2"].Host + " cannot be reached, so Norca cannot be uninstalled from it (nothing was changed for it): connection error: ",
		". If the machine is gone for good, set unreachable: true on its inventory.decommission entry; the nodes of the plan are done by then\n",
		"\n  ~ node pool gpu   changed since the last apply; an apply stops before it, at node c2\n",
		"\n\nPlan: no node to change, 1 node to remove. 1 change in the cluster. An apply stops: see ! above.\n",
	} {
		if !strings.Contains(stdout[max(i, 0):], want) {
			t.Errorf("no %q in:\n%s", want, stdout)
		}
	}
	if code != exitBlocked || stderr != "" {
		t.Errorf("exit code %d, stderr %q", code, stderr)
	}
	_, stdout, _ = c.readPlan("-o", "json")
	res := readDocument(t, stdout)
	if len(res.Refusals) != 1 || !strings.HasPrefix(res.Refusals[0], "node c2: an apply stops here: ") {
		t.Errorf("refusals %q", res.Refusals)
	}
	for _, n := range res.Nodes {
		if leaves := n.Key == "c2"; strings.HasPrefix(n.Error, "not reached: connection error: ") != leaves || leaves && (len(n.Changes) != 1 || n.Changes[0].Kind != "refused") {
			t.Errorf("%+v", n)
		}
	}

	c.changePlan("{hostname: c2}", "{hostname: c2, unreachable: true}")
	code, stdout, _ = c.readPlan("--detailed-exitcode")
	if want := "\n  - node c2         the apply takes it out of the cluster, and leaves the machine as it is (unreachable: true)\n"; code != exitChanges || !strings.Contains(stdout, want) {
		t.Errorf("unreachable: exit code %d, no %q in:\n%s", code, want, stdout)
	}
}

// What plan lists of a new cluster is what apply then does: after it nothing is left.
func TestPlan_BeforeAndAfterApply(t *testing.T) {
	c := newFakeCluster(t, readHead, 1, nil)
	code, stdout, stderr := c.readPlan("--detailed-exitcode")
	got := afterHead(t, stdout)
	for _, want := range []string{
		"  c1   20 changes, the agent starts\n", "\n    + /etc/norca.d/norca.hcl\n", "\n    + /etc/norca.d/tls/client.pem   issued\n", "\n    * systemd unit\n",
		"\nNew host keys, which an apply records:\n  " + c.nodes["s1"].Host + ":",
		"\nMade by the first apply: the CA of the cluster, the gossip key\n",
		"\n  ? node pools   not compared: ", "\n\nPlan: 2 nodes to change. The agents of 2 nodes start. 2 parts of the cluster were not compared.\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
	if code != exitChanges || stderr != "" {
		t.Errorf("exit code %d, stderr %q", code, stderr)
	}

	c.apply()
	code, stdout, stderr = c.readPlan("--detailed-exitcode")
	const nothing = `Nodes (2):
  s1   no change
  c1   no change
  At every apply, without a comparison: kernel modules, sysctl

Cluster:
  no change

Plan: nothing to change.
`
	if got := afterHead(t, stdout); got != nothing || code != exitOK || stderr != "" {
		t.Errorf("after the apply: exit code %d, stderr %q\n%s", code, stderr, got)
	}
}

// The exit codes with --detailed-exitcode, and 0 without it.
func TestPlan_ExitCodes(t *testing.T) {
	for _, tt := range []struct {
		name string
		set  func(t *testing.T, c *fakeCluster)
		want int
		text string
	}{
		{"nothing to change", func(*testing.T, *fakeCluster) {}, exitOK, "Plan: nothing to change."},
		{"a file of a node", func(t *testing.T, c *fakeCluster) { c.nodes["c1"].edit(t, unitOf, "[Unit]", "[Unit]\n#") }, exitChanges, "Plan: 1 node to change."},
		{"an open restart", func(t *testing.T, c *fakeCluster) {
			c.nodes["c1"].put("/var/lib/norca-deployer/restart-pending", "x")
		}, exitChanges, "c1   no change, but the agent restarts: an earlier apply left a restart open\n"},
		{"an agent that does not run", func(_ *testing.T, c *fakeCluster) { c.nodes["c1"].halt() }, exitChanges, "c1   no change, but the agent starts, as it does not run\n"},
		{"the cluster only", func(_ *testing.T, c *fakeCluster) { c.changePlan("with a GPU", "x") }, exitChanges, "Plan: no node to change. 1 change in the cluster."},
		{"a local certificate that is gone", func(t *testing.T, c *fakeCluster) {
			c.changePlan("tls_enabled: true,", "tls_enabled: true, pki: {generate_worker_pool_cert: true},")
			c.apply()
			if err := os.Remove(filepath.Join(c.dir, "certs", "client-pool.pem")); err != nil {
				t.Fatal(err)
			}
		}, exitChanges, "  + local certificate client-pool.pem   issued\n\nPlan: no node to change. 1 change in the cluster."},
		{"a local certificate that is kept", func(_ *testing.T, c *fakeCluster) {
			c.changePlan("tls_enabled: true,", "tls_enabled: true, pki: {generate_worker_pool_cert: true},")
			c.apply()
		}, exitOK, "Cluster:\n  no change\n\nPlan: nothing to change."},
		{"a client that is not reached", func(_ *testing.T, c *fakeCluster) { c.nodes["c1"].Stop() }, exitChanges, "Plan: no node to change, 1 not reached."},
		{"a client that is not compared", func(_ *testing.T, c *fakeCluster) {
			c.nodes["c1"].set(func(cmd string) (string, uint32, bool) { return "broken", 0, strings.Contains(cmd, "/etc/os-release") })
		}, exitChanges, "Plan: no node to change, 1 not compared."},
		{"a cluster that is not compared", func(_ *testing.T, c *fakeCluster) {
			c.nodes["s1"].set(func(cmd string) (string, uint32, bool) { return "no answer", 1, strings.Contains(cmd, "/v1/regions") })
			c.changePlan("with a GPU", "x")
		}, exitChanges, "Plan: no node to change. 2 parts of the cluster were not compared."},
		{"a server that is not reached", func(t *testing.T, c *fakeCluster) {
			c.nodes["c1"].edit(t, unitOf, "[Unit]", "[Unit]\n#")
			c.nodes["s1"].Stop()
		}, exitBlocked, "\nAn apply stops:\n  ! a server cannot be read, and an apply changes nothing then: \n"},
		{"a server with an error", func(_ *testing.T, c *fakeCluster) {
			c.nodes["s1"].set(func(cmd string) (string, uint32, bool) {
				return "broken", 1, strings.HasPrefix(cmd, "# check: norca service")
			})
		}, exitChanges, "\n" + serverStops + "\n\nCluster:\n"},
		{"another CA", func(t *testing.T, c *fakeCluster) {
			const ca = "/etc/norca.d/tls/ca.pem"
			c.nodes["c1"].put(ca, appliedPlan(t, 0).nodes["s1"].content(ca))
		}, exitBlocked, "An apply stops:\n"},
		{"a node that the plan lost", func(_ *testing.T, c *fakeCluster) { c.changePlan("hostname: c1", "hostname: c9") }, exitBlocked, "An apply stops:\n"},
		{"an entry that fits no node", func(_ *testing.T, c *fakeCluster) {
			c.changePlan("  clients:\n", "  decommission:\n    - {host: 127.0.0.9, hostname: c9, connection: {ssh_user: root}}\n  clients:\n")
		}, exitBlocked, "An apply stops:\n"},
		{"an apply that stops in the cluster", func(_ *testing.T, c *fakeCluster) {
			c.changePlan("node_pools:\n", "secrets:\n  bootstrap:\n    - {path: db/app, items: {password: \"!enc:v1:aes-gcm:xx\"}}\nnode_pools:\n")
		}, exitBlocked, "\n  ! secret default/db/app   an apply stops here: "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := appliedPlan(t, 1)
			tt.set(t, c)
			code, stdout, stderr := c.readPlan("--detailed-exitcode")
			if code != tt.want || !strings.Contains(stdout, tt.text) || strings.Contains(stderr, "[ERROR]") {
				t.Errorf("exit code %d, want %d, and %q\nstderr %q\n%s", code, tt.want, tt.text, stderr, stdout)
			}
			if n, want := strings.Count(stdout, serverStops), strings.Count(tt.text, serverStops); n != want {
				t.Errorf("%d times %q, want %d:\n%s", n, serverStops, want, stdout)
			}
			if tt.want != exitOK && strings.Contains(stdout, "nothing to change") {
				t.Errorf("it looks like nothing to change:\n%s", stdout)
			}
			if code, _, stderr := c.readPlan(); code != exitOK {
				t.Errorf("without the flag: exit code %d, stderr %q", code, stderr)
			}
			code, stdout, _ = c.readPlan("--detailed-exitcode", "-o", "json")
			res := readDocument(t, stdout)
			result := map[int]string{exitOK: resultUnchanged, exitChanges: resultChanges, exitBlocked: resultRefused}[tt.want]
			if code != tt.want || res.Summary.Result != result || !res.Summary.Complete || (len(res.Refusals) > 0) != (tt.want == exitBlocked) || res.Summary.Refusals != len(res.Refusals) {
				t.Errorf("JSON: exit code %d, summary %+v, refusals %q", code, res.Summary, res.Refusals)
			}
		})
	}
}

// A command that fails itself ends with 1, and the document of -o json says so.
func TestPlan_LocalError(t *testing.T) {
	c := appliedPlan(t, 1)
	c.write(".norca-deployer/nodes-eu.json", "damaged")
	code, stdout, stderr := c.readPlan("--detailed-exitcode")
	if code != exitError || !strings.Contains(stderr, "[ERROR] ") || strings.Contains(stdout, "Plan: ") {
		t.Errorf("exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
	code, stdout, stderr = c.readPlan("--detailed-exitcode", "-o", "json")
	res := readDocument(t, stdout)
	if code != exitError || !strings.Contains(stderr, "[ERROR] ") || res.Error == "" || res.Summary.Complete || res.Summary.Result != resultIncomplete ||
		len(res.Nodes) != 2 || res.Nodes[0].Error != "not compared" {
		t.Errorf("exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
}

// The first interrupt ends the reading. What was compared until then is printed with its
// changes, and nothing says that there is nothing to change.
func TestPlan_Interrupt(t *testing.T) {
	c := appliedPlan(t, 2)
	c.nodes["c1"].edit(t, unitOf, "[Unit]", "[Unit]\n#")
	for _, format := range []string{formatText, formatJSON} {
		t.Run(format, func(t *testing.T) {
			sig := fakeInterrupts(t, func(...os.Signal) {}, func() {})

			// c2 hangs in the middle of its comparison. The interrupt comes after that, and
			// after the last question to the others.
			hang, hangs := make(chan struct{}), make(chan struct{})
			var once sync.Once
			var compared sync.WaitGroup
			c.nodes["c2"].set(func(cmd string) (string, uint32, bool) {
				if strings.HasPrefix(cmd, "# check: norca service enabled") {
					once.Do(func() { close(hangs) })
					<-hang
				}
				return "", 0, false
			})
			for _, name := range []string{"s1", "c1"} {
				compared.Add(1)
				var asked atomic.Int32
				c.nodes[name].set(func(cmd string) (string, uint32, bool) {
					// Before the comparison, and at its end.
					if strings.Contains(cmd, "norca yes") && asked.Add(1) == 2 {
						compared.Done()
					}
					return "", 0, false
				})
			}
			go func() {
				<-hangs
				compared.Wait()
				time.Sleep(200 * time.Millisecond) // the answer comes back
				sig <- syscall.SIGINT
			}()
			time.AfterFunc(10*time.Second, func() { close(hang) })
			start := time.Now()
			code, stdout, stderr := c.readPlan("--detailed-exitcode", "-o", format)
			if time.Since(start) > 8*time.Second {
				t.Error("the reading waited for the node")
			}
			if code != exitInterrupted || !strings.HasPrefix(stderr, "Interrupted: ") || !strings.Contains(stderr, "\n[ERROR] ") {
				t.Errorf("exit code %d, stderr %q", code, stderr)
			}
			if format == formatJSON {
				res := readDocument(t, stdout)
				if res.Error == "" || len(res.Nodes) != 3 || res.Nodes[2].Error != "not compared: interrupted" {
					t.Fatalf("%s", stdout)
				}
				if want := (planSummary{Result: resultIncomplete, NodesToChange: 1, NodesUnchanged: 1, NodesNotCompared: 1, AgentsToRestart: 1, ClusterNotCompared: 2}); res.Summary != want {
					t.Errorf("summary %+v, want %+v", res.Summary, want)
				}
				if !slices.ContainsFunc(res.Nodes[1].Changes, func(c nodeChange) bool { return c.What == unitOf && c.Kind == "update" }) {
					t.Errorf("the changes of c1: %+v", res.Nodes[1].Changes)
				}
				return
			}
			for _, want := range []string{
				"\n  s1   no change\n  c1   2 changes, the agent restarts\n    ~ " + unitOf + " ",
				"\n  c2   not compared: interrupted\n",
				"\nPlan: not complete, because it was interrupted. Until then: 1 node to change, 1 not compared.",
			} {
				if !strings.Contains(stdout, want) {
					t.Errorf("no %q in\n%s", want, stdout)
				}
			}
		})
	}
}

// No secret of the plan, of the state or of a node is printed, in no format, not with
// --full, and not in an error. "Zq7Mark" is in each of them.
func TestPlan_NoSecret(t *testing.T) {
	const mark = "Zq7Mark"
	head := `
metadata: {name: prod, region: eu}
security:
  tls_enabled: true
  gossip_encryption_key: AUTO_GENERATE
  acl: {enabled: true, auto_bootstrap: false}
tuning: {apply_sysctl: true}
host_packages:
  apt:
    repositories:
      - name: web
        uri: https://repo.example/debian
        auth: {username: bob, password: login-Zq7Mark}
        suite: stable
        components: [main]
        key: |
          -----BEGIN PGP PUBLIC KEY BLOCK-----
          mQINBFit2ioBEADhWpZ8/wvZ6hUTiXOwQHXMAlaFHcPH9hAtr4F1y2+OYdbtMuth
          -----END PGP PUBLIC KEY BLOCK-----
scripts:
  - {name: tool, phase: post_packages, interpreter: sh, inline: "echo inline-Zq7Mark", env: {API_TOKEN: env-Zq7Mark}, roles: [client]}
secrets:
  bootstrap:
    - {path: db/app, items: {password: item-Zq7Mark}, overwrite: true}
node_pools:
  - {name: gpu, description: its password is item-Zq7Mark}
rigger:
  gitops:
    enabled: true
    bindings:
      - {name: shop, namespace: shop, forgejo: {url: "https://bob:git-Zq7Mark@git.example/shop.git"}}
`
	c := newFakeCluster(t, head, 3, map[string]string{"c1": clientLines})
	c.changePlan("ssh_password: fake-login", "ssh_password: ssh-Zq7Mark")
	// The nodes have other secrets, of which the deployer knows nothing.
	const old = "client {\n  meta {\n    db_password = \"node-Zq7Mark\"\n  }\n}\nserver {\n  encrypt = \"gossip-Zq7Mark\"\n}\nconsul {\n  token = \"consul-Zq7Mark\"\n}\n"
	for _, h := range c.nodes {
		h.installed = true
		h.files["/var/lib/norca-deployer"] = &fakeFile{mode: os.ModeDir | 0o700}
		h.put(nodeHCL, old)
		h.put(unitOf, "[Service]\nEnvironment=API_TOKEN=unit-Zq7Mark\n")
		h.put("/etc/norca.d/tls/server-key.pem", "key-Zq7Mark")
	}
	t.Setenv("NORCA_TOKEN", "api-Zq7Mark")
	c.nodes["c3"].set(func(cmd string) (string, uint32, bool) {
		return "PASSWORD=probe-Zq7Mark https://bob:out-Zq7Mark@host/", 1, strings.Contains(cmd, "/etc/os-release")
	})
	run := func(t *testing.T, name, shown string) {
		t.Helper()
		for _, args := range [][]string{nil, {"--full"}, {"-o", "json"}, {"-o", "json", "--full"}, {"--detailed-exitcode"}} {
			code, stdout, stderr := c.readPlan(args...)
			if len(stdout) < 1000 || !strings.Contains(stdout, "db_password") || !strings.Contains(stdout, shown) {
				t.Errorf("%s %q: the plan is missing, exit code %d, stderr %q\n%s", name, args, code, stderr, stdout)
			}
			for _, text := range []string{stdout, stderr} {
				if i := strings.Index(text, mark); i >= 0 {
					t.Errorf("%s %q: a secret: ...%s", name, args, text[max(0, i-200):i+len(mark)])
				}
			}
		}
	}
	run(t, "as it is", "PASSWORD=<not shown>")
	c.nodes["s1"].set(func(cmd string) (string, uint32, bool) {
		return "< HTTP/1.1 500 Internal\ntoken=answer-Zq7Mark api-Zq7Mark item-Zq7Mark", 1, strings.Contains(cmd, "'operator' 'api'")
	})
	run(t, "the servers fail", "HTTP 500")
	c.nodes["c2"].set(func(cmd string) (string, uint32, bool) {
		return "ssh-Zq7Mark: env-Zq7Mark", 1, strings.HasPrefix(cmd, "# check:") || strings.HasPrefix(cmd, "if {")
	})
	run(t, "a node fails", "the condition could not be checked")

	// A secret in a variable is as secret as the key that has the reference.
	c.changePlan("metadata: {name: prod, region: eu}", "variables: {item: item-Zq7Mark, login: ssh-Zq7Mark, token: env-Zq7Mark, git: git-Zq7Mark, nobody: unused-Zq7Mark}\n"+
		"metadata: {name: prod, region: eu}")
	c.changePlan("password: item-Zq7Mark}", "password: \"${var.item}\"}")
	c.changePlan("ssh_password: ssh-Zq7Mark", "ssh_password: \"${var.login}\"")
	c.changePlan("API_TOKEN: env-Zq7Mark", "API_TOKEN: \"${var.token}\"")
	c.changePlan("bob:git-Zq7Mark@", "bob:${var.git}@")
	run(t, "variables", "the condition could not be checked")

	for _, args := range [][]string{nil, {"-o", "json"}} {
		code, stdout, stderr := c.read("validate", args...)
		if code != exitOK || !strings.Contains(stdout+stderr, "nobody") {
			t.Errorf("validate %q: exit code %d, no warning about the variable:\n%s%s", args, code, stdout, stderr)
		}
		if strings.Contains(stdout+stderr, mark) {
			t.Errorf("validate %q: a secret:\n%s%s", args, stdout, stderr)
		}
	}
}

// A password can be a word of the program. The words of the head stay, as a gap would tell
// what it is, and the values of the plan have none.
func TestPlan_HeadKeepsItsWords(t *testing.T) {
	c := newFakeCluster(t, `
metadata: {name: prod, region: eu}
security: {tls_enabled: true, gossip_encryption_key: AUTO_GENERATE}
node_pools:
  - {name: gpu, description: the login is linux}
host_packages:
  apt:
    repositories:
      - {name: web, uri: "https://repo.example/linux/debian", suite: stable, components: [main, linux], key: "-----BEGIN PGP PUBLIC KEY BLOCK-----\n\nmQINBFit2ioBEADhWpZ8\n-----END PGP PUBLIC KEY BLOCK-----\n"}
scripts:
  - {name: tool, phase: post_install, inline: "true", env: {API_TOKEN: client}, hosts: [c1]}
`, 1, map[string]string{"c1": "      client_settings: {node_class: client-class, meta: {rack: r1}}\n"})
	c.changePlan("ssh_password: fake-login", "ssh_password: linux")
	_, stdout, stderr := c.readPlan()
	head, _, _ := strings.Cut(stdout, "\n\nNodes (")
	for _, want := range []string{
		"(" + c.nodes["c1"].Host + ", linux, mode: ssh) [dc=", " meta.rack]\n", "  - gpu: the login is <not shown>\n",
		"Client Nodes (1 nodes):\n", "  - tool [post_install] inline always=false (all nodes) (hosts: c1)\n",
		" client new", "  - web: https://repo.example/<not shown>/debian stable [main <not shown>] (all nodes)\n",
	} {
		if !strings.Contains(head, want) {
			t.Errorf("no %q in:\n%s\n%s", want, head, stderr)
		}
	}
}

// Each value of the plan that the head prints goes through hide. The settings with a
// fixed set of values do not.
func TestPrintPlan_HidesEachValue(t *testing.T) {
	const mark = "zq7mark"
	var fill func(v reflect.Value)
	fill = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.String:
			v.SetString(mark)
		case reflect.Bool:
			v.SetBool(true)
		case reflect.Pointer:
			v.Set(reflect.New(v.Type().Elem()))
			fill(v.Elem())
		case reflect.Slice:
			v.Set(reflect.MakeSlice(v.Type(), 2, 2))
			fill(v.Index(0))
			fill(v.Index(1))
		case reflect.Map:
			v.Set(reflect.MakeMap(v.Type()))
			if v.Type().Elem().Kind() == reflect.String {
				v.SetMapIndex(reflect.ValueOf(mark), reflect.ValueOf(mark))
			}
		case reflect.Struct:
			for i := range v.NumField() {
				if v.Type().Field(i).IsExported() {
					fill(v.Field(i))
				}
			}
		}
	}
	plan := &config.DeploymentPlan{}
	fill(reflect.ValueOf(plan).Elem())
	plan.Release.Source, plan.CNI.Source = "official", "official"
	plan.Security.PKI.SPIFFE.TrustDomain = mark + ".example"
	for _, nodes := range [][]config.NodeConfig{plan.Inventory.Masters, plan.Inventory.Clients} {
		for i := range nodes {
			nodes[i].Platform, nodes[i].Connection.Mode = "linux", "ssh"
		}
	}
	roles := []string{"client"}
	hp := plan.HostPackages
	for i := range 2 {
		hp.Apt.Repositories[i].Roles, hp.Dnf.Repositories[i].Roles, hp.Apk.Repositories[i].Roles = roles, roles, roles
		hp.Apt.Install[i].Roles, hp.Dnf.Install[i].Roles, hp.Apk.Install[i].Roles = roles, roles, roles
		plan.Programs[i].Roles, plan.Scripts[i].Roles, plan.Scripts[i].Phase = roles, roles, config.PhasePreInstall
		plan.Secrets.Bootstrap[i].Type = config.SecretTypeSecret
	}
	plan.Secrets.Store = config.SecretStoreBuiltin
	hp.Dnf.Repositories[1].BaseURL, plan.Programs[1].File = "", ""
	for _, bindings := range [][]config.GitOpsBinding{plan.Rigger.GitOps.Bindings, plan.GitOps.Bindings} {
		bindings[1].Source = ""
	}

	var out strings.Builder
	printPlan(&out, plan, true, func(string) string { return "#" })
	printNodeStatus(&out, []engine.NodeStatus{{Key: mark, Host: mark, Role: "client", Status: "new", Source: mark}}, func(string) string { return "#" })
	fixed := strings.NewReplacer(" mode="+mark, "", " provider="+mark, "")
	for line := range strings.Lines(fixed.Replace(out.String())) {
		if strings.Contains(line, mark) {
			t.Errorf("not hidden: %s", line)
		}
	}
	if n := strings.Count(out.String(), "#"); n < 80 {
		t.Errorf("only %d values in:\n%s", n, out.String())
	}
	if !strings.Contains(out.String(), "  - norca-system: Norca operators (always; ") {
		t.Errorf("the words of the program are gone in:\n%s", out.String())
	}
}

// The nodes without a change do not fill the text of a large cluster.
func TestPlanText_ManyNodes(t *testing.T) {
	reading := func(unchanged int) *planReading {
		r := &planReading{}
		for i := range unchanged {
			r.Nodes = append(r.Nodes, engine.NodePlan{Key: fmt.Sprintf("client-%05d", i)})
		}
		r.Nodes = append(r.Nodes, engine.NodePlan{Key: "x", Changes: []engine.PlanChange{{Kind: "create", What: "/a"}}}, engine.NodePlan{Key: "y", Error: "not reached: z", NotReached: true})
		return r
	}
	text := func(r *planReading) string {
		var b strings.Builder
		planText{w: &b}.write(r)
		return b.String()
	}
	if got := text(reading(20)); strings.Count(got, "   no change\n") != 20 {
		t.Errorf("20 nodes have a line each:\n%s", got)
	}
	stopped := &planReading{err: context.Canceled}
	for i := range 21 {
		stopped.Nodes = append(stopped.Nodes, engine.NodePlan{Key: fmt.Sprintf("client-%d", i), Error: "not compared: interrupted"})
	}
	const cut = "\nNodes (21):\n  21 nodes   not compared: interrupted (-o json names them)\n\nCluster:\n  not compared\n\nPlan: not complete, because it was interrupted. Until then: no node to change, 21 not compared.\n"
	if got := text(stopped); got != cut {
		t.Errorf("got\n%s\nwant\n%s", got, cut)
	}
	const want = "\nNodes (10002):\n  x   1 change\n    + /a\n  y   not reached: z\n  10000 nodes   no change (-o json names them)\n\nCluster:\n  no change\n\nPlan: 1 node to change, 1 not reached.\n"
	if got := text(reading(10000)); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// The help promises only what the commands do.
func TestPlan_Help(t *testing.T) {
	for _, tt := range []struct {
		command string
		want    []string
	}{
		{"plan", []string{
			"An interrupt prints the nodes that were compared until then",
			"A smaller token needs operator:read, node:read if an entry of inventory.decommission has unreachable: true, and the right to read the namespaces of the plan, to list the secrets and Variables of secrets.bootstrap, and to read the releases of the Rigger stack and the jobs, Variables and secrets in it.",
			"Private files, with the token of the requests to the servers, are on the first server for the moment of a request.",
			"One can stay there if the connection breaks, and a later request removes those that are older than an hour.",
			"loses parts of downloads that are older than a day",
			"\n  *  a command that runs, or what each apply does anew without a comparison\n",
		}},
		{"apply", []string{"a restart that an earlier apply left open", "an agent that does not run", "--force-restart"}},
	} {
		_, stdout, _ := execute(t, tt.command, "--help")
		text := strings.Join(strings.Fields(stdout), " ")
		for _, want := range tt.want {
			if !strings.Contains(text, strings.Join(strings.Fields(want), " ")) {
				t.Errorf("%s: no %q in:\n%s", tt.command, want, stdout)
			}
		}
	}
}

// Each part of what the engine found is in the text and in the document.
func TestPlanText_Notes(t *testing.T) {
	var keys []engine.NewHostKey
	for i := range 25 {
		keys = append(keys, engine.NewHostKey{Host: fmt.Sprintf("10.0.0.%02d:22", i), Fingerprint: fmt.Sprintf("SHA256:k%d", i)})
	}
	plan := &config.DeploymentPlan{}
	plan.Inventory.Clients = []config.NodeConfig{{Host: "10.0.0.1", Hostname: "c1"}}
	r := newPlanReading(unknownStatus(plan), nil, engine.Preview{Nodes: []engine.NodePlan{{Key: "c1", Host: "10.0.0.1", Role: "client", Error: "not compared: one\ntwo",
		Changes: []engine.PlanChange{{Kind: "run", What: "firewall rules", DependsOn: "package nftables"}}}}},
		engine.Notes{NewHostKeys: keys, Pending: []engine.Pending{{What: "the CA"}, {What: "the gossip key"}}, Refusals: []engine.Refusal{{Reason: "no server: \n - node [a]: x\n - node [b]: y"}}, Remarks: []string{"a path is not there yet"}}, nil)
	text := func(full bool) string {
		var b strings.Builder
		planText{w: &b, full: full}.write(r)
		return b.String()
	}
	hosts := func(s string) (res []string) {
		for line := range strings.Lines(s) {
			if host, _, ok := strings.Cut(line, " SHA256:k"); ok {
				res = append(res, strings.TrimSpace(host))
			}
		}
		return res
	}
	got := text(false)
	if h := hosts(got); len(h) != manyLines || !slices.IsSorted(h) || !strings.Contains(got, "\n  ... and 5 more (--full shows them)\n") {
		t.Errorf("host keys %q in:\n%s", h, got)
	}
	if h := hosts(text(true)); len(h) != 25 || !slices.IsSorted(h) || strings.Contains(text(true), "more (--full") {
		t.Errorf("--full: host keys %q", h)
	}
	for _, want := range []string{
		"\nAn apply stops:\n  ! no server: \n     - node [a]: x\n     - node [b]: y\n",
		"\nMade by the first apply: the CA, the gossip key\n",
		"\nNote: a path is not there yet\n",
		"\n  c1   1 change found, then not compared: one\n    two\n    * firewall rules   depends on: package nftables\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}

	var b strings.Builder
	if err := writeReadJSON(&b, buildReadResult(plan, unknownStatus(plan), r)); err != nil {
		t.Fatal(err)
	}
	res := readDocument(t, b.String())
	if len(res.NewHostKeys) != 25 || res.NewHostKeys[1] != (hostKey{"10.0.0.01:22", "SHA256:k1"}) {
		t.Errorf("the host keys: %+v", res.NewHostKeys)
	}
	if !slices.Equal(res.Remarks, []string{"a path is not there yet"}) {
		t.Errorf("the remarks: %q", res.Remarks)
	}
	if !slices.Equal(res.Pending, []string{"the CA", "the gossip key"}) || len(res.Refusals) != 1 {
		t.Errorf("made by the first apply %q, refusals %q", res.Pending, res.Refusals)
	}
	if len(res.Nodes) != 1 || len(res.Nodes[0].Changes) != 1 || res.Nodes[0].Error == "" || res.Nodes[0].Changes[0].DependsOn != "package nftables" {
		t.Errorf("the change before the error: %+v", res.Nodes)
	}
}

// The text says once what an error at a server means, and nothing when no apply meets it.
// It says no more than what is certain: some errors are only of the reading, and one of a
// script after the installation comes after the restart.
func TestPlanText_ServerWithAnError(t *testing.T) {
	if want := "  An apply can stop at a server with an error."; serverStops != want {
		t.Errorf("got %q, want %q", serverStops, want)
	}
	if long := newPlanCmd().Long; !strings.Contains(long, "An apply can stop there too.") || strings.Contains(long, "unless a step") {
		t.Errorf("the help says\n%s", long)
	}
	const failed, server, client = "not compared: x", config.RoleMaster, config.RoleClient
	for name, tt := range map[string]struct {
		nodes []engine.NodePlan
		want  int
	}{
		"two servers":    {[]engine.NodePlan{{Key: "a", Role: server, Error: failed}, {Key: "b", Role: server, Error: failed}}, 1},
		"a client":       {[]engine.NodePlan{{Key: "a", Role: server}, {Key: "b", Role: client, Error: failed}}, 0},
		"not reached":    {[]engine.NodePlan{{Key: "a", Role: server, Error: "not reached: x", NotReached: true}}, 0},
		"an interrupt":   {[]engine.NodePlan{{Key: "a", Role: server, Error: "not compared: interrupted"}}, 0},
		"no plan of one": {[]engine.NodePlan{{Key: "a", Role: server, Error: "not compared"}}, 0},
	} {
		var b strings.Builder
		var p planReading
		p.Nodes = tt.nodes
		planText{w: &b}.write(&p)
		if got := strings.Count(b.String(), serverStops); got != tt.want {
			t.Errorf("%s: %d times, want %d:\n%s", name, got, tt.want, b.String())
		}
	}
}

// What a change says beside its lines.
func TestPlanText_Changes(t *testing.T) {
	names := make([]string, 25)
	for i := range names {
		names[i] = fmt.Sprintf("k%d", i)
	}
	r := &planReading{Nodes: []engine.NodePlan{
		{Key: "a", Restart: true, Reason: "the configuration changes", Changes: []engine.PlanChange{
			{Kind: "update", What: "/secret", Secret: true},
			{Kind: "update", What: "/env", Secret: true, Hidden: names},
			{Kind: "update", What: "/conf", Secret: true, DiffCut: true, Diff: []engine.DiffLine{{Op: "-", Text: "x"}}},
			{Kind: "mode", What: "/dir", Detail: "mode 0700, it was 0755"},
			{Kind: "delete", What: "/gone"},
			{Kind: "run", What: "firewall rules", DependsOn: "package nftables"},
			{Kind: "run", What: "sysctl", EveryTime: true},
		}},
		{Key: "a-very-long-name-of-a-node-that-has-more-than-forty-characters", Changes: []engine.PlanChange{{Kind: "unknown", What: "x"}}},
		{Key: "c", Error: "not compared: one\ntwo", Changes: []engine.PlanChange{{Kind: "create", What: "/new"}}},
	}, Cluster: []engine.ClusterChange{{Kind: engine.ClusterRefused, Name: "Rigger stack", Detail: "an apply stops here: x"}, {Kind: "delete", Name: "node old", Leaves: &engine.NodePlan{Key: "old"}}, {Kind: "delete", Name: "x"}, {Kind: "run", Name: "workbook"}},
		remove: 2}
	var b strings.Builder
	planText{w: &b}.write(r)
	pad := strings.Repeat(" ", 39)
	want := `
Nodes (3):
  a` + pad + `   6 changes, the agent restarts
    ~ /secret   content differs
    ~ /env   content differs in ` + strings.Join(names[:20], ", ") + ` and 5 more (--full shows them)
    ~ /conf
        -  x
        ... more lines change (--full shows them)
        something that is not shown differs
    ~ /dir   mode 0700, it was 0755
    - /gone
    * firewall rules   depends on: package nftables
  a-very-long-name-of-a-node-that-has-more-than-forty-characters   no change, 1 part not compared
    ? x   not compared
  c` + pad + `   1 change found, then not compared: one
    two
    + /new
  At every apply, without a comparison: sysctl

Cluster:
  ! Rigger stack   an apply stops here: x
  - node old
  - x
  * workbook

Plan: 1 node to change, 2 nodes to remove, 2 not compared. The agent of 1 node restarts. 1 change in the cluster. An apply stops: see ! above.
`
	if got := b.String(); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// The servers plan a Rigger stack, as the output has what changes of it, and the warnings
// go to the standard error, beside the document of -o json too.
func TestPlan_StackAndWarnings(t *testing.T) {
	c := appliedPlan(t, 1)
	c.write("stack/stack.hcl", "rigger {\n  name      = \"platform\"\n  namespace = \"platform\"\n}\n")
	c.changePlan("inventory:\n", "rigger: {stack_dir: stack}\ninventory:\n")
	c.nodes["s1"].set(func(cmd string) (string, uint32, bool) {
		if strings.Contains(cmd, "'/v1/rigger/stack/check") {
			return httpOK + `{"Results":[{"Namespace":"platform","Stack":"platform","Answer":"send","Reason":"values"}]}`, 0, true
		}
		if strings.Contains(cmd, "'/v1/var/gitops/_rigger/") { // no restore holds the stack back
			return "< HTTP/1.1 404 Not Found\nvariable not found", 1, true
		}
		return httpOK + `{"Plan":{"stack":"platform","region":"eu","releases":[{"release":{"namespace":"platform","name":"cache"},"action":"upgrade","module":{"name":"redis","version":"0.4.1"}}],"outputs":[]}}`,
			0, strings.Contains(cmd, "'/v1/rigger/stack/plan")
	})
	c.nodes["c1"].set(func(cmd string) (string, uint32, bool) {
		return strings.Replace(fakeProbe, "ss\n--\n--\n", "ss\n--\nEnforcing\n--\n", 1), 0, strings.Contains(cmd, "/etc/os-release")
	})
	for _, format := range []string{formatText, formatJSON} {
		_, stdout, stderr := c.readPlan("-o", format)
		if !strings.Contains(stdout, "Rigger stack platform") || !strings.Contains(stdout, "1 release to upgrade") {
			t.Errorf("%s: no plan of the stack:\n%s", format, stdout)
		}
		if strings.Contains(stdout, "SELinux") || !strings.HasPrefix(stderr, "[WARN] ") || !strings.Contains(stderr, "SELinux is enforcing") {
			t.Errorf("%s: stderr %q\n%s", format, stderr, stdout)
		}
		if format == formatJSON {
			readDocument(t, stdout)
		}
	}
}

// Without --full a difference has 40 lines.
func TestPlan_Full(t *testing.T) {
	c := appliedPlan(t, 1)
	c.nodes["c1"].put("/etc/sysctl.d/99-norca-production.conf", strings.Repeat("vm.swappiness = 7\n", 100))
	_, stdout, _ := c.readPlan()
	const more = "\n        ... more lines change (--full shows them)\n"
	if n := strings.Count(stdout, "        -  vm.swappiness = 7\n"); n != 40 || !strings.Contains(stdout, more) {
		t.Errorf("%d lines:\n%s", n, stdout)
	}
	_, stdout, _ = c.readPlan("--full")
	if n := strings.Count(stdout, "        -  vm.swappiness = 7\n"); n < 99 || strings.Contains(stdout, more) {
		t.Errorf("--full: %d lines", n)
	}
	_, stdout, _ = c.readPlan("-o", "json")
	if !strings.Contains(stdout, `"diff_cut": true`) {
		t.Error("the JSON does not say that the difference is cut")
	}
}

// The token of the requests: --token-file, NORCA_TOKEN, and else the stored one.
func TestPlan_Token(t *testing.T) {
	c := newFakeCluster(t, strings.Replace(readHead, "security: {", "security: {acl: {enabled: true, auto_bootstrap: false},", 1), 0, nil)
	c.apply()
	token := func(args ...string) string {
		t.Helper()
		var used []string
		c.nodes["s1"].set(func(cmd string) (string, uint32, bool) {
			if strings.Contains(cmd, "/v1/acl/token/self") {
				_, name, _ := strings.Cut(cmd, "/cli-")
				env := c.nodes["s1"].content("/var/lib/norca-deployer/cli-" + name[:len("0123456789abcdef.env")])
				_, env, _ = strings.Cut(env, "NORCA_TOKEN='")
				env, _, _ = strings.Cut(env, "'")
				used = append(used, env)
				return httpOK + `{"Type":"management"}`, 0, true
			}
			return "", 0, false
		})
		code, stdout, stderr := c.readPlan(args...)
		if code != exitOK || stderr != "" || strings.Contains(stdout, "-token-") {
			t.Errorf("exit code %d, stderr %q\n%s", code, stderr, stdout)
		}
		return strings.Join(used, ",")
	}
	if got := token(); got != "" {
		t.Errorf("without a token %q was used", got)
	}
	c.write(".norca-deployer/management-token-eu", "the-token-stored")
	if got := token(); got != "the-token-stored" {
		t.Errorf("the stored token: %q", got)
	}
	t.Setenv("NORCA_TOKEN", "the-token-env")
	if got := token(); got != "the-token-env" {
		t.Errorf("NORCA_TOKEN: %q", got)
	}
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("the-token-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := token("--token-file", file); got != "the-token-file" {
		t.Errorf("--token-file: %q", got)
	}

	// A file that the deployer encrypted, as its own token files are.
	refused := func(name, path, why string) {
		t.Helper()
		if code, stdout, stderr := c.readPlan("--detailed-exitcode", "--token-file", path); code != exitError || !strings.Contains(stderr, "[ERROR] --token-file") ||
			!strings.Contains(stderr, why) || strings.Contains(stderr, crypto.EncryptedPrefix) || stdout != "" {
			t.Errorf("%s: exit code %d, stderr %q\n%s", name, code, stderr, stdout)
		}
	}
	key, raw, err := crypto.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	vault, err := crypto.NewVault(raw)
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := vault.Encrypt("the-token-encrypted\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(encrypted+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused("without the master key", file, "is encrypted but no master key is available")
	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", key)
	if got := token("--token-file", file); got != "the-token-encrypted" {
		t.Errorf("an encrypted file: %q", got)
	}

	if err := os.WriteFile(file, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused("an empty file", file, "is empty")
	refused("no file", file+"-missing", "not found")
	// A script with an empty variable must not get another token without a word.
	refused("an empty name", "", "no file")
}

// Each error after the flags is in a document of -o json too. The offline plan has none,
// as before.
func TestPlan_JSONError(t *testing.T) {
	c := appliedPlan(t, 1)
	damaged := filepath.Join(t.TempDir(), "plan.yaml")
	if err := os.WriteFile(damaged, []byte("metadata: {name: prod, region: eu, colour: red}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name  string
		args  []string
		key   string
		nodes int
	}{
		{"no plan", []string{"-c", c.plan + "-missing"}, "", 0},
		{"a plan with an error", []string{"-c", damaged}, "", 0},
		{"a wrong master key", nil, "no-key", 2},
		{"no token file", []string{"--token-file", c.plan + "-missing"}, "", 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("NORCA_DEPLOYER_SECRET_KEY", tt.key)
			code, stdout, stderr := c.readPlan(append([]string{"-o", "json", "--detailed-exitcode"}, tt.args...)...)
			res := readDocument(t, stdout)
			if code != exitError || res.Error == "" || stderr != "[ERROR] "+res.Error+"\n" || strings.Contains(stdout, "null") {
				t.Errorf("exit code %d, stderr %q\n%s", code, stderr, stdout)
			}
			if want := (planSummary{Result: resultIncomplete, NodesNotCompared: tt.nodes}); res.Summary != want || len(res.Nodes) != tt.nodes {
				t.Errorf("%d nodes, summary %+v, want %+v", len(res.Nodes), res.Summary, want)
			}
			if code, stdout, _ := c.readPlan(append([]string{"--detailed-exitcode"}, tt.args...)...); code != exitError || stdout != "" {
				t.Errorf("text: exit code %d\n%s", code, stdout)
			}
			if len(tt.args) > 0 && tt.args[0] == "--token-file" {
				return
			}
			if code, stdout, stderr := c.readPlan(append([]string{"-o", "json", "--offline"}, tt.args...)...); code != exitError || stdout != "" || stderr == "" {
				t.Errorf("--offline: exit code %d, stderr %q\n%s", code, stderr, stdout)
			}
		})
	}
}

// fullDisk takes n bytes.
type fullDisk struct{ n int }

func (w *fullDisk) Write(p []byte) (int, error) {
	if w.n -= len(p); w.n < 0 {
		return 0, errors.New("no space left on device")
	}
	return len(p), nil
}

// A plan that is cut must not look like a whole one.
func TestPlan_OutputNotWritten(t *testing.T) {
	c := appliedPlan(t, 1)
	c.nodes["c1"].edit(t, unitOf, "[Unit]", "[Unit]\n#")
	for _, args := range [][]string{nil, {"--detailed-exitcode"}, {"-o", "json"}, {"--offline"}, {"--offline", "-o", "json"}} {
		_, whole, _ := c.readPlan(args...)
		for _, n := range []int{0, len(whole) / 2, len(whole) - 1} {
			var stderr strings.Builder
			code := run(append([]string{"plan", "-c", c.plan}, args...), &fullDisk{n}, &stderr)
			if code != exitError || !strings.Contains(stderr.String(), "no space left on device") {
				t.Errorf("%q after %d bytes: exit code %d, stderr %q", args, n, code, stderr.String())
			}
		}
	}
}

// --offline reads no node, so the flags about the nodes do not go with it. An exit code of
// 0 for "nothing to change" would be a lie.
func TestPlanOffline_Flags(t *testing.T) {
	for _, flag := range []string{"--full", "--detailed-exitcode", "--token-file=x"} {
		code, stdout, stderr := execute(t, "plan", "--offline", flag, "-c", exampleSingleNode)
		name, _, _ := strings.Cut(flag, "=")
		if code != exitUsage || stdout != "" || !strings.Contains(stderr, name+" ") {
			t.Errorf("%s: exit code %d, stdout %q, stderr %q", flag, code, stdout, stderr)
		}
	}
}
