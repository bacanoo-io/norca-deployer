// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const agentConfig = "/etc/norca.d/norca.hcl"

// limitedRun is a limited apply, or a full one without a limit, over connections that note what
// each host gets.
type limitedRun struct {
	*Runner
	logs map[string]*commandLog
	out  string
	err  error
}

func (c *readCluster) limitedApply(t *testing.T, set func(*Runner), limit ...string) *limitedRun {
	t.Helper()
	return c.limitedApplyUntil(t.Context(), t, set, limit...)
}

func (c *readCluster) limitedApplyUntil(ctx context.Context, t *testing.T, set func(*Runner), limit ...string) *limitedRun {
	t.Helper()
	res := &limitedRun{Runner: c.runner(), logs: map[string]*commandLog{}}
	if len(limit) > 0 {
		res.Selection = selected(t, c.plan, limit...)
	}
	res.AcceptRelease = true
	if set != nil {
		set(res.Runner)
	}
	var mu sync.Mutex
	res.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		mu.Lock()
		defer mu.Unlock()
		conn, err := c.connection(n.Host)
		if err != nil {
			return nil, err
		}
		res.logs[n.Host] = &commandLog{Connector: conn}
		return res.logs[n.Host], nil
	}
	res.out = captureStdout(t, func() { res.err = res.Apply(ctx) })
	return res
}

// ownFiles are the private files of a call of the norca program, which are on a node while the
// call runs, also when it only reads.
var ownFiles = regexp.MustCompile(`^> /var/lib/norca-deployer/(X\.env |X\.body |$)`)

// filesOf are the files of a host without the private ones of a call, which the call removes: a
// fake host does not run its command.
func filesOf(h *previewHost) map[string][]byte {
	res := maps.Clone(h.files)
	maps.DeleteFunc(res, func(p string, _ []byte) bool { return strings.HasPrefix(p, "/var/lib/norca-deployer/cli-") })
	return res
}

// changing finds the commands that change a node.
var changing = regexp.MustCompile(`^\$ (# apply: |rm |mv |.*systemctl (restart|start|stop|enable))`)

// changes are the lines of a log that change the node.
func (l *commandLog) changes() []string {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(l.lines), func(line string) bool {
		read := strings.HasPrefix(line, "< ") || strings.HasPrefix(line, "? ") ||
			strings.HasPrefix(line, "$ ") && !changing.MatchString(line)
		return read || ownFiles.MatchString(line)
	})
}

// changesBesideCalls are the changes without the private file of a question to the API, which goes again.
func (l *commandLog) changesBesideCalls() []string {
	return slices.DeleteFunc(l.changes(), func(line string) bool {
		return line == "> /var/lib/norca-deployer/ 0700" || strings.HasPrefix(line, "$ rm -f '/var/lib/norca-deployer/X.env' #")
	})
}

func (l *commandLog) restarts() int {
	if l == nil {
		return 0
	}
	n := 0
	for _, line := range l.lines {
		if strings.Contains(line, "systemctl restart norca |") {
			n++
		}
	}
	return n
}

// stopAgent stops the agent of a host until the next restart.
func stopAgent(h *previewHost) {
	var runs atomic.Bool
	answerFirst(h, func(cmd string) (string, error, bool) {
		switch {
		case strings.Contains(cmd, "systemctl restart norca"):
			runs.Store(true)
		case runs.Load():
		case strings.HasPrefix(cmd, "systemctl is-active --quiet norca"):
			return "", errors.New("exit status 3"), true
		case strings.Contains(cmd, "'operator' 'api'"):
			return "connection refused", errors.New("exit status 1"), true
		}
		return "", nil, false
	})
}

// runVersion is the version that the agent of a host says it is.
func runVersion(h *previewHost, version string) {
	answerFirst(h, func(cmd string) (string, error, bool) {
		return answer200 + `{"norca_version":"` + version + `","config":{}}`, nil, strings.Contains(cmd, "/v1/agent/self")
	})
}

// A client without its configuration is repaired. Nothing is written to another node, and the
// other client has no connection at all.
func TestApplyLimit_WritesOnlyToSelected(t *testing.T) {
	c, _ := appliedThreeServers(t, threeServersPlan)
	entries := func() map[string]state.InstalledNode {
		res := map[string]state.InstalledNode{}
		c.changeList(t, func(nodes map[string]*state.InstalledNode) {
			for key, e := range nodes {
				res[key] = *e
			}
		})
		return res
	}
	before := entries()
	files := map[string]map[string][]byte{}
	for host, h := range c.hosts {
		files[host] = filesOf(h)
	}
	c.hosts["10.0.0.4"].remove(agentConfig)

	run := c.limitedApply(t, nil, "c1")
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	// c1 has all files as the full apply wrote them, also the firewall rules with the addresses of
	// the nodes that are left out.
	repaired := filesOf(c.hosts["10.0.0.4"])
	if len(repaired[agentConfig]) == 0 || !strings.Contains(string(repaired["/etc/nftables.d/norca.nft"]), "10.0.0.5") {
		t.Error("c1 has no configuration, or no rule for c2")
	}
	for name, content := range files["10.0.0.4"] {
		if string(repaired[name]) != string(content) {
			t.Errorf("%s of c1 is now\n%s\nwant\n%s", name, repaired[name], content)
		}
	}
	if n := run.logs["10.0.0.4"].restarts(); n != 1 {
		t.Errorf("the agent of c1 restarted %d times", n)
	}
	if run.logs["10.0.0.5"] != nil {
		t.Errorf("c2 was connected: %q", run.logs["10.0.0.5"].lines)
	}
	for _, host := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
		if got := run.logs[host].changes(); len(got) > 0 {
			t.Errorf("%s was changed: %q", host, got)
		}
		if !maps.EqualFunc(filesOf(c.hosts[host]), files[host], slices.Equal[[]byte]) {
			t.Errorf("%s has other files", host)
		}
		if n := c.hosts[host].closed.Load(); n != 2 { // by the first apply and by this one
			t.Errorf("%s was closed %d times", host, n)
		}
	}
	after := entries()
	for key, e := range before {
		if now := after[key]; now.UpdatedAt.Equal(e.UpdatedAt) != (key != "c1") {
			t.Errorf("the entry of %s is from %v, was from %v", key, now.UpdatedAt, e.UpdatedAt)
		}
	}
}

// The servers get no write when only clients are selected, however many they are.
func TestApplyLimit_ManyClients(t *testing.T) {
	const n = 100
	var text strings.Builder
	text.WriteString(strings.Replace(twoClientsPlan, "    - {host: 10.0.0.1, hostname: s1}\n",
		"    - {host: 10.0.0.1, hostname: s1}\n    - {host: 10.0.1.2, hostname: s2}\n    - {host: 10.0.1.3, hostname: s3}\n", 1))
	for i := range n - 2 {
		fmt.Fprintf(&text, "    - {host: 10.0.2.%d, hostname: w%d}\n", i+1, i+1)
	}
	c := newReadCluster(t, text.String())
	for _, h := range c.hosts {
		agreeHost(h)
		answerFirst(h, func(cmd string) (string, error, bool) {
			return answer200 + `["a","b","c"]`, nil, strings.Contains(cmd, "/v1/status/peers")
		})
	}
	c.apply(t)
	c.plan.Metadata.Datacenter = "dc9" // each node differs

	run := c.limitedApply(t, nil, "role=client")
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	restarted := 0
	for _, l := range run.logs {
		restarted += l.restarts()
	}
	if restarted != n || len(run.logs) != n+3 {
		t.Errorf("%d agents restarted, %d nodes were connected", restarted, len(run.logs))
	}
	for _, host := range []string{"10.0.0.1", "10.0.1.2", "10.0.1.3"} {
		for _, line := range run.logs[host].lines {
			if strings.HasPrefix(line, "> ") {
				t.Errorf("%s was written: %s", host, line)
			}
		}
	}
}

// One of three servers does not run. It joins the others: it is no new cluster, for which the
// records of the cluster would be set aside.
func TestApplyLimit_StoppedServerJoins(t *testing.T) {
	c, _ := appliedThreeServers(t, threeServersPlan)
	stopAgent(c.hosts["10.0.0.2"])
	var asked atomic.Int32
	answerFirst(c.hosts["10.0.0.2"], func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "/v1/status/peers") && asked.Add(1) == 1 {
			return answer200 + `["10.0.0.1:4647","10.0.0.3:4647"]`, nil, true // it has not joined yet
		}
		return "", nil, false
	})
	old := healthPollInterval
	healthPollInterval = 0
	defer func() { healthPollInterval = old }()

	run := c.limitedApply(t, nil, "s2")
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	if strings.Contains(run.out, "New cluster") || !strings.Contains(run.out, "not running: starting it") {
		t.Errorf("printed\n%s", run.out)
	}
	if n := asked.Load(); n != 2 {
		t.Errorf("s2 was asked for its peers %d times, want until it sees three", n)
	}
	for host, want := range map[string]int{"10.0.0.1": 0, "10.0.0.2": 1, "10.0.0.3": 0} {
		if n := run.logs[host].restarts(); n != want {
			t.Errorf("%s: %d restarts, want %d", host, n, want)
		}
	}
	if aside, _ := filepath.Glob(filepath.Join(c.plan.BaseDir(), config.StateDirName, "*.before-*")); len(aside) > 0 {
		t.Errorf("records were set aside: %q", aside)
	}
}

// Two of five servers are lost, and autopilot took both out of the peers. The run repairs one of
// them: it waits for the servers that run and that it starts, and not for the other lost one.
func TestApplyLimit_OneOfTwoLostServers(t *testing.T) {
	for _, tt := range []struct {
		name  string
		peers int
		runs  bool // the selected server runs, and only restarts
		err   string
	}{
		{"it is a peer again", 4, false, ""},
		{"it is no peer yet", 3, false, "3 of 4 raft peers"},
		{"it restarts", 4, true, ""},
		{"it is no peer after its restart", 3, true, "3 of 4 raft peers"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, masters, _, cluster := testRunner(t, 5, 0)
			r.Selection = selected(t, r.plan, "10.0.0.4")
			cluster.peers = tt.peers
			for i, m := range masters {
				m.wasRunning, m.leftOut = i < 3 || i == 3 && tt.runs, i != 3
			}
			masters[3].changed = true
			err := r.restartMasters(t.Context(), masters)
			if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Errorf("err %v, want %q", err, tt.err)
			}
			if masters[3].settled != (tt.err == "") {
				t.Errorf("settled %t", masters[3].settled)
			}
		})
	}
}

// A server restarts only when the two others are healthy, although the run is not about them,
// and it must see all three afterwards.
func TestApplyLimit_OneServer(t *testing.T) {
	c, _ := appliedThreeServers(t, threeServersPlan)
	c.hosts["10.0.0.1"].remove(agentConfig)
	var mu sync.Mutex
	var events []string
	note := func(what string) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, what)
	}
	for _, host := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
		answerFirst(c.hosts[host], func(cmd string) (string, error, bool) {
			switch {
			case strings.Contains(cmd, "systemctl restart norca |"):
				note("restart " + host)
			case strings.Contains(cmd, "/v1/agent/health"):
				note("health " + host)
			case strings.Contains(cmd, "/v1/status/peers"):
				note("peers " + host)
			}
			return "", nil, false
		})
	}
	run := c.limitedApply(t, nil, "s1")
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	want := []string{"health 10.0.0.2", "peers 10.0.0.2", "health 10.0.0.3", "peers 10.0.0.3", "restart 10.0.0.1", "health 10.0.0.1", "peers 10.0.0.1"}
	if !slices.Equal(events, want) {
		t.Errorf("events %q, want %q", events, want)
	}

	// One of the others is not healthy: nothing restarts.
	c.plan.Upgrade.HealthTimeout = 0
	c.hosts["10.0.0.1"].remove(agentConfig)
	stopAgent(c.hosts["10.0.0.3"])
	run = c.limitedApply(t, nil, "s1")
	if run.err == nil || !strings.Contains(run.err.Error(), "server [10.0.0.3] is not healthy") || run.logs["10.0.0.1"].restarts() != 0 {
		t.Errorf("err %v, %d restarts", run.err, run.logs["10.0.0.1"].restarts())
	}
}

// Without a server that runs, a limited run stops before its first change, and says how the
// cluster starts.
func TestApplyLimit_NoServerRuns(t *testing.T) {
	c, _ := appliedThreeServers(t, threeServersPlan)
	for _, host := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
		stopAgent(c.hosts[host])
	}
	for _, limit := range []string{"s1", "c1", "role=master"} {
		run := c.limitedApply(t, func(r *Runner) { r.StartStoppedCluster = true }, limit)
		if run.err == nil || !strings.Contains(run.err.Error(), "no server of the plan runs") || !strings.Contains(run.err.Error(), "--start-stopped-cluster") {
			t.Errorf("%s: err %v, want the refusal", limit, run.err)
		}
		for host, l := range run.logs {
			if got := l.changes(); len(got) > 0 {
				t.Errorf("%s: %s was changed: %q", limit, host, got)
			}
		}
	}
}

// All servers stop between the check and the start: the run starts no new cluster then either.
func TestApplyLimit_NoServerRunsAnyMore(t *testing.T) {
	r, masters, _, cluster := testRunner(t, 3, 0)
	r.Selection = selected(t, r.plan, "10.0.0.2")
	for _, m := range masters {
		m.leftOut = m.node.Host != "10.0.0.2"
	}
	err := r.restartMasters(t.Context(), masters)
	if err == nil || !strings.Contains(err.Error(), "never starts a cluster (no agent was started)") || len(cluster.events) > 0 {
		t.Fatalf("err %v, events %q", err, cluster.events)
	}
}

// A server that no apply has installed stops a limited run, unless it is selected and another
// one runs.
func TestApplyLimit_ServerNotInstalled(t *testing.T) {
	for _, tt := range []struct {
		name, limit, err string
		list             func(nodes map[string]*state.InstalledNode)
		stopped          []string
	}{
		{"it is left out", "c1", "s2 is not installed yet", func(nodes map[string]*state.InstalledNode) { delete(nodes, "s2") }, nil},
		{"it was never healthy, and is left out", "c1", "s2 is not installed yet",
			func(nodes map[string]*state.InstalledNode) { nodes["s2"].State = state.StateInstalling }, nil},
		{"none is installed", "c1", "s1, s2, s3 are not installed yet", func(nodes map[string]*state.InstalledNode) { clear(nodes) }, nil},
		{"it is selected", "s2", "", func(nodes map[string]*state.InstalledNode) { delete(nodes, "s2") }, []string{"10.0.0.2"}},
		{"it is selected, and only it runs", "s2", "s2 is not installed yet, and no other server runs",
			func(nodes map[string]*state.InstalledNode) { delete(nodes, "s2") }, []string{"10.0.0.1", "10.0.0.3"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := appliedThreeServers(t, threeServersPlan)
			c.changeList(t, tt.list)
			for _, host := range tt.stopped {
				stopAgent(c.hosts[host])
			}
			run := c.limitedApply(t, nil, tt.limit)
			if tt.err == "" {
				if run.err != nil || run.logs["10.0.0.2"].restarts() != 1 {
					t.Errorf("err %v, %d restarts\n%s", run.err, run.logs["10.0.0.2"].restarts(), run.out)
				}
				if !strings.Contains(run.out, "do not know s2 yet") {
					t.Errorf("the end does not say that the others do not know the new node:\n%s", run.out)
				}
				return
			}
			if run.err == nil || !strings.Contains(run.err.Error(), tt.err) {
				t.Errorf("err %v, want %q", run.err, tt.err)
			}
			for host, l := range run.logs {
				if got := l.changes(); len(got) > 0 {
					t.Errorf("%s was changed: %q", host, got)
				}
			}
		})
	}
}

// Servers are upgraded before clients. A limited run is the only one that could do it the other
// way round.
func TestApplyLimit_NewerClientRefused(t *testing.T) {
	const c1 = "10.0.0.4"
	type versions [3]string
	for _, tt := range []struct {
		name     string
		limit    []string
		release  string
		versions versions // of s1, s2 and s3, "" for one that does not say it
		set      func(t *testing.T, c *readCluster)
		accept   bool
		err      []string
		warning  string
	}{
		{name: "the same", limit: []string{"c1"}, release: "v0.2.0", versions: versions{"0.2.0", "0.2.0", "0.2.0"}},
		{name: "older than the servers", limit: []string{"c1"}, release: "v0.2.0", versions: versions{"0.3.0", "0.2.1", "0.2.0"}},
		{name: "newer than two servers", limit: []string{"c1"}, release: "v0.3.0", versions: versions{"0.3.0", "0.2.0", "0.2.9"},
			err: []string{"v0.3.0", "s2 (v0.2.0)", "s3 (v0.2.9)", "--limit role=master"}},
		{name: "it cannot be accepted", limit: []string{"c1"}, release: "v0.3.0", versions: versions{"0.3.0", "0.2.0", ""}, accept: true,
			err: []string{"s2 (v0.2.0)"}},
		{name: "a version before the release", limit: []string{"c1"}, release: "v0.3.0", versions: versions{"0.3.0", "0.3.0-rc.2", "0.3.0"},
			err: []string{"s2 (v0.3.0-rc.2)"}},
		{name: "the older server is in the run", limit: []string{"c1", "s2"}, release: "v0.3.0", versions: versions{"0.3.0", "0.2.0", "0.3.0"}},
		{name: "the older server does not run", limit: []string{"c1"}, release: "v0.3.0", versions: versions{"0.3.0", "0.2.0", "0.3.0"},
			set: func(_ *testing.T, c *readCluster) { stopAgent(c.hosts["10.0.0.2"]) }},
		{name: "no client in the run", limit: []string{"s1", "s3"}, release: "v0.3.0", versions: versions{"0.2.0", "0.2.0", "0.2.0"}},
		{name: "a server does not say its version", limit: []string{"c1"}, release: "v0.2.0", versions: versions{"0.2.0", "", "0.2.0"},
			err: []string{"s2", "--yes"}},
		{name: "accepted", limit: []string{"c1"}, release: "v0.2.0", versions: versions{"0.2.0", "", "0.2.0"}, accept: true, warning: "s2"},
		{name: "no token", limit: []string{"c1"}, release: "v0.2.0", versions: versions{"0.2.0", "0.2.0", "0.2.0"},
			set: func(t *testing.T, c *readCluster) {
				if err := os.Remove(filepath.Join(c.plan.BaseDir(), config.StateDirName, "management-token-eu")); err != nil {
					t.Fatal(err)
				}
			}, err: []string{"management token", "--yes"}},
		{name: "a release from a path", limit: []string{"c1"}, versions: versions{"0.2.0", "0.2.0", "0.2.0"},
			err: []string{"release.source local-path has no version to compare", "--yes"}},
		{name: "a release from a package", limit: []string{"c1"}, release: "v0.2.0", versions: versions{"0.2.0", "0.2.0", "0.2.0"},
			set: func(_ *testing.T, c *readCluster) { c.plan.Release.Source = config.ReleaseHostPackage },
			err: []string{"release.source host-package has no version to compare", "--yes"}},
		{name: "a release from a path, accepted", limit: []string{"c1"}, versions: versions{"0.2.0", "0.2.0", "0.2.0"}, accept: true,
			warning: "release.source local-path has no version to compare"},
		{name: "a release from a path for each server and a client", limit: []string{"c1", "role=master"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := appliedThreeServers(t, threeServersPlan)
			for i, version := range tt.versions {
				if version != "" {
					runVersion(c.hosts[fmt.Sprintf("10.0.0.%d", i+1)], version)
				}
			}
			if tt.release != "" {
				c.downloads(t)
				c.plan.Release.Version = tt.release
			}
			if tt.set != nil {
				tt.set(t, c)
			}
			c.hosts[c1].remove(agentConfig)
			run := c.limitedApply(t, func(r *Runner) { r.AcceptRelease = tt.accept }, tt.limit...)
			if len(tt.err) == 0 {
				if run.err != nil {
					t.Fatalf("%v\n%s", run.err, run.out)
				}
				warned := strings.Contains(run.out, "newer Norca than the servers run")
				if warned != (tt.warning != "") || !strings.Contains(run.out, tt.warning) {
					t.Errorf("printed\n%s\nwant the warning %q", run.out, tt.warning)
				}
				return
			}
			for _, want := range tt.err {
				if run.err == nil || !strings.Contains(run.err.Error(), want) {
					t.Errorf("err %v, want %q", run.err, want)
				}
			}
			for host, l := range run.logs {
				if got := l.changes(); len(got) > 0 {
					t.Errorf("%s was changed: %q", host, got)
				}
			}
		})
	}
}

// A server that does not run cannot be asked, and after its next start it is older than the
// client. The run says so with what the list has.
func TestApplyLimit_NewerThanStoppedServer(t *testing.T) {
	for _, tt := range []struct {
		name, limit, release, list string
		source                     string
		runs                       bool // s2 is not stopped
		silent                     bool // s3 stops to answer, so the checks run a second time
		want                       bool
	}{
		{name: "older in the list, and another server stops to answer", limit: "c1", release: "v0.3.0", list: "v0.2.0", silent: true, want: true},
		{name: "older in the list, but it runs with the new one", limit: "c1", release: "v0.3.0", list: "v0.2.0", runs: true},
		{name: "older in the list", limit: "c1", release: "v0.3.0", list: "v0.2.0", want: true},
		{name: "the same in the list", limit: "c1", release: "v0.3.0", list: "v0.3.0"},
		{name: "newer in the list", limit: "c1", release: "v0.2.0", list: "v0.3.0"},
		{name: "no client in the run", limit: "s1", release: "v0.3.0", list: "v0.2.0"},
		{name: "a release without a version", limit: "c1", release: "v0.3.0", list: "v0.2.0", source: config.ReleaseHostPackage},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := appliedThreeServers(t, threeServersPlan)
			c.downloads(t)
			c.plan.Release.Version = tt.release
			if tt.source != "" {
				c.plan.Release.Source = tt.source
			}
			c.changeList(t, func(nodes map[string]*state.InstalledNode) { nodes["s2"].Release = tt.list })
			for _, host := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
				runVersion(c.hosts[host], "0.3.0")
			}
			if !tt.runs {
				stopAgent(c.hosts["10.0.0.2"])
			}
			if tt.silent {
				c.diesAt(func(q string) bool { return strings.HasSuffix(q, "/ca.pem") }, "10.0.0.3")
			}
			const want = "the server s2 does not run, and by the list of installed nodes it has Norca v0.2.0, which is older than the v0.3.0 of the clients of this run"
			// A plan stops this check at the silent server, for which the apply needs --yes.
			_, notes, _ := c.limitedPreview(t, tt.limit)
			if got := slices.ContainsFunc(notes.Warnings, func(w string) bool { return strings.HasPrefix(w, want) }); got != (tt.want && !tt.silent) {
				t.Errorf("the plan warns %q", notes.Warnings)
			}
			if tt.source != "" { // the fake host has no such package
				return
			}
			run := c.limitedApply(t, nil, tt.limit)
			if run.err != nil {
				t.Fatalf("%v\n%s", run.err, run.out)
			}
			if got := strings.Count(run.out, "[WARN] "+want); got != map[bool]int{true: 1}[tt.want] {
				t.Errorf("printed %d times\n%s", got, run.out)
			}
		})
	}
}

// A run that gives another release to a part of the servers says so.
func TestApplyLimit_ServersOfTwoReleases(t *testing.T) {
	for _, tt := range []struct {
		name  string
		limit string
		list  func(nodes map[string]*state.InstalledNode)
		same  bool // the program of the servers stays
		want  string
	}{
		{"the first server", "s1", nil, false, "s1 gets another release than s2, s3 have"},
		{"the last server", "s1", func(nodes map[string]*state.InstalledNode) {
			nodes["s2"].Release, nodes["s3"].Release = "v0.3.0", "v0.3.0"
		}, false, ""},
		{"each server", "role=master", nil, false, ""},
		{"no other program", "s1", nil, true, ""},
		{"a client", "c1", nil, false, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := appliedThreeServers(t, threeServersPlan)
			if tt.list != nil {
				c.changeList(t, tt.list)
			}
			c.downloads(t)
			for _, host := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
				runVersion(c.hosts[host], "0.3.0")
			}
			if !tt.same {
				c.plan.Release.Version = "v0.3.0"
				for _, h := range c.hosts {
					h.files["/usr/local/bin/norca"] = []byte("the program of v0.2.0")
				}
			}
			run := c.limitedApply(t, nil, tt.limit)
			if run.err != nil {
				t.Fatalf("%v\n%s", run.err, run.out)
			}
			if got := strings.Contains(run.out, "another release than"); got != (tt.want != "") || !strings.Contains(run.out, tt.want) {
				t.Errorf("printed\n%s\nwant the warning %q", run.out, tt.want)
			}
		})
	}
}

// An apply replaced the programs of all servers and failed at the first restart. The run that
// repairs this server changes no program, and the others still run the older release.
func TestApplyLimit_ServersOfTwoReleasesAfterFailure(t *testing.T) {
	c, _ := appliedThreeServers(t, threeServersPlan)
	c.downloads(t)
	c.plan.Release.Version = "v0.3.0"
	for _, h := range c.hosts {
		h.files["/usr/local/bin/norca"] = []byte("the program of v0.2.0")
	}
	fails := true
	answerFirst(c.hosts["10.0.0.1"], func(cmd string) (string, error, bool) {
		return "", errors.New("exit status 1"), fails && strings.Contains(cmd, "systemctl restart norca |")
	})
	if run := c.limitedApply(t, nil); run.err == nil {
		t.Fatalf("the first apply did not fail\n%s", run.out)
	}
	fails = false
	const want = "s1 gets another release than s2, s3 have"
	_, notes, _ := c.limitedPreview(t, "s1")
	if !slices.ContainsFunc(notes.Warnings, func(w string) bool { return strings.HasPrefix(w, want) }) {
		t.Errorf("the plan warns %q", notes.Warnings)
	}
	run := c.limitedApply(t, nil, "s1")
	if run.err != nil || !strings.Contains(run.out, want) {
		t.Errorf("err %v, printed\n%s\nwant the warning %q", run.err, run.out, want)
	}
}

// A program without a version to compare is another release when it changed.
func TestApplyLimit_ServersWithoutVersion(t *testing.T) {
	for name, want := range map[string]bool{"another program": true, "the same program": false} {
		t.Run(name, func(t *testing.T) {
			c, _ := appliedThreeServers(t, threeServersPlan)
			if source := c.plan.Release.Source; source != config.ReleaseLocalPath {
				t.Fatalf("the plan has the source %q", source)
			}
			if want {
				c.hosts["10.0.0.1"].files["/usr/local/bin/norca"] = []byte("the program of before")
			}
			run := c.limitedApply(t, func(r *Runner) { r.ForceRestart = true }, "s1")
			if run.err != nil {
				t.Fatalf("%v\n%s", run.err, run.out)
			}
			if got := strings.Contains(run.out, "[WARN] s1 gets another release than s2, s3 may have: "); got != want {
				t.Errorf("the warning: %t, want %t\n%s", got, want, run.out)
			}
		})
	}
}

// What a server says about the release that it runs counts more than the list.
func TestApplyLimit_ReleaseThatServersTell(t *testing.T) {
	for _, tt := range []struct{ name, told, list, want string }{
		{"the list is older", "0.3.0", "v0.2.0", ""},
		{"the server is newer", "0.4.0", "v0.3.0", "s1 gets another release than s2, s3 have"},
		{"a build of the same release", "0.3.0+build7", "v0.3.0", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := appliedThreeServers(t, threeServersPlan)
			c.downloads(t)
			c.plan.Release.Version = "v0.3.0"
			c.changeList(t, func(nodes map[string]*state.InstalledNode) {
				nodes["s2"].Release, nodes["s3"].Release = tt.list, tt.list
			})
			for _, host := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
				runVersion(c.hosts[host], tt.told)
			}
			run := c.limitedApply(t, nil, "s1", "c1")
			if run.err != nil {
				t.Fatalf("%v\n%s", run.err, run.out)
			}
			if got := strings.Contains(run.out, "another release than"); got != (tt.want != "") || !strings.Contains(run.out, tt.want) {
				t.Errorf("printed\n%s\nwant the warning %q", run.out, tt.want)
			}
		})
	}
}

// leaveByName adds two entries for machines that are gone to the plan. An earlier apply has
// decommissioned the node of the second one.
func (c *readCluster) leaveByName(t *testing.T) {
	t.Helper()
	for _, name := range []string{"lost", "done"} {
		c.plan.Inventory.Decommission = append(c.plan.Inventory.Decommission, config.DecommissionNode{Hostname: name, Unreachable: true})
	}
	c.changeInstalled(t, func(inst *state.Installed) { inst.Removed = append(inst.Removed, state.RemovedNode{Name: "done"}) })
}

// A limited run ends after its nodes. What an apply does in the cluster is left for the next one
// without a limit, and so is a node that leaves.
func TestApplyLimit_NoLastStage(t *testing.T) {
	c, f := appliedThreeServers(t, threeServersPlan)
	c.plan.Namespaces = append(c.plan.Namespaces, config.NamespaceConfig{Name: "lab"})
	old := config.NodeConfig{Host: "10.0.0.9", Hostname: "old"}
	c.plan.Inventory.Decommission = append(c.plan.Inventory.Decommission, config.DecommissionNode{NodeConfig: old, Role: config.RoleClient})
	c.changeList(t, func(nodes map[string]*state.InstalledNode) {
		nodes["old"] = &state.InstalledNode{Role: config.RoleClient, Node: old}
	})
	c.leaveByName(t)
	f.applies, f.calls = false, nil // a request that writes fails the test

	run := c.limitedApply(t, nil, "c1", "s2")
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	for _, call := range f.calls {
		if call != "GET /v1/agent/self" {
			t.Errorf("s1 was asked %s", call)
		}
	}
	if run.logs["10.0.0.9"] != nil {
		t.Error("the node that leaves was connected")
	}
	for _, want := range []string{
		"Left out: s1, s3, c2",
		"Still to do: the decommission of old, lost (if the cluster still has it)\n",
		"apply without --limit",
		"norca-deployer plan",
		"[SUCCESS]",
	} {
		if !strings.Contains(run.out, want) {
			t.Errorf("the run does not print %q:\n%s", want, run.out)
		}
	}
	if strings.Contains(run.out, "node scaling") {
		t.Errorf("the plan has no node scaling:\n%s", run.out)
	}
}

// The restart that a failed full run left open is due in a limited run too, although the files
// of the node are right.
func TestApplyLimit_RestartLeftOpen(t *testing.T) {
	c, f := appliedThreeServers(t, threeServersPlan)
	f.applies = true
	c.plan.Metadata.Datacenter = "dc9"
	c.plan.Upgrade.HealthTimeout = 0
	var fails atomic.Bool
	fails.Store(true)
	answerFirst(c.hosts["10.0.0.4"], func(cmd string) (string, error, bool) {
		return "", errors.New("exit status 1"), fails.Load() && strings.Contains(cmd, "systemctl restart norca")
	})
	if run := c.limitedApply(t, nil); run.err == nil {
		t.Fatal("the full run did not fail")
	}
	fails.Store(false)
	run := c.limitedApply(t, nil, "c1")
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	if n := run.logs["10.0.0.4"].restarts(); n != 1 || !strings.Contains(run.out, "restart pending") {
		t.Errorf("%d restarts of c1\n%s", n, run.out)
	}
}

// --force-restart is about the selected nodes only, and so is all that comes after a restart.
func TestApplyLimit_ForceRestart(t *testing.T) {
	c, _ := appliedThreeServers(t, threeServersPlan+"scripts: [{name: after, phase: post_install, interpreter: sh, inline: 'true'}]\n")
	updated := func() map[string]time.Time {
		res := map[string]time.Time{}
		c.changeList(t, func(nodes map[string]*state.InstalledNode) {
			for key, e := range nodes {
				res[key] = e.UpdatedAt
			}
		})
		return res
	}
	before := updated()
	run := c.limitedApply(t, func(r *Runner) { r.ForceRestart = true }, "s2", "c1")
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	for _, host := range []string{"10.0.0.1", "10.0.0.3"} {
		for line := range strings.Lines(run.out) {
			if strings.Contains(line, "["+host+"]") && !strings.Contains(line, "Connecting") && !strings.Contains(line, "Host: ") {
				t.Errorf("printed for %s: %s", host, line)
			}
		}
	}
	for key, now := range updated() {
		if now.Equal(before[key]) == slices.Contains([]string{"s2", "c1"}, key) {
			t.Errorf("the entry of %s is from %v, was from %v", key, now, before[key])
		}
	}
	for host, want := range map[string]int{"10.0.0.1": 0, "10.0.0.2": 1, "10.0.0.3": 0, "10.0.0.4": 1, "10.0.0.5": 0} {
		if n := run.logs[host].restarts(); n != want {
			t.Errorf("%s: %d restarts, want %d", host, n, want)
		}
	}
}

// An apply that finds the servers of an installed cluster stopped does not take them for a new
// one. The flag starts them, and the records of what was written to the cluster stay.
func TestApply_InstalledServersAllStopped(t *testing.T) {
	c, f := appliedThreeServers(t, threeServersPlan)
	f.applies = true
	servers := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}
	for _, host := range servers {
		stopAgent(c.hosts[host])
	}
	records := func() (kept, aside []string) {
		kept, _ = filepath.Glob(filepath.Join(c.plan.BaseDir(), config.StateDirName, "namespaces"))
		aside, _ = filepath.Glob(filepath.Join(c.plan.BaseDir(), config.StateDirName, "*.before-*"))
		return kept, aside
	}
	if kept, _ := records(); len(kept) != 1 {
		t.Fatal("the first apply wrote no records")
	}

	run := c.limitedApply(t, nil)
	for _, want := range []string{"no server of the plan runs", "s1, s2, s3 (nothing was changed)", "--start-stopped-cluster", "it starts the servers and keeps the records of the cluster", "nodes-eu.json"} {
		if run.err == nil || !strings.Contains(run.err.Error(), want) {
			t.Fatalf("err %v, want %q", run.err, want)
		}
	}
	for host, l := range run.logs {
		if got := l.changes(); len(got) > 0 { // also no service that starts with the machine
			t.Errorf("%s was changed: %q", host, got)
		}
	}

	run = c.limitedApply(t, func(r *Runner) { r.StartStoppedCluster = true })
	if run.err != nil {
		t.Fatalf("%v\n%s", run.err, run.out)
	}
	for _, host := range servers {
		if n := run.logs[host].restarts(); n != 1 {
			t.Errorf("%s: %d restarts", host, n)
		}
	}
	if kept, aside := records(); len(kept) != 1 || len(aside) > 0 {
		t.Errorf("records kept %q, set aside %q", kept, aside)
	}
	if strings.Contains(run.out, "New cluster") {
		t.Errorf("printed\n%s", run.out)
	}
}

// The servers stop between the check and the start: the apply starts none of them then either.
func TestApply_ServersStopDuringTheRun(t *testing.T) {
	r, masters, _, cluster := testRunner(t, 3, 0)
	r.installed = &state.Installed{Nodes: map[string]*state.InstalledNode{"10.0.0.1": {State: state.StateInstalled}}}
	r.store = state.New(r.plan, nil)
	err := r.restartMasters(t.Context(), masters)
	if err == nil || !strings.Contains(err.Error(), "no server of the plan runs, and an earlier apply installed 10.0.0.1 (no agent was started)") || len(cluster.events) > 0 {
		t.Errorf("err %v, events %q", err, cluster.events)
	}
}

// A server that does not answer is not one that stopped.
func TestApply_ServerHangs(t *testing.T) {
	c, _ := appliedThreeServers(t, threeServersPlan)
	c.wrap = func(host string, conn connector.Connector) connector.Connector {
		return &dyingConn{Connector: conn, at: func(q string) bool { return strings.HasPrefix(q, "systemctl is-active") }}
	}
	run := c.limitedApply(t, nil)
	if run.err == nil || !strings.Contains(run.err.Error(), "cannot tell whether the server s1 runs (nothing was changed)") {
		t.Errorf("err %v", run.err)
	}
}

// The first apply that stopped before a server was healthy is no cluster that stopped: the next
// one starts it as before. The flag changes nothing for a new cluster.
func TestApply_ServersNeverInstalled(t *testing.T) {
	for _, flag := range []bool{false, true} {
		r, masters, _, _ := testRunner(t, 3, 0)
		r.StartStoppedCluster = flag
		r.installed = &state.Installed{Nodes: map[string]*state.InstalledNode{
			"10.0.0.1": {State: state.StateInstalling}, "10.0.1.1": {State: state.StateInstalled}}}
		out := captureStdout(t, func() {
			if err := r.restartMasters(t.Context(), masters); err != nil {
				t.Error(err)
			}
		})
		if !strings.Contains(out, "New cluster: starting all 3 servers") {
			t.Errorf("flag %t: printed\n%s", flag, out)
		}
	}
}

func TestNewerRelease(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want bool
	}{
		{"v0.3.0", "0.2.9", true}, {"v0.2.9", "0.3.0", false}, {"v0.3.0", "0.3.0", false}, {"v0.10.0", "0.9.0", true},
		{"v1.0.0", "0.9.9", true}, {"v0.3.1", "v0.3.0", true},
		{"v0.3.0", "0.3.0-rc.1", true}, {"v0.3.0-rc.1", "0.3.0", false}, {"v0.3.0-rc.10", "0.3.0-rc.9", true},
		{"v0.3.0-rc.1", "0.3.0-beta.2", true}, {"v0.3.0-rc", "0.3.0-1", true}, {"v0.3.0-1", "0.3.0-rc", false},
		{"v0.3.0-rc.1.1", "0.3.0-rc.1", true}, {"v0.3.0-rc.1", "0.3.0-rc.1.1", false}, {"v0.3.0+a", "0.3.0+b", false},
	} {
		if got, ok := newerRelease(tt.a, tt.b); !ok || got != tt.want {
			t.Errorf("newerRelease(%s, %s) = %t, %t, want %t", tt.a, tt.b, got, ok, tt.want)
		}
	}
	for _, bad := range []string{"", "dev", "v1.2", "1.2.x", "1.2.3.4"} {
		if _, ok := newerRelease("v0.3.0", bad); ok {
			t.Errorf("%q is a version", bad)
		}
	}
}

// A server that answers no more when it is asked whether its agent runs is not one that stopped.
func TestApplyLimit_ServerHangs(t *testing.T) {
	c, _ := appliedThreeServers(t, threeServersPlan)
	answerFirst(c.hosts["10.0.0.2"], func(cmd string) (string, error, bool) {
		broken := strings.HasPrefix(cmd, "systemctl is-active") || strings.Contains(cmd, "norca yes")
		return "", errors.New("the connection broke"), broken
	})
	run := c.limitedApply(t, nil, "s2")
	if run.err == nil || !strings.Contains(run.err.Error(), "cannot tell whether the server s2 runs (nothing was changed)") {
		t.Errorf("err %v", run.err)
	}
}

// Without the key of the CA a node keeps its certificate until it is due. The certificate of a
// node that the run does not change stops no limited run.
func TestApplyLimit_CAKeyMissing(t *testing.T) {
	c, _ := appliedThreeServers(t, threeServersPlan)
	if err := os.Remove(caKeyFile(c.plan)); err != nil {
		t.Fatal(err)
	}
	c.hosts["10.0.0.2"].remove("/etc/norca.d/tls/server.pem") // due
	if run := c.limitedApply(t, nil, "c1"); run.err != nil {
		t.Errorf("a run about another node: %v", run.err)
	}
	if run := c.limitedApply(t, nil, "s2"); !errors.Is(run.err, errNoCAKey) {
		t.Errorf("a run about the node: %v", run.err)
	}
}

// Nothing is downloaded for a node that gets nothing.
func TestApplyLimit_Artifacts(t *testing.T) {
	c, _ := appliedThreeServers(t, threeServersPlan)
	c.downloads(t) // has a program for amd64 only
	r := c.runner()
	r.Selection = selected(t, c.plan, "s1")
	store, err := state.Open(c.plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.store = store
	if err := r.loadLocal(); err != nil {
		t.Fatal(err)
	}
	masters := r.targets(c.plan.Inventory.Masters, true)
	c.plan.Inventory.Masters[1].Arch = "arm64"
	if err := r.resolveArtifacts(masters); err != nil {
		t.Error(err)
	}
	masters[1].leftOut = false
	if err := r.resolveArtifacts(masters); err == nil {
		t.Error("there is no program for arm64")
	}
}

// A limited run logs in to no bastion that only other nodes need.
func TestApplyLimit_Bastions(t *testing.T) {
	bastion := sshtest.Start(t, sshtest.Options{Password: "right"})
	const behind = ", connection: {bastion: us-east, ssh_user: root, ssh_password: x}}"
	src := bastionPlan(bastion, ", ssh_user: jump, ssh_password: right", "{host: 127.0.0.1, hostname: s1}") +
		"  clients:\n    - {host: 10.1.0.21, hostname: c1" + behind + "\n    - {host: 10.1.0.22, hostname: c2}\n" +
		"  decommission:\n    - {hostname: w1, host: 10.1.0.23, role: client" + behind + "\n"
	for _, tt := range []struct {
		limit  string
		logins int32
	}{{"c1", 1}, {"c2", 0}, {"s1", 0}} {
		r := bastionRunner(t, nil, src)
		r.Selection = selected(t, r.plan, tt.limit)
		if err := r.loadInventory(); err != nil {
			t.Fatal(err)
		}
		before := bastion.Logins.Load()
		r.openBastions(t.Context())
		if got := bastion.Logins.Load() - before; got != tt.logins {
			t.Errorf("%s: %d logins, want %d", tt.limit, got, tt.logins)
		}
	}
}

// The end of a limited run names what is left to do, and stays short in a large cluster.
func TestApplyLimit_End(t *testing.T) {
	plan := loadPlan(t, twoClientsPlan)
	for i := range 40 {
		plan.Inventory.Clients = append(plan.Inventory.Clients, config.NodeConfig{Host: fmt.Sprintf("10.0.3.%d", i+1), Hostname: fmt.Sprintf("w%d", i+1)})
	}
	plan.NodeScaling = &config.NodeScalingConfig{Enabled: true}
	r := NewRunner(plan, nil)
	r.Selection = selected(t, plan, "c1", "c2", "role=master")
	all := slices.Concat(r.targets(plan.Inventory.Masters, true), takingPart(r.targets(plan.Inventory.Clients, false)))
	for _, tg := range all {
		tg.settled = config.NodeKey(tg.node) != "c2"
	}
	out := captureStdout(t, func() { r.endLimited(all, othersNews{added: []string{"c1", "c2"}}) })
	for _, want := range []string{"Left out: w1, w2, ", "w20 and 20 more\n", "do not know c1 yet", "node scaling start with the release of the last apply without --limit"} {
		if !strings.Contains(out, want) {
			t.Errorf("the end does not say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "w21") || strings.Contains(out, "decommission of") {
		t.Errorf("printed\n%s", out)
	}
}

// An interrupt during the last restart: a limited run has no phase after it that could be left
// out by that, and it still says what is left.
func TestApplyLimit_Interrupted(t *testing.T) {
	const post = "post-cluster"
	for _, tt := range []struct {
		name  string
		limit []string
		at    string // the host at whose restart the interrupt comes
		fails bool   // and which does not start
		want  []string
		not   []string
	}{
		{name: "the only client", limit: []string{"c1"}, at: "10.0.0.4", want: []string{"interrupted, but all selected nodes are deployed: c1"}, not: []string{post, "failed"}},
		{name: "the only server", limit: []string{"s1"}, at: "10.0.0.1", want: []string{"interrupted, but all selected nodes are deployed: s1"}, not: []string{post, "failed"}},
		{name: "another client is left", limit: []string{"role=client"}, at: "10.0.0.4",
			want: []string{"client node provisioning failed: interrupted before the next batch of clients"}, not: []string{post, "are deployed"}},
		{name: "a client that fails", limit: []string{"c1"}, at: "10.0.0.4", fails: true,
			want: []string{"client node provisioning failed: ", "exit status 1", "interrupted"}, not: []string{post, "are deployed"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := appliedThreeServers(t, threeServersPlan)
			c.plan.Upgrade.MaxParallelClients = 1
			for _, h := range c.hosts {
				h.remove(agentConfig)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			answerFirst(c.hosts[tt.at], func(cmd string) (string, error, bool) {
				if !strings.Contains(cmd, "systemctl restart norca |") {
					return "", nil, false
				}
				cancel()
				return "", errors.New("exit status 1"), tt.fails
			})
			run := c.limitedApplyUntil(ctx, t, nil, tt.limit...)
			if !errors.Is(run.err, context.Canceled) {
				t.Fatalf("err %v\n%s", run.err, run.out)
			}
			for _, want := range tt.want {
				if !strings.Contains(run.err.Error(), want) {
					t.Errorf("err %v, want %q", run.err, want)
				}
			}
			for _, not := range tt.not {
				if strings.Contains(run.err.Error(), not) {
					t.Errorf("err %v has %q", run.err, not)
				}
			}
			if n := strings.Count(run.err.Error(), "interrupted"); n != 1 {
				t.Errorf("err %v says %d times that it was interrupted", run.err, n)
			}
			if !strings.Contains(run.out, "Left out: ") || strings.Contains(run.out, "[SUCCESS]") {
				t.Errorf("printed\n%s", run.out)
			}
		})
	}
}

// Whatever the code would do with a node that the run is not about, its connection changes
// nothing. That of a selected node does.
func TestApplyLimit_ConnectionOnlyReads(t *testing.T) {
	c, _ := appliedThreeServers(t, threeServersPlan)
	r := c.runner()
	r.Selection = selected(t, c.plan, "s1")
	defer r.closeLeftOut()
	for i, want := range []bool{true, false, false} {
		node := &c.plan.Inventory.Masters[i]
		conn, err := r.openConn(node)
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.CopyFile(strings.NewReader("x"), "/etc/new", 0o600); err != nil {
			t.Fatal(err)
		}
		if _, there := c.hosts[node.Host].file("/etc/new"); there != want {
			t.Errorf("%s: written %t, want %t", node.Hostname, there, want)
		}
	}
}
