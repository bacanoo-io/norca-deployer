// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// leavingPlan is clusterPlan with one more client, and leavingAfter the same without it and
// with another node pool.
const (
	leavingClient = "  clients:\n    - {host: 10.0.0.4, hostname: c1}\n"
	leavingPool   = "  - {name: gpu, description: with a GPU}"
)

// leavingCluster is a cluster after an apply, whose plan then takes nodes out. entries are
// the lines of inventory.decommission. Each of these nodes has something to remove.
func leavingCluster(t *testing.T, more string, entries ...string) (*readCluster, *clusterAPI) {
	t.Helper()
	c, f := newClusterRead(t, strings.Replace(clusterPlan, leavingClient, leavingClient+more, 1))
	f.applies = true
	c.apply(t)
	f.applies, f.calls = false, nil
	f.answers["GET /v1/nodes"] = answer200 + "[]"
	changePlan(t, c, leavingClient, "  decommission:\n    - "+strings.Join(entries, "\n    - ")+"\n"+leavingClient)
	for host, h := range c.hosts {
		answerFirst(h, func(cmd string) (string, error, bool) {
			switch {
			case host == "10.0.0.1" || host == "10.0.0.4":
			case strings.HasPrefix(cmd, "for norca_proc in /proc/"):
				return "norca-end\n", nil, true
			case strings.HasPrefix(cmd, "# preview: norca service removed\n"):
				return "removed /etc/systemd/system/norca.service\nlog the norca service stops\n", nil, true
			case strings.HasPrefix(cmd, "# preview: norca files removed\n"):
				return "removed /usr/local/bin/norca\nremoved /var/lib/norca-deployer\n", nil, true
			}
			return "", nil, false
		})
	}
	return c, f
}

const leavingC2 = "    - {host: 10.0.0.5, hostname: c2}\n"

// leavingLines are the changes of the cluster, and what each node that leaves has.
func leavingLines(t *testing.T, c *readCluster, r *Runner) (lines []string, left map[string]NodePlan) {
	t.Helper()
	var res Preview
	var err error
	if out := captureStdout(t, func() { res, err = r.Preview(t.Context(), "") }); out != "" {
		t.Errorf("printed %q", out)
	}
	if err != nil {
		t.Fatal(err)
	}
	noPlanSecret(t, "the cluster", res, r.Notes())
	for host, h := range c.hosts {
		if h.writes > 0 && host != "10.0.0.1" { // which gets the files of the requests
			t.Errorf("%s was written", host)
		}
	}
	left = map[string]NodePlan{}
	for _, ch := range res.Cluster {
		lines = append(lines, ch.Kind+" "+ch.Name+": "+ch.Detail)
		if ch.Leaves != nil {
			left[ch.Leaves.Key] = *ch.Leaves
		}
	}
	return lines, left
}

// The line of a node that leaves says in short what goes from its machine, and its NodePlan
// has all of it.
func TestPreview_NodeThatLeaves(t *testing.T) {
	const goes = "delete node c2: the apply decommissions it and removes Norca from the machine (files and directories: 3); "
	for entry, want := range map[string]string{
		"{hostname: c2}":                    goes + "its data, logs and applications stay, and so do its firewall rules",
		"{hostname: c2, purge_data: true}":  goes + "its data, logs and applications go too, and its firewall rules stay",
		"{hostname: c2, unreachable: true}": "delete node c2: the apply takes it out of the cluster, and leaves the machine as it is (unreachable: true)",
	} {
		t.Run(entry, func(t *testing.T) {
			c, _ := leavingCluster(t, leavingC2, entry)
			lines, left := leavingLines(t, c, c.runner())
			sameLines(t, lines, []string{want})
			var got []string
			for _, ch := range left["c2"].Changes {
				got = append(got, ch.Kind+" "+ch.What)
			}
			changes := []string{"delete /etc/systemd/system/norca.service", "run the norca service stops", "delete /usr/local/bin/norca", "delete /var/lib/norca-deployer"}
			if strings.Contains(entry, "unreachable") {
				changes = nil
				if asked := c.hosts["10.0.0.5"].cmds; len(asked) > 0 {
					t.Errorf("asked %q", asked)
				}
			}
			sameLines(t, got, changes)
			if n := left["c2"]; n.Key != "c2" || n.Host != "10.0.0.5" || n.Role != config.RoleClient || n.Error != "" || n.Restart {
				t.Errorf("got %+v", n)
			}
		})
	}
}

// The deployer sets no firewall on Windows.
func TestLeavingText_Windows(t *testing.T) {
	n := &nodeDraft{changes: []changeDraft{{change: connector.NodeChange{Kind: connector.ChangeDelete}}}}
	for purge, end := range map[bool]string{false: "applications stay", true: "applications go too"} {
		d := &config.DecommissionNode{PurgeData: purge}
		d.Platform = "windows"
		if got := leavingText(d, n); !strings.HasSuffix(got, "(files and directories: 1); its data, logs and "+end) {
			t.Errorf("got %q", got)
		}
	}
}

// An apply stops at a node that leaves and does not answer, after the nodes of the plan and
// before the rest of the cluster. The plan says so, with the words of the apply.
func TestPreview_NodeThatLeavesDoesNotAnswer(t *testing.T) {
	c, f := leavingCluster(t, leavingC2, "{hostname: c2}")
	plan := c.plan
	plan.NodePools[0].Description = "with two GPUs"
	dead := func(r *Runner) *Runner {
		next := r.connect
		r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
			if n.Host == "10.0.0.5" {
				return nil, errors.New("no route")
			}
			return next(n)
		}
		return r
	}
	const cannot = "10.0.0.5 cannot be reached, so Norca cannot be uninstalled from it (nothing was changed for it): connection error: no route"
	lines, left := leavingLines(t, c, dead(c.runner()))
	sameLines(t, lines, []string{
		"refused node c2: an apply stops here: " + cannot + ". If the machine is gone for good, set unreachable: true on its inventory.decommission entry; " +
			"the nodes of the plan are done by then",
		"update node pool gpu: changed since the last apply; an apply stops before it, at node c2",
	})
	if n := left["c2"]; !n.NotReached || n.Error != "not reached: connection error: no route" || len(n.Changes) != 0 {
		t.Errorf("got %+v", n)
	}

	// The apply does the nodes, and asks nothing for the rest.
	f.applies, f.calls = true, nil
	c.plan.Inventory.Clients[0].ClientSettings = &config.ClientSettings{Meta: map[string]string{"rack": "r1"}}
	var err error
	captureStdout(t, func() { err = dead(c.runner()).Apply(t.Context()) })
	if err == nil || !strings.Contains(err.Error(), cannot) {
		t.Errorf("the apply: %v", err)
	}
	if hcl := string(c.hosts["10.0.0.4"].files["/etc/norca.d/norca.hcl"]); !strings.Contains(hcl, "r1") {
		t.Errorf("c1 was not done:\n%s", hcl)
	}
	if slices.ContainsFunc(f.calls, func(s string) bool { return strings.Contains(s, "/v1/node/pool") || strings.Contains(s, "/drain") }) {
		t.Errorf("the apply went on: %q", f.calls)
	}
}

// The order is that of an apply: the clients first. What was done before the stop is there.
func TestPreview_NodesThatLeaveInOrder(t *testing.T) {
	entry := func(name, role string) *config.DecommissionNode {
		return &config.DecommissionNode{Hostname: name, Role: role}
	}
	mixed := &Runner{decom: []*config.DecommissionNode{entry("s2", config.RoleMaster), entry("c3", config.RoleClient), entry("c2", config.RoleClient)}}
	var names []string
	for _, tg := range mixed.leavingTargets() {
		names = append(names, tg.node.Hostname)
	}
	if want := []string{"c3", "c2", "s2"}; !slices.Equal(names, want) {
		t.Errorf("order %q, want %q", names, want)
	}

	c, _ := leavingCluster(t, leavingC2+"    - {host: 10.0.0.6, hostname: c3}\n", "{hostname: c3}", "{hostname: c2}")
	r := c.runner()
	next := r.connect
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		if n.Host == "10.0.0.5" {
			return nil, errors.New("no route")
		}
		return next(n)
	}
	lines, _ := leavingLines(t, c, r)
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "delete node c3: ") || !strings.HasSuffix(lines[1], "; the nodes of the plan are done by then, and so is the decommission of c3") {
		t.Errorf("got %q", lines)
	}
}

// noRoute makes the nodes at these addresses unreachable.
func noRoute(r *Runner, hosts ...string) *Runner {
	next := r.connect
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		if slices.Contains(hosts, n.Host) {
			return nil, errors.New("no route")
		}
		return next(n)
	}
	return r
}

// The second of two nodes that do not answer is not reached by the apply, and nothing says
// that the first one is done.
func TestPreview_TwoNodesThatLeaveDoNotAnswer(t *testing.T) {
	c, _ := leavingCluster(t, leavingC2+"    - {host: 10.0.0.6, hostname: c3}\n", "{hostname: c2}", "{hostname: c3}")
	lines, _ := leavingLines(t, c, noRoute(c.runner(), "10.0.0.5", "10.0.0.6"))
	const entry = "on its inventory.decommission entry"
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "refused node c2: ") || !strings.HasSuffix(lines[0], entry+"; the nodes of the plan are done by then") ||
		!strings.HasPrefix(lines[1], "refused node c3: ") || !strings.HasSuffix(lines[1], entry+"; an apply stops before it, at node c2") {
		t.Errorf("got %q", lines)
	}
}

// If the apply stops before its first change, no line says that the nodes are done.
func TestPreview_ServerAndNodeThatLeavesDoNotAnswer(t *testing.T) {
	c, _ := leavingCluster(t, leavingC2, "{hostname: c2}")
	r := noRoute(c.runner(), "10.0.0.1", "10.0.0.5")
	lines, _ := leavingLines(t, c, r)
	if len(r.Notes().Refusals) == 0 {
		t.Fatal("the server is no refusal")
	}
	if len(lines) == 0 || !strings.HasPrefix(lines[0], "refused node c2: ") || strings.Contains(lines[0], "done by then") {
		t.Errorf("got %q", lines)
	}
}

// A decommission needs the management token of the deployer. Without it the apply stops
// after the nodes of the plan, and the plan says so, also when the user gives a token.
func TestPreview_NodeThatLeavesWithoutToken(t *testing.T) {
	const why = "decommission needs the ACL management token (.norca-deployer/management-token-eu)"
	for _, tt := range []struct {
		name      string
		bootstrap bool
		token     string
		want      []string
	}{
		{"no bootstrap", false, "", []string{
			"refused node c2: an apply stops here: " + why + "; the nodes of the plan are done by then",
			"delete node c3: the apply decommissions it and removes Norca from the machine (files and directories: 3); its data, logs and applications stay, and so do its firewall rules; an apply stops before it, at node c2",
		}},
		{"no bootstrap, and a token of the user", false, "given", []string{
			"refused node c2: an apply stops here: " + why + "; the nodes of the plan are done by then",
			"delete node c3: the apply decommissions it and removes Norca from the machine (files and directories: 3); its data, logs and applications stay, and so do its firewall rules; an apply stops before it, at node c2",
		}},
		{"a lost token", true, "", []string{
			"unknown node c2: not compared: " + why + ", and an apply makes one only if nobody bootstrapped the ACLs of the cluster before",
			"unknown node c3: not compared: " + why + ", and an apply makes one only if nobody bootstrapped the ACLs of the cluster before",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := leavingCluster(t, leavingC2+"    - {host: 10.0.0.6, hostname: c3}\n", "{hostname: c2}", "{hostname: c3}")
			c.plan.Security.ACL.AutoBootstrap = tt.bootstrap
			if err := os.Remove(filepath.Join(c.plan.BaseDir(), config.StateDirName, "management-token-eu")); err != nil {
				t.Fatal(err)
			}
			res, err := c.runner().Preview(t.Context(), tt.token)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, ch := range res.Cluster {
				if ch.Leaves != nil {
					got = append(got, ch.Kind+" "+ch.Name+": "+ch.Detail)
				}
			}
			sameLines(t, got, tt.want)

			f.applies, f.calls = true, nil
			captureStdout(t, func() { err = c.runner().Apply(t.Context()) })
			if !tt.bootstrap && (err == nil || !strings.Contains(err.Error(), why)) {
				t.Errorf("the apply: %v", err)
			}
		})
	}
}

// A token that is of no use promises no decommission, and a cluster without ACLs needs none.
func TestPreview_NodeThatLeavesAndTheStoredToken(t *testing.T) {
	const (
		missing = "decommission needs the ACL management token (.norca-deployer/management-token-eu)"
		goes    = "delete node c2: the apply decommissions it and removes Norca"
	)
	write := func(text string) func(*testing.T, *readCluster, *clusterAPI) {
		return func(t *testing.T, c *readCluster, _ *clusterAPI) {
			writeFiles(t, c.plan.BaseDir(), map[string]string{config.StateDirName + "/management-token-eu": text})
		}
	}
	refuse := func(_ *testing.T, _ *readCluster, f *clusterAPI) {
		f.answers["GET /v1/acl/token/self"] = "< HTTP/1.1 403 Forbidden\nPermission denied"
	}
	noACL := func(t *testing.T, c *readCluster, f *clusterAPI) {
		write("")(t, c, f)
		c.plan.Security.ACL.Enabled = false
	}
	for _, tt := range []struct {
		name  string
		set   func(*testing.T, *readCluster, *clusterAPI)
		token string
		want  string
	}{
		{"good", func(*testing.T, *readCluster, *clusterAPI) {}, "", goes},
		{"refused", refuse, "", "unknown node c2: not compared: the cluster does not accept the ACL token"},
		{"empty", write(""), "", "refused node c2: an apply stops here: " + missing},
		{"cannot be read", write(crypto.EncryptedPrefix + "abc"), "", "unknown node c2: not compared: the management token: "},
		{"cannot be read, and one of the user", write(crypto.EncryptedPrefix + "abc"), "given", "unknown node c2: not compared: the management token: "},
		{"the one of the user is refused", refuse, "given", goes},
		{"no ACLs", noACL, "", goes},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := leavingCluster(t, leavingC2, "{hostname: c2}")
			c.plan.Security.ACL.AutoBootstrap = false
			tt.set(t, c, f)
			res, err := c.runner().Preview(t.Context(), tt.token)
			if err != nil {
				t.Fatal(err)
			}
			if got := res.Cluster[0]; got.Leaves == nil || !strings.HasPrefix(got.Kind+" "+got.Name+": "+got.Detail, tt.want) {
				t.Errorf("got %s %s: %s", got.Kind, got.Name, got.Detail)
			}
		})
	}
}

// A node that answers and is lost then is no certain stop, and its line does not say that
// nothing goes from the machine.
func TestPreview_NodeThatLeavesIsLost(t *testing.T) {
	c, _ := leavingCluster(t, leavingC2, "{hostname: c2}")
	answerFirst(c.hosts["10.0.0.5"], func(cmd string) (string, error, bool) {
		return "", errors.New("exit status 255"), strings.HasPrefix(cmd, "# preview: norca files removed")
	})
	lines, left := leavingLines(t, c, c.runner())
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "delete node c2: the apply decommissions it; what goes from the machine is not compared: ") {
		t.Errorf("got %q", lines)
	}
	if n := left["c2"]; n.NotReached || !strings.HasPrefix(n.Error, "not compared: ") {
		t.Errorf("got %+v", n)
	}

	// What was read before is no list of what goes.
	setReadLimit(t, 200*time.Millisecond)
	end := make(chan struct{})
	t.Cleanup(func() { close(end) })
	answerFirst(c.hosts["10.0.0.5"], func(cmd string) (string, error, bool) {
		if strings.HasPrefix(cmd, "# preview: norca files removed") {
			<-end
		}
		return "open the service\t\n", nil, strings.HasPrefix(cmd, "# preview: ")
	})
	lines, left = leavingLines(t, c, c.runner())
	if want := "delete node c2: the apply decommissions it; what goes from the machine is not compared: "; len(lines) != 1 || !strings.HasPrefix(lines[0], want) || !strings.Contains(lines[0], "the node gave no answer within 200ms") {
		t.Errorf("a node that hangs: %q", lines)
	}
	if n := left["c2"]; n.NotReached || !strings.HasPrefix(n.Error, "not compared: ") || len(n.Changes) > 0 {
		t.Errorf("a node that hangs: %+v", n)
	}
}

// The nodes that leave are among those that are read at the same time, and add none to them.
func TestPreview_NodesThatLeaveAtOnce(t *testing.T) {
	var more strings.Builder
	var entries []string
	for i := range 6 {
		fmt.Fprintf(&more, "    - {host: 10.0.1.%d, hostname: n%d}\n", i+1, i+1)
		entries = append(entries, fmt.Sprintf("{hostname: n%d}", i+1))
	}
	c, _ := leavingCluster(t, more.String(), entries...)
	var now, most atomic.Int32
	for _, h := range c.hosts {
		answerFirst(h, func(cmd string) (string, error, bool) {
			n := now.Add(1)
			defer now.Add(-1)
			for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
			}
			if strings.HasPrefix(cmd, "# preview: norca service removed") {
				time.Sleep(20 * time.Millisecond)
			}
			return "", nil, false
		})
	}
	r := c.runner()
	r.ReadAtOnce = 3
	if lines, _ := leavingLines(t, c, r); len(lines) != 6 {
		t.Errorf("got %q", lines)
	}
	if n := most.Load(); n < 2 || n > 3 {
		t.Errorf("%d nodes at the same time, want 3 at most", n)
	}
}

// The check of the daemon does not connect a node that leaves.
func TestNodeChecker_NodeThatLeaves(t *testing.T) {
	c, _ := leavingCluster(t, leavingC2, "{hostname: c2}")
	c.check(t, c.checker(func(host string) {
		if host == "10.0.0.5" {
			t.Error("c2 was connected")
		}
	}))
	if asked := c.hosts["10.0.0.5"].cmds; len(asked) > 0 {
		t.Errorf("asked %q", asked)
	}
}

// A plan reads the ID on the machine of a node without a hostname too, and says that the apply
// stops at it.
func TestPreview_NodeWithoutHostnameLeaves(t *testing.T) {
	const (
		id      = "55555555-5555-5555-5555-555555555555"
		has     = answer200 + `{"ID":"` + id + `","Name":"c2"}`
		denied  = "< HTTP/1.1 403 Forbidden\nPermission denied"
		unknown = "< HTTP/1.1 404 Not Found\nnode not found"
		goes    = "delete node c2: the apply decommissions it and removes Norca from the machine"
	)
	for _, tt := range []struct {
		name, id, cluster, token, hostname string
		more                               string
		want                               string
	}{
		{"the node", id, has, "", "c2", "", goes},
		{"not in the cluster any more", id, unknown, "", "c2", "", goes},
		{"a warning of the check", id, has, "", "c2", "no region", goes},
		{"another node", id, has, "", "c3", "", "refused node c3: an apply stops here: the machine 10.0.0.5 is the node c2 of the cluster, " +
			"and the entry has the hostname c3 (nothing was changed for it). If this machine leaves, set hostname: c2 on its inventory.decommission entry. " +
			"If another one leaves, correct the host; the nodes of the plan are done by then"},
		{"no ID", "", has, "", "c2", "", "refused node c2: an apply stops here: cannot tell whether the machine 10.0.0.5 is the node c2 of the cluster"},
		{"a token without node:read", id, denied, "given", "c2", "", "unknown node c2: not compared: the token has no right node:read"},
		{"no management token", id, has, "", "c3", "no token", "unknown node c3: not compared: decommission needs the ACL management token"},
		{"no machine", id, has, "", "c2", "no machine", "refused node c2: an apply stops here: 10.0.0.5 cannot be reached, so Norca cannot be uninstalled from it (nothing was changed for it): " +
			"connection error: no route. If the node is gone for good, take it out by hand: "},
		{"a connection that breaks", id, has, "", "c2", "breaks", "delete node c2: the apply decommissions it; what goes from the machine is not compared: "},
		{"no answer from the servers", id, has, "", "c2", "no servers", "unknown node c2: not compared: the servers do not answer"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, f := leavingCluster(t, "    - {host: 10.0.0.5}\n", "{host: 10.0.0.5, hostname: "+tt.hostname+"}")
			f.answers["GET /v1/node/"+id] = tt.cluster
			h := c.hosts["10.0.0.5"]
			if tt.id != "" {
				h.files["/var/lib/norca/client/client-id"] = []byte(tt.id)
			}
			r := c.runner()
			broken := false
			switch tt.more {
			case "no servers":
				f.answers["GET /v1/regions"] = "connect: connection refused"
			case "no machine":
				noRoute(r, "10.0.0.5")
			case "no region":
				h.files["/etc/norca.d/norca.hcl"] = []byte("server {}\n")
			case "no token":
				if err := os.Remove(filepath.Join(c.plan.BaseDir(), config.StateDirName, "management-token-eu")); err != nil {
					t.Fatal(err)
				}
			case "breaks":
				answerFirst(h, func(cmd string) (string, error, bool) {
					if strings.HasPrefix(cmd, "# preview: norca files removed") {
						broken = true
						h.remove("/var/lib/norca/client/client-id") // no file can be read any more
					}
					return "", errors.New("the connection is closed"), broken
				})
			}
			var res Preview
			var err error
			if out := captureStdout(t, func() { res, err = r.Preview(t.Context(), tt.token) }); out != "" {
				t.Errorf("printed %q", out)
			}
			if err != nil {
				t.Fatal(err)
			}
			warned := slices.ContainsFunc(r.Notes().Warnings, func(w string) bool { return strings.Contains(w, "could not fully check") })
			if warned != (tt.more == "no region") {
				t.Errorf("warnings %q", r.Notes().Warnings)
			}
			got := res.Cluster[0]
			if line := got.Kind + " " + got.Name + ": " + got.Detail; !strings.HasPrefix(line, tt.want) {
				t.Errorf("got  %s\nwant %s", line, tt.want)
			}
			if got.Leaves == nil || got.Leaves.Key != "10.0.0.5" {
				t.Errorf("got %+v", got.Leaves)
			}
			if slices.ContainsFunc(h.cmds, func(cmd string) bool { return strings.Contains(cmd, "/norca' ") }) {
				t.Error("the program of the machine that leaves was called")
			}
		})
	}
}

// The plan finds a node by its ID as an apply does, and names the other nodes that stay.
func TestPreview_NodeByItsID(t *testing.T) {
	const (
		id, other = "55555555-5555-5555-5555-555555555555", "66666666-6666-6666-6666-666666666666"
		goes      = "delete node c2: the apply decommissions it"
		out       = "delete node c2: the apply takes it out of the cluster"
		live      = `{"ID":"` + other + `","Name":"c2","Status":"ready","Address":"10.0.0.9"}`
		own       = `{"ID":"` + id + `","Name":"c2","Status":"ready","Address":"10.0.0.5"}`
		stays     = "The cluster has another node with the name c2, which stays: " + other + " (10.0.0.9, ready)"
	)
	for name, tt := range map[string]struct {
		entry                 string // "" for {hostname: c2}
		nameless              bool   // the list has the node without a hostname
		machine, listed       string
		begun, unsure, silent bool
		nodes                 string
		name                  string // what the servers call the node of the ID
		both                  bool   // c1 has the ID too
		want, warns           string
	}{
		"the ID of the machine":          {machine: id, nodes: own + "," + live, want: goes, warns: stays},
		"the ID of the list":             {listed: id, nodes: own + "," + live, want: goes, warns: stays},
		"no ID, and two that run":        {nodes: own + "," + live, want: "refused node c2: an apply stops here: nobody can tell which node with the name c2 leaves: 2 of them are not down"},
		"no ID":                          {nodes: own, want: goes},
		"unreachable":                    {entry: "{hostname: c2, unreachable: true}", listed: id, nodes: own + "," + live, want: out, warns: stays},
		"unreachable, no hostname":       {entry: "{host: 10.0.0.5, hostname: c2, unreachable: true}", nameless: true, listed: id, nodes: own + "," + live, want: out, warns: stays},
		"gone":                           {machine: id, nodes: live, want: goes, warns: stays},
		"gone, nobody knows the machine": {machine: id, unsure: true, nodes: live, want: "refused node c2: an apply stops here: the cluster does not have the node of the machine 10.0.0.5 any more", warns: stays},
		"gone, the machine has the ID":   {machine: id, listed: id, unsure: true, nodes: live, want: goes, warns: "could not fully check"},
		"no answer from the servers":     {unsure: true, silent: true, want: goes, warns: "could not fully check"},
		"the node at its address is down": {entry: "{hostname: c2, unreachable: true}", nodes: strings.Replace(own, "ready", "down", 1) + "," + live,
			want: "refused node c2: an apply stops here: nobody can tell which node with the name c2 leaves: the one that is not down has another address"},
		"another node now":                           {entry: "{hostname: c2, unreachable: true}", listed: id, name: "c5", want: out, warns: "belongs to the node c5 of the cluster now"},
		"another node now, and the machine is there": {listed: id, name: "c5", want: "refused node c2: an apply stops here: the node of the entry is the node c5 of the cluster"},
		"two nodes with one ID":                      {listed: id, both: true, nodes: own, want: "refused node c2: an apply stops here: the list of installed nodes has the ID " + id + " of the node c2 for c1 too"},
		"two IDs":                                    {machine: id, listed: other, nodes: own, want: goes, warns: "the machine has the ID " + id + ", and the list of installed nodes has the ID " + other},
		"an installation that broke off, and the ID of the list": {begun: true, listed: id, nodes: own, want: goes},
		"an installation that broke off":                         {begun: true, nodes: live, want: goes, warns: stays},
	} {
		t.Run(name, func(t *testing.T) {
			line, hostname := leavingC2, "c2"
			if tt.nameless {
				line, hostname = "    - {host: 10.0.0.5}\n", "10.0.0.5"
			}
			c, f := leavingCluster(t, line, cmp.Or(tt.entry, "{hostname: c2}"))
			f.answers["GET /v1/nodes"] = answer200 + "[" + tt.nodes + "]"
			f.answers["GET /v1/node/"+id] = "< HTTP/1.1 404 Not Found\nnode not found"
			if strings.Contains(tt.nodes, id) {
				f.answers["GET /v1/node/"+id] = answer200 + own
			}
			if tt.name != "" {
				f.answers["GET /v1/node/"+id] = answer200 + strings.Replace(own, "c2", tt.name, 1)
			}
			if tt.silent {
				f.answers["GET /v1/regions"] = "connect: connection refused"
			}
			h := c.hosts["10.0.0.5"]
			if tt.machine != "" {
				h.files["/var/lib/norca/client/client-id"] = []byte(tt.machine)
			}
			if tt.unsure {
				h.files["/etc/norca.d/norca.hcl"] = []byte("server {}\n")
			}
			r := c.runner()
			store, err := state.Open(c.plan, nil)
			if err != nil {
				t.Fatal(err)
			}
			inst, err := store.LoadInstalled("eu")
			if err != nil {
				t.Fatal(err)
			}
			inst.Nodes[hostname].ClientID = tt.listed
			if tt.both {
				inst.Nodes["c1"].ClientID = id
			}
			if tt.begun {
				inst.Nodes[hostname].State = state.StateInstalling
				delete(h.files, "/etc/norca.d/norca.hcl")
				delete(h.files, "/etc/norca.d/tls/ca.pem")
				delete(h.files, "/usr/local/bin/norca")
				delete(h.files, "/etc/systemd/system/norca.service")
			}
			if err := store.SaveInstalled(inst); err != nil {
				t.Fatal(err)
			}
			lines, _ := leavingLines(t, c, r)
			if len(lines) != 1 && !tt.silent || !strings.HasPrefix(strings.Join(lines, "\n"), tt.want) {
				t.Errorf("got  %q\nwant %s", lines, tt.want)
			}
			warnings := strings.Join(r.Notes().Warnings, "\n")
			if !strings.Contains(warnings, tt.warns) || tt.warns == "" && warnings != "" {
				t.Errorf("warnings %q, want %q", warnings, tt.warns)
			}
			after, err := store.LoadInstalled("eu")
			if err != nil {
				t.Fatal(err)
			}
			if after.Nodes[hostname].ClientID != tt.listed {
				t.Error("the plan wrote the list")
			}
		})
	}
}
