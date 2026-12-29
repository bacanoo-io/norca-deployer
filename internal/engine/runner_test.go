// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/artifacts"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

// fakeCluster answers the commands of the rolling restart for several nodes
// and records them in one global order.
type fakeCluster struct {
	mu        sync.Mutex
	events    []string
	unhealthy map[string]bool
	peers     int
	// onHealth runs when a node answers the health check (a test interrupts there).
	onHealth func(host string)
	// onRestart runs (under the lock) when a node is restarted.
	onRestart func(host string)
	// stops are the signals the units of the nodes stopped the agents
	// with, "<host> <signal>": SIGTERM when the restart set the flag of a
	// restart without a drain first, as the ExecStop of the unit does.
	stops []string
}

func (c *fakeCluster) conn(host string) *connector.FakeConnector {
	f := connector.NewFakeConnector()
	f.Handler = func(cmd string) (string, error, bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		switch {
		case strings.Contains(cmd, "systemctl restart norca"):
			c.events = append(c.events, "restart "+host)
			sig := "SIGINT"
			if flag := strings.Index(cmd, ": >"+service.NoDrainFlag+" && "); flag >= 0 && flag < strings.Index(cmd, "systemctl restart norca") {
				sig = "SIGTERM"
			}
			c.stops = append(c.stops, host+" "+sig)
			if c.onRestart != nil {
				c.onRestart(host)
			}
			return "", nil, true
		case strings.Contains(cmd, "/v1/agent/health"):
			c.events = append(c.events, "health "+host)
			if c.onHealth != nil && !c.unhealthy[host] {
				c.onHealth(host)
			}
			if c.unhealthy[host] {
				return "< HTTP/1.1 500 Internal Server Error\n{\"server\":{\"ok\":false,\"message\":\"down\"}}", nil, true
			}
			return "< HTTP/1.1 200 OK\n{\"server\":{\"ok\":true},\"client\":{\"ok\":true}}", nil, true
		case strings.Contains(cmd, "/v1/status/leader"):
			return "< HTTP/1.1 200 OK\n\"10.0.0.1:4647\"", nil, true
		case strings.Contains(cmd, "/v1/status/peers"):
			var peers []string
			for i := range c.peers {
				peers = append(peers, fmt.Sprintf("\"10.0.0.%d:4647\"", i+1))
			}
			return "< HTTP/1.1 200 OK\n[" + strings.Join(peers, ",") + "]", nil, true
		case strings.Contains(cmd, "/v1/operator/raft/configuration"): // all peers vote
			var servers []string
			for i := range c.peers {
				servers = append(servers, fmt.Sprintf(`{"Node":"machine-%d.global","Address":"10.0.0.%d:4647","Voter":true}`, i+1, i+1))
			}
			return "< HTTP/1.1 200 OK\n{\"Servers\":[" + strings.Join(servers, ",") + "]}", nil, true
		}
		return "", nil, true
	}
	return f
}

func testRunner(t *testing.T, masters, clients int) (*Runner, []*target, []*target, *fakeCluster) {
	t.Helper()
	old := healthPollInterval
	healthPollInterval = time.Millisecond
	t.Cleanup(func() { healthPollInterval = old })

	plan := &config.DeploymentPlan{}
	for i := range masters {
		plan.Inventory.Masters = append(plan.Inventory.Masters, config.NodeConfig{Host: fmt.Sprintf("10.0.0.%d", i+1)})
	}
	for i := range clients {
		plan.Inventory.Clients = append(plan.Inventory.Clients, config.NodeConfig{Host: fmt.Sprintf("10.0.1.%d", i+1)})
	}
	plan.SetDefaults()
	plan.Upgrade.HealthTimeout = 1

	r := NewRunner(plan, nil)
	r.store = &state.Store{Dir: t.TempDir()}
	cluster := &fakeCluster{unhealthy: map[string]bool{}, peers: masters}
	mk := func(nodes []config.NodeConfig, isMaster bool) []*target {
		var ts []*target
		for i := range nodes {
			n := &nodes[i]
			ts = append(ts, &target{node: n, isMaster: isMaster, paths: storage.ResolveNodePaths(n, plan), conn: cluster.conn(n.Host)})
		}
		return ts
	}
	return r, mk(plan.Inventory.Masters, true), mk(plan.Inventory.Clients, false), cluster
}

// The local state of a running cluster is lost (certs/ and .norca-deployer/
// deleted) and apply runs again: it would make a new CA and gossip key, find
// the agents running and restart them into a cluster that does not trust
// them. It stops after the probe of the nodes instead: nothing is written to
// a node, and the new CA and gossip key are not kept.
func TestApplyRefusesANewCAForNodesOfAnotherCA(t *testing.T) {
	plan := loadPlan(t, spiffePlan)
	plan.Security.GossipEncryptionKey = config.GossipAutoGenerate
	clusterCA, err := pki.NewCA("prod", 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	hosts := map[string]*equivHost{}
	for _, n := range append(append([]config.NodeConfig{}, plan.Inventory.Masters...), plan.Inventory.Clients...) {
		hosts[n.Host] = &equivHost{
			files: map[string][]byte{"/etc/norca.d/tls/ca.pem": clusterCA.CertPEM},
			modes: map[string]os.FileMode{}, probe: debianProbe,
		}
	}
	r := NewRunner(plan, nil)
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) { return hosts[n.Host], nil }

	err = r.Apply(t.Context())
	if err == nil || !strings.Contains(err.Error(), "set up with another CA") {
		t.Fatalf("apply = %v, want the refusal", err)
	}
	for host, h := range hosts {
		if len(h.cmds) != 1 {
			t.Errorf("%s: commands after the probe: %q", host, h.cmds[1:])
		}
		for _, e := range h.events {
			if strings.HasPrefix(e, "> ") {
				t.Errorf("%s: changed: %s", host, e)
			}
		}
	}
	for _, f := range []string{filepath.Join("certs", "norca-ca.pem"), filepath.Join("certs", "norca-ca-key.pem"), filepath.Join(".norca-deployer", "gossip.key")} {
		if _, err := os.Stat(filepath.Join(plan.BaseDir(), f)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was written by the refused apply (stat: %v)", f, err)
		}
	}
}

// restartPendingPlan is a plan of one Debian server for the tests of the
// restart marker.
const restartPendingPlan = `
metadata: {name: prod, region: eu}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
`

// A node whose files changed but whose agent was not restarted (the restart
// failed, a later node failed, the apply was interrupted) is restarted by the
// next apply, although its files are now unchanged. A healthy restart clears
// that, and an unchanged node is left without a marker.
func TestRestartPendingSurvivesAFailedRestart(t *testing.T) {
	plan := loadPlan(t, restartPendingPlan)
	equivArtifacts(t, plan)
	r := NewRunner(plan, nil)
	r.artifacts = artifacts.NewResolver(plan, t.TempDir())
	h := &equivHost{files: map[string][]byte{}, modes: map[string]os.FileMode{}, probe: debianProbe}
	r.connect = func(*config.NodeConfig) (connector.Connector, error) { return h, nil }
	prepare := func(fresh bool) *target {
		t.Helper()
		h.fresh = fresh
		tg := r.targets(plan.Inventory.Masters, true)[0]
		if err := r.prepareNode(tg); err != nil {
			t.Fatal(err)
		}
		return tg
	}

	// The first apply writes the binary and norca.hcl; its restart fails.
	first := prepare(true)
	if !first.changed {
		t.Fatal("the first apply changed nothing")
	}
	if ok, _ := h.FileExists(restartMarker(first)); !ok {
		t.Fatal("no restart marker after a change")
	}

	// The next apply finds the same files: the restart is still due.
	second := prepare(false)
	if !r.needsRestart(second) || !second.changed {
		t.Fatal("the restart that did not happen is lost: the second apply would not restart the node")
	}

	// A healthy restart clears it; then nothing is due any more.
	r.restartDone(second)
	third := prepare(false)
	if third.changed {
		t.Fatal("the node is restarted again after a healthy restart")
	}
	if ok, _ := h.FileExists(restartMarker(third)); ok {
		t.Fatal("an unchanged node keeps a restart marker")
	}
}

// The restart marker of a Windows node is in a directory whose files are
// tested, so it belongs to no single login. The rights stay: the directory was
// not tested here.
func TestRestartMarkerOwnerOnWindows(t *testing.T) {
	r, masters, _, _ := testRunner(t, 1, 0)
	for _, platform := range []string{"linux", "windows"} {
		conn := connector.NewFakeConnector()
		tg := masters[0]
		tg.node.Platform, tg.conn, tg.markerWritten = platform, conn, false
		if err := r.markRestartPending(tg); err != nil {
			t.Fatal(err)
		}
		if conn.Files[restartMarker(tg)] == nil {
			t.Errorf("%s: no marker", platform)
		}
		windows := platform == "windows"
		if got := len(conn.Commands) == 1 && strings.HasSuffix(conn.Commands[0], "\nset_owner "+connector.PSQuote(restartMarker(tg))); got != windows {
			t.Errorf("%s: commands %q", platform, conn.Commands)
		}
	}
}

// The rolling restart clears the marker of a server only after it is healthy.
func TestHealthyRestartClearsTheMarker(t *testing.T) {
	r, masters, _, cluster := testRunner(t, 2, 0)
	for _, m := range masters {
		m.wasRunning, m.changed = true, true
	}
	cluster.onRestart = func(host string) {
		if host == "10.0.0.2" {
			cluster.unhealthy[host] = true
		}
	}

	if err := r.restartMasters(t.Context(), masters); err == nil {
		t.Fatal("expected the unhealthy server to stop the rollout")
	}
	clear := "rm -f " + connector.ShellQuote(restartMarker(masters[0]))
	first, second := masters[0].conn.(*connector.FakeConnector), masters[1].conn.(*connector.FakeConnector)
	if got := first.CommandsWithPrefix(clear); len(got) != 1 {
		t.Errorf("the healthy server's marker was not cleared: %q", first.Commands)
	}
	if got := second.CommandsWithPrefix(clear); len(got) != 0 {
		t.Errorf("the unhealthy server's marker was cleared: %q", second.Commands)
	}
}

func TestRollingRestartOneServerAtATime(t *testing.T) {
	r, masters, _, cluster := testRunner(t, 3, 0)
	for _, m := range masters {
		m.wasRunning = true
	}
	masters[0].changed = true
	masters[2].changed = true

	if err := r.restartMasters(t.Context(), masters); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(cluster.events, ", ")
	// Before each restart the other servers are checked.
	want := "health 10.0.0.2, health 10.0.0.3, restart 10.0.0.1, health 10.0.0.1, " +
		"health 10.0.0.1, health 10.0.0.2, restart 10.0.0.3, health 10.0.0.3"
	if got != want {
		t.Fatalf("events:\n got  %s\n want %s", got, want)
	}
}

// A server added to a running cluster is started first: it joins through its
// retry_join list and becomes a Raft peer, and then the running servers,
// whose join list changed, restart one at a time and find all peers. One
// apply is enough.
func TestAddedServerStartsBeforeTheRollingRestart(t *testing.T) {
	r, masters, _, cluster := testRunner(t, 4, 0)
	cluster.peers = 3 // the fourth server is not running yet
	for _, m := range masters {
		m.changed = true // the join list and bootstrap_expect changed
	}
	for _, m := range masters[:3] {
		m.wasRunning = true
	}
	cluster.onRestart = func(host string) {
		if host == "10.0.0.4" {
			cluster.peers = 4
		}
	}

	if err := r.restartMasters(t.Context(), masters); err != nil {
		t.Fatal(err)
	}
	var restarts []string
	for _, e := range cluster.events {
		if strings.HasPrefix(e, "restart ") {
			restarts = append(restarts, e)
		}
	}
	want := "restart 10.0.0.4, restart 10.0.0.1, restart 10.0.0.2, restart 10.0.0.3"
	if got := strings.Join(restarts, ", "); got != want {
		t.Fatalf("restarts:\n got  %s\n want %s", got, want)
	}
}

func TestBootstrapStartsAllServersFirst(t *testing.T) {
	r, masters, _, cluster := testRunner(t, 3, 0)
	if err := r.restartMasters(t.Context(), masters); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(cluster.events[:3], ", ")
	if got != "restart 10.0.0.1, restart 10.0.0.2, restart 10.0.0.3" {
		t.Fatalf("a new cluster must start all servers before waiting: %v", cluster.events)
	}
}

// All servers replaced in one apply: the new servers of the plan, none
// running, would start a second, empty cluster, and the decommission would
// then uninstall the servers of the running one ("not a Raft peer" of the new
// cluster). The start is refused, with the way to replace servers (review of
// fix/review-2026-12-01, item A2). Old servers that are gone for good
// (unreachable: true) leave nothing to lose, so a new cluster may start.
func TestNewClusterIsRefusedWhileServersAreDecommissioned(t *testing.T) {
	for _, unreachable := range []bool{false, true} {
		t.Run(fmt.Sprintf("unreachable %t", unreachable), func(t *testing.T) {
			r, masters, _, cluster := testRunner(t, 3, 0)
			for _, name := range []string{"o1", "o2"} {
				r.decom = append(r.decom, &config.DecommissionNode{
					Host: "10.0.9." + name[1:], Hostname: name, Role: config.RoleMaster, Unreachable: unreachable})
			}
			r.decom = append(r.decom, &config.DecommissionNode{Hostname: "w1", Role: config.RoleClient})

			err := r.restartMasters(t.Context(), masters)
			if unreachable {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "o1, o2") || !strings.Contains(err.Error(), "add the new servers") {
				t.Fatalf("err = %v, want the replacement refused with the way to do it", err)
			}
			if len(cluster.events) != 0 {
				t.Fatalf("servers were started: %v", cluster.events)
			}
		})
	}
}

// An apply that starts the servers of a cluster from none running sets the
// digests of what was written to an earlier cluster aside before it starts
// them: an apply that then stops before the post-cluster phase leaves the
// next one, which finds the servers running, nothing of the earlier cluster
// to skip writes by (review of fix/review-2026-12-01, item A1, scenario A).
// A running cluster keeps them.
func TestNewClusterStartSetsAsideTheRecords(t *testing.T) {
	for _, running := range []bool{false, true} {
		t.Run(fmt.Sprintf("running %t", running), func(t *testing.T) {
			r, masters, _, cluster := testRunner(t, 3, 0)
			records := r.store.Path("namespaces")
			if err := os.MkdirAll(records, 0o700); err != nil {
				t.Fatal(err)
			}
			masters[0].wasRunning = running
			masters[1].changed = true
			// A server does not come up healthy: the apply stops before
			// the post-cluster phase.
			cluster.unhealthy["10.0.0.2"] = true

			if err := r.restartMasters(t.Context(), masters); err == nil {
				t.Fatal("the unhealthy server was not reported")
			}
			aside, _ := filepath.Glob(records + ".before-*")
			if _, err := os.Stat(records); running != (err == nil) || running == (len(aside) == 1) {
				t.Fatalf("records kept: %v, set aside: %v", err == nil, aside)
			}
		})
	}
}

// A server is stopped only while every other server of the plan is healthy
// and sees a leader: with the agent of s3 down, restarting s1 would leave
// s2 alone, without a quorum.
func TestRollingRestartChecksTheOtherServersFirst(t *testing.T) {
	r, masters, _, cluster := testRunner(t, 3, 0)
	for _, m := range masters {
		m.wasRunning, m.changed = true, true
	}
	cluster.unhealthy["10.0.0.3"] = true

	err := r.restartMasters(t.Context(), masters)
	if err == nil || !strings.Contains(err.Error(), "10.0.0.3") || !strings.Contains(err.Error(), "quorum") {
		t.Fatalf("err = %v, want a refusal that names 10.0.0.3", err)
	}
	for _, e := range cluster.events {
		if strings.HasPrefix(e, "restart ") {
			t.Fatalf("a server was restarted while another one is down: %v", cluster.events)
		}
	}
}

func TestRollingRestartStopsOnUnhealthyServer(t *testing.T) {
	r, masters, _, cluster := testRunner(t, 3, 0)
	for _, m := range masters {
		m.wasRunning = true
		m.changed = true
	}
	cluster.unhealthy["10.0.0.1"] = true

	err := r.restartMasters(t.Context(), masters)
	if err == nil || !strings.Contains(err.Error(), "rolling restart stopped") {
		t.Fatalf("expected the rollout to stop, got %v", err)
	}
	for _, e := range cluster.events {
		if e == "restart 10.0.0.2" {
			t.Fatalf("restarted the next server after an unhealthy one: %v", cluster.events)
		}
	}
}

func TestServerWaitsForAllPeers(t *testing.T) {
	r, masters, _, cluster := testRunner(t, 3, 0)
	for _, m := range masters {
		m.wasRunning = true
	}
	masters[0].changed = true
	cluster.onRestart = func(string) { cluster.peers = 2 } // one server missing

	if err := r.restartMasters(t.Context(), masters); err == nil || !strings.Contains(err.Error(), "2 of 3 raft peers") {
		t.Fatalf("expected a peer count error, got %v", err)
	}
}

func TestClientBatches(t *testing.T) {
	r, _, clients, cluster := testRunner(t, 1, 4)
	r.plan.Upgrade.MaxParallelClients = 2
	for _, c := range clients {
		c.wasRunning = true
		c.changed = true
	}
	clients[3].changed = false

	if err := r.restartClients(t.Context(), clients); err != nil {
		t.Fatal(err)
	}
	restarts := 0
	for _, e := range cluster.events {
		if strings.HasPrefix(e, "restart") {
			restarts++
		}
	}
	if restarts != 3 {
		t.Fatalf("restarts = %d, want 3 (unchanged client kept running): %v", restarts, cluster.events)
	}
}

// The rolling restart of the servers and the clients sets the flag of a
// restart without a drain before each restart: the units stop the agents
// with SIGTERM, so a client with drain_on_shutdown is not drained by apply.
func TestRollingRestartDoesNotDrain(t *testing.T) {
	r, masters, clients, cluster := testRunner(t, 3, 2)
	for _, n := range append(append([]*target{}, masters...), clients...) {
		n.wasRunning = true
		n.changed = true
	}
	if err := r.restartMasters(t.Context(), masters); err != nil {
		t.Fatal(err)
	}
	if err := r.restartClients(t.Context(), clients); err != nil {
		t.Fatal(err)
	}
	if len(cluster.stops) != 5 {
		t.Fatalf("stops = %q, want one for each of the 5 nodes", cluster.stops)
	}
	for _, s := range cluster.stops {
		if !strings.HasSuffix(s, " SIGTERM") {
			t.Fatalf("a restart stopped the agent with another signal than SIGTERM (it drains): %q", cluster.stops)
		}
	}
}

func TestClientBatchStopsAfterFailure(t *testing.T) {
	r, _, clients, cluster := testRunner(t, 1, 4)
	r.plan.Upgrade.MaxParallelClients = 2
	for _, c := range clients {
		c.wasRunning = true
		c.changed = true
	}
	cluster.unhealthy["10.0.1.1"] = true

	if err := r.restartClients(t.Context(), clients); err == nil {
		t.Fatal("expected an error")
	}
	for _, e := range cluster.events {
		if e == "restart 10.0.1.3" || e == "restart 10.0.1.4" {
			t.Fatalf("second batch restarted after a failed batch: %v", cluster.events)
		}
	}
}

// A client of a later batch is not restarted when an earlier batch failed:
// it runs the old files, so the list does not record it as installed with
// the new release.
func TestClientsOfAStoppedRolloutAreNotRecorded(t *testing.T) {
	r, _, clients, cluster := testRunner(t, 1, 4)
	r.plan.Upgrade.MaxParallelClients = 2
	r.store = &state.Store{Dir: t.TempDir()}
	inst, err := r.store.LoadInstalled(r.plan.Metadata.Region)
	if err != nil {
		t.Fatal(err)
	}
	r.installed = inst
	for _, c := range clients {
		c.wasRunning, c.changed = true, true
	}
	cluster.unhealthy["10.0.1.1"] = true

	if err := r.restartClients(t.Context(), clients); err == nil {
		t.Fatal("expected an error")
	}
	if err := r.recordInstalled(clients, config.RoleClient); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"10.0.1.1", "10.0.1.3", "10.0.1.4"} {
		if _, e := inst.Lookup(host); e != nil && e.Installed() {
			t.Errorf("%s is recorded as installed although its agent was not restarted healthy", host)
		}
	}
	if _, e := inst.Lookup("10.0.1.2"); e == nil || !e.Installed() {
		t.Error("10.0.1.2 was restarted healthy and is not recorded")
	}
}

// twoServerPlan is a new cluster of two Debian servers and a client.
const twoServerPlan = `
metadata: {name: prod, region: eu}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
    - {host: 10.0.0.2, hostname: s2}
  clients:
    - {host: 10.0.1.1, hostname: w1}
`

// The first apply of a new cluster whose servers miss their health check
// leaves Norca on them: the list of installed nodes has them (installing),
// so that deleting one from the plan is noticed by the next apply.
func TestNodesAreRecordedBeforeTheirFirstRestart(t *testing.T) {
	old := healthPollInterval
	healthPollInterval = time.Millisecond
	t.Cleanup(func() { healthPollInterval = old })
	plan := loadPlan(t, twoServerPlan)
	plan.Upgrade.HealthTimeout = 1
	equivArtifacts(t, plan)
	hosts := map[string]*equivHost{}
	for _, n := range append(append([]config.NodeConfig{}, plan.Inventory.Masters...), plan.Inventory.Clients...) {
		hosts[n.Host] = &equivHost{files: map[string][]byte{}, modes: map[string]os.FileMode{}, probe: debianProbe, fresh: true}
	}
	r := NewRunner(plan, nil)
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) { return hosts[n.Host], nil }

	if err := r.Apply(t.Context()); err == nil || !strings.Contains(err.Error(), "not healthy") {
		t.Fatalf("apply = %v, want the failed health check", err)
	}
	inst, err := state.OpenReadOnly(plan, nil).LoadInstalled(plan.Metadata.Region)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"s1", "s2"} {
		if e := inst.Nodes[name]; e == nil || e.State != state.StateInstalling || e.Role != config.RoleMaster {
			t.Errorf("%s with Norca written is not in the list as installing: %+v", name, e)
		}
	}
	if e := inst.Nodes["w1"]; e != nil {
		t.Errorf("w1 was never touched and is in the list: %+v", e)
	}
}

// The artifacts are resolved in stage 1: a release whose checksum does not
// match stops the apply before the pre_install scripts, the host packages or
// any other change on a node.
func TestArtifactsAreResolvedBeforeAnyChange(t *testing.T) {
	plan := loadPlan(t, twoServerPlan+"scripts: [{name: prep, phase: pre_install, interpreter: sh, inline: 'true'}]\n")
	equivArtifacts(t, plan)
	plan.Release.ChecksumSHA256 = strings.Repeat("0", 64)
	hosts := map[string]*equivHost{}
	for _, n := range append(append([]config.NodeConfig{}, plan.Inventory.Masters...), plan.Inventory.Clients...) {
		hosts[n.Host] = &equivHost{files: map[string][]byte{}, modes: map[string]os.FileMode{}, probe: debianProbe, fresh: true}
	}
	r := NewRunner(plan, nil)
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) { return hosts[n.Host], nil }

	err := r.Apply(t.Context())
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("apply = %v, want the artifact error before any change", err)
	}
	for host, h := range hosts {
		for _, e := range h.events {
			if strings.HasPrefix(e, "> ") || strings.Contains(e, "prep") {
				t.Errorf("%s: changed before the artifacts were resolved: %s", host, e)
			}
		}
	}
}

func TestAPIParsesVerboseOutput(t *testing.T) {
	plan := &config.DeploymentPlan{Inventory: config.InventoryConfig{Masters: []config.NodeConfig{{Host: "10.0.0.1"}}}}
	plan.SetDefaults()
	plan.Security.TLSEnabled = true
	node := &plan.Inventory.Masters[0]
	conn := connector.NewFakeConnector()
	conn.Handler = func(cmd string) (string, error, bool) {
		return "> GET /v1/release/x HTTP/1.1\n< HTTP/1.1 403 Forbidden\n< Content-Type: text/plain\nPermission denied", nil, true
	}
	cli := &remoteCLI{conn: conn, plan: plan, node: node, paths: storage.ResolveNodePaths(node, plan), isMaster: true, token: "secret-token"}

	status, body, err := cli.api(reads, "GET", "/v1/release/x", nil)
	if err != nil || status != 403 || body != "Permission denied" {
		t.Fatalf("api = %d %q %v", status, body, err)
	}

	env := string(conn.Files[callFile(conn.Commands[0], "env")])
	for _, want := range []string{"NORCA_ADDR='https://127.0.0.1:4646'", "NORCA_CLIENT_CERT='/etc/norca.d/tls/server.pem'", "NORCA_TOKEN='secret-token'"} {
		if !strings.Contains(env, want) {
			t.Errorf("env file lacks %q:\n%s", want, env)
		}
	}
	for _, c := range conn.Commands {
		if strings.Contains(c, "secret-token") {
			t.Fatalf("token leaked into the command line: %s", c)
		}
	}
}

func TestGenerateGossipAndJoin(t *testing.T) {
	plan := &config.DeploymentPlan{
		Inventory: config.InventoryConfig{
			Masters: []config.NodeConfig{{Host: "192.168.1.10", ClusterAddress: "10.8.0.1", Hostname: "m1"}},
			Clients: []config.NodeConfig{{Host: "192.168.1.20", Hostname: "w1",
				ClientSettings: &config.ClientSettings{Drivers: []string{"docker", "exec", "raw_exec"}, EnableRawExec: false}}},
		},
	}
	plan.SetDefaults()
	m := &plan.Inventory.Masters[0]
	server := GenerateNorcaConfig(m, plan, storage.ResolveNodePaths(m, plan), true, GenOptions{GossipKey: "a2V5"})
	for _, want := range []string{`encrypt          = "a2V5"`, `"10.8.0.1:4648",`, `log_level  = "INFO"`} {
		if !strings.Contains(server, want) {
			t.Errorf("server config lacks %q:\n%s", want, server)
		}
	}

	c := &plan.Inventory.Clients[0]
	client := GenerateNorcaConfig(c, plan, storage.ResolveNodePaths(c, plan), false, GenOptions{GossipKey: "a2V5"})
	for _, want := range []string{`"10.8.0.1:4647",`, `"driver.allowlist" = "docker,exec"`} {
		if !strings.Contains(client, want) {
			t.Errorf("client config lacks %q:\n%s", want, client)
		}
	}
	for _, unwanted := range []string{"encrypt", "raw_exec", "driver.exec.enable"} {
		if strings.Contains(client, unwanted) {
			t.Errorf("client config has %q:\n%s", unwanted, client)
		}
	}

	c.ClientSettings.EnableRawExec = true
	client = GenerateNorcaConfig(c, plan, storage.ResolveNodePaths(c, plan), false, GenOptions{})
	if !strings.Contains(client, "plugin \"raw_exec\" {\n  config {\n    enabled = true") {
		t.Errorf("raw_exec plugin block missing:\n%s", client)
	}
	if strings.Contains(client, "allowed_devices") {
		t.Errorf("allowed_devices without raw_exec_allowed_devices:\n%s", client)
	}

	c.ClientSettings.RawExecAllowedDevices = []string{"/dev/fuse"}
	client = GenerateNorcaConfig(c, plan, storage.ResolveNodePaths(c, plan), false, GenOptions{})
	if !strings.Contains(client, "    enabled = true\n    allowed_devices = [\"/dev/fuse\"]\n  }\n}") {
		t.Errorf("raw_exec allowed_devices missing:\n%s", client)
	}
}

// An interrupt while a server restarts: that server is finished (restarted and
// checked), the next one is not touched.
func TestRollingRestartStopsBetweenServersWhenInterrupted(t *testing.T) {
	r, masters, _, cluster := testRunner(t, 3, 0)
	for _, m := range masters {
		m.wasRunning = true
		m.changed = true
	}
	ctx, interrupt := context.WithCancel(t.Context())
	cluster.onHealth = func(host string) {
		if host == "10.0.0.1" {
			interrupt()
		}
	}

	err := r.restartMasters(ctx, masters)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want it to wrap context.Canceled", err)
	}
	if !strings.Contains(err.Error(), "were not restarted") {
		t.Fatalf("err = %v", err)
	}
	got := strings.Join(cluster.events, ", ")
	if got != "health 10.0.0.2, health 10.0.0.3, restart 10.0.0.1, health 10.0.0.1" {
		t.Fatalf("events = %s, want only the first server, restarted and checked", got)
	}
}

func TestClientBatchesStopWhenInterrupted(t *testing.T) {
	r, _, clients, cluster := testRunner(t, 1, 4)
	r.plan.Upgrade.MaxParallelClients = 2
	for _, c := range clients {
		c.wasRunning = true
		c.changed = true
	}
	ctx, interrupt := context.WithCancel(t.Context())
	cluster.onHealth = func(string) { interrupt() }

	err := r.restartClients(ctx, clients)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want it to wrap context.Canceled", err)
	}
	for _, e := range cluster.events {
		if e == "restart 10.0.1.3" || e == "restart 10.0.1.4" {
			t.Fatalf("the second batch started after the interrupt: %v", cluster.events)
		}
	}
}

// The second interrupt cuts the wait for a node to become healthy.
func TestWaitHealthyIsAbortable(t *testing.T) {
	r, masters, _, cluster := testRunner(t, 1, 0)
	cluster.unhealthy["10.0.0.1"] = true
	r.plan.Upgrade.HealthTimeout = 60
	abort, cut := context.WithCancel(t.Context())
	r.Abort = abort
	cluster.onHealth = nil
	go func() {
		time.Sleep(20 * time.Millisecond)
		cut()
	}()

	start := time.Now()
	err := r.waitHealthy(masters[0], 1)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want it to wrap context.Canceled", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("the wait did not end with the abort")
	}
}

// Nodes that were not started when the interrupt came are skipped.
func TestPrepareAllSkipsNodesAfterAnInterrupt(t *testing.T) {
	r, masters, _, _ := testRunner(t, 2, 0)
	ctx, interrupt := context.WithCancel(t.Context())
	interrupt()
	connected := 0
	r.connect = func(*config.NodeConfig) (connector.Connector, error) {
		connected++
		return connector.NewFakeConnector(), nil
	}

	r.prepareAll(ctx, masters)
	if connected != 0 {
		t.Fatalf("%d nodes were connected after the interrupt", connected)
	}
	if err := collect(masters); !errors.Is(err, context.Canceled) {
		t.Fatalf("collect = %v, want it to wrap context.Canceled", err)
	}
}

// A node whose sudo writes a warning to standard error on every call: the
// answer of the API is read from what the CLI wrote, without it
// (doc/errors.md 1.6).
func TestAPIIgnoresTheStandardErrorOfTheNode(t *testing.T) {
	plan := &config.DeploymentPlan{Inventory: config.InventoryConfig{Masters: []config.NodeConfig{{Host: "10.0.0.1"}}}}
	plan.SetDefaults()
	node := &plan.Inventory.Masters[0]
	conn := connector.NewFakeConnector()
	conn.Stderr = "sudo: unable to resolve host n1: Name or service not known"
	conn.Handler = func(cmd string) (string, error, bool) {
		if !strings.Contains(cmd, "2>&1") {
			return "[]", nil, true // the verbose lines went to standard error
		}
		return "< HTTP/1.1 200 OK\n[{\"ID\":\"n2\"}]", nil, true
	}
	cli := &remoteCLI{conn: conn, plan: plan, node: node, paths: storage.ResolveNodePaths(node, plan), isMaster: true}

	status, body, err := cli.api(reads, "GET", "/v1/nodes", nil)
	if err != nil || status != 200 || body != `[{"ID":"n2"}]` {
		t.Fatalf("api = %d %q %v", status, body, err)
	}
}

// An interrupt while added servers are started: the servers already started
// are checked healthy and their markers cleared before the apply stops, so
// that the next apply does not restart them again; the next one is not
// started (doc/errors.md 1.10).
func TestAddedServersInterruptedAreCheckedFirst(t *testing.T) {
	r, masters, _, cluster := testRunner(t, 4, 0)
	cluster.peers = 2 // the third and fourth servers are not running yet
	for _, m := range masters {
		m.changed = true
	}
	for _, m := range masters[:2] {
		m.wasRunning = true
	}
	ctx, interrupt := context.WithCancel(t.Context())
	cluster.onRestart = func(host string) {
		if host == "10.0.0.3" {
			cluster.peers = 3
			interrupt()
		}
	}

	err := r.restartMasters(ctx, masters)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want it to wrap context.Canceled", err)
	}
	got := strings.Join(cluster.events, ", ")
	if got != "restart 10.0.0.3, health 10.0.0.3" {
		t.Fatalf("events = %s, want the started server checked and nothing else", got)
	}
	clear := "rm -f " + connector.ShellQuote(restartMarker(masters[2]))
	if c := masters[2].conn.(*connector.FakeConnector); len(c.CommandsWithPrefix(clear)) != 1 {
		t.Fatalf("the marker of the started server was not cleared: %q", c.Commands)
	}
}

// An interrupt after a batch of clients failed keeps that failure: the
// apply reports both, not the interrupt alone (doc/errors.md 1.13e).
func TestInterruptKeepsTheClientFailure(t *testing.T) {
	ctx, interrupt := context.WithCancel(t.Context())
	if err := stopBeforePostCluster(ctx, nil); err != nil {
		t.Fatalf("not interrupted: %v", err)
	}
	interrupt()
	clientErr := errors.New("node [10.0.1.1] not healthy")
	err := stopBeforePostCluster(ctx, clientErr)
	if !errors.Is(err, context.Canceled) || !errors.Is(err, clientErr) {
		t.Fatalf("err = %v, want the interrupt and the client failure", err)
	}
	if err := stopBeforePostCluster(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the interrupt", err)
	}
}

// A post-cluster phase that fails, or is interrupted between its steps,
// after a client batch failed reports both: the clients that were not
// provisioned are not hidden by the later failure.
func TestPostClusterFailedKeepsTheClientFailure(t *testing.T) {
	clientErr := errors.New("client w3: install failed")
	post := fmt.Errorf("interrupted before the node pools: %w", context.Canceled)

	err := postClusterFailed(post, clientErr)
	if !errors.Is(err, clientErr) || !errors.Is(err, context.Canceled) {
		t.Fatalf("%v: want the client failure and the interrupt", err)
	}
	if err := postClusterFailed(post, nil); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "post-cluster tasks failed") {
		t.Fatalf("without a client failure: %v", err)
	}
}

// A failure to save the installed nodes after a client batch failed keeps
// the failure of the clients: the later one must not hide it.
func TestRecordClientsKeepsTheClientFailure(t *testing.T) {
	r, client, _ := bootstrapRunner(t, bootstrapPlan)
	var err error
	if r.installed, err = r.store.LoadInstalled("eu"); err != nil {
		t.Fatal(err)
	}
	// The list cannot be written: a directory has its name.
	if err := os.MkdirAll(r.store.Path("nodes-eu.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	client.isMaster, client.settled = false, true
	clientErr := errors.New("client w3: install failed")

	err = r.recordClients([]*target{client}, clientErr)
	if !errors.Is(err, clientErr) || !strings.Contains(err.Error(), "failed to save the installed nodes") {
		t.Fatalf("%v: want the client failure and the failure to save", err)
	}
	if err := r.recordClients([]*target{client}, nil); err == nil || strings.Contains(err.Error(), "client node provisioning failed") {
		t.Fatalf("without a client failure: %v", err)
	}
}
