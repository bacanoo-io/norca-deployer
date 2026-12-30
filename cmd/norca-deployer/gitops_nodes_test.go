// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/engine"
	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// waitFor waits for something that another goroutine does. The limit is wide, as the
// race detector makes a login ten times slower.
func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for end := time.Now().Add(2 * time.Minute); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no %s", what)
		}
	}
}

// runningDaemon is the command gitops daemon of a test.
type runningDaemon struct {
	t              *testing.T
	url            string
	stdout, stderr syncBuffer
	cancel         context.CancelFunc
	code           chan int
	// cfg is what the command made of the plan, after stop.
	cfg gitops.DaemonConfig
}

// startDaemon runs the command gitops daemon for the plan of the cluster.
func startDaemon(t *testing.T, c *fakeCluster) *runningDaemon {
	t.Helper()
	t.Setenv("NORCA_ADDR", "http://127.0.0.1:1") // no server of this machine
	ln, err := net.Listen("tcp", "127.0.0.1:0")  // it only finds a free port
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	d := &runningDaemon{t: t, url: "http://" + addr, code: make(chan int, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	d.cancel = cancel
	old := untilStopped
	untilStopped = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	newDaemon = func(cfg gitops.DaemonConfig) *gitops.Daemon {
		d.cfg = cfg
		return gitops.NewDaemon(cfg)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		d.code <- run([]string{"gitops", "daemon", "-c", c.plan, "--addr", addr, "--no-poll"}, &d.stdout, &d.stderr)
	}()
	t.Cleanup(func() {
		cancel()
		<-ended
		untilStopped, newDaemon = old, gitops.NewDaemon
		newRootCmd() // sets the flags back
	})
	return d
}

func (d *runningDaemon) get(path string) string {
	d.t.Helper()
	req, err := http.NewRequestWithContext(d.t.Context(), http.MethodGet, d.url+path, nil)
	if err != nil {
		d.t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		d.t.Fatalf("GET %s: HTTP %d, %v", path, resp.StatusCode, err)
	}
	return string(body)
}

// entries are those of the log of the daemon about the nodes.
func (d *runningDaemon) entries() []gitops.LogEntry {
	d.t.Helper()
	var res []gitops.LogEntry
	if text := d.get("/v1/gitops/logs"); text != "" {
		if err := json.Unmarshal([]byte(text), &res); err != nil {
			d.t.Fatalf("%v: %s", err, text)
		}
	}
	return slices.DeleteFunc(res, func(e gitops.LogEntry) bool { return e.Trigger != "node-check" })
}

// stop ends the daemon as a signal does.
func (d *runningDaemon) stop() {
	d.t.Helper()
	d.cancel()
	select {
	case code := <-d.code:
		if code != exitOK {
			d.t.Errorf("exit code %d, stderr %q", code, d.stderr.String())
		}
	case <-time.After(time.Minute):
		d.t.Fatal("the daemon does not end")
	}
}

// hooks receives the notifications of a daemon.
type hooks struct {
	*httptest.Server
	mu     sync.Mutex
	bodies map[string][]string
}

func startHooks(t *testing.T) *hooks {
	t.Helper()
	h := &hooks{bodies: map[string][]string{}}
	h.Server = httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		defer h.mu.Unlock()
		h.bodies[r.URL.Path] = append(h.bodies[r.URL.Path], string(body))
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *hooks) got(path string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.bodies[path])
}

// watchNodes turns the check on in the plan, with two notifications.
func (c *fakeCluster) watchNodes(h *hooks) {
	c.t.Helper()
	c.changePlan("inventory:\n", `gitops:
  enabled: true
  node_drift_interval: 6h
  bindings:
    - {name: shop, namespace: shop, policy: {mode: plan-only}, forgejo: {url: "https://git.example/shop.git"}}
  notifications:
    - {name: ops, url: "`+h.URL+`/ops"}
    - {name: shop, url: "`+h.URL+`/shop", bindings: [shop]}
inventory:
`)
}

// untouched says whether the nodes and the directory of the plan are as before, and the
// connections closed.
func (c *fakeCluster) untouched(before map[string]string) {
	c.t.Helper()
	if after := c.tree(); !maps.Equal(before, after) {
		c.t.Errorf("the directory of the plan changed: %q, before it was %q", slices.Sorted(maps.Keys(after)), slices.Sorted(maps.Keys(before)))
	}
	for name, h := range c.nodes {
		h.mu.Lock()
		if len(h.writes) > 0 {
			c.t.Errorf("%s was written: %q", name, h.writes)
		}
		h.mu.Unlock()
		waitFor(c.t, "end of the connections of "+name, func() bool { return h.Open() == 0 })
	}
}

func (c *fakeCluster) forgetWrites() {
	for _, h := range c.nodes {
		h.mu.Lock()
		h.writes = nil
		h.mu.Unlock()
	}
}

// The daemon compares the installed nodes with the plan when it starts, and tells what it
// found in its log, its metrics and one event. It changes nothing, needs no request to the
// servers, does not record a new host key, and has no secret anywhere.
func TestGitOpsDaemon_NodeDrift(t *testing.T) {
	const mark = "Zq7Mark"
	c := appliedPlan(t, 4)
	h := startHooks(t)
	c.watchNodes(h)
	c.changePlan("old-Zq7Mark-meta", "new-Zq7Mark-meta")
	c.nodes["c1"].edit(t, nodeHCL, "client {", "client {\n  # token = \"node-Zq7Mark\"")
	c.nodes["c2"].edit(t, "/etc/sysctl.d/99-norca-production.conf", "vm.swappiness = 1\n", "vm.swappiness = 60\n")
	c.nodes["c3"].Stop()
	if err := os.Remove(filepath.Join(c.dir, ".norca-deployer", "known_hosts")); err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int32
	for name, n := range c.nodes {
		n.set(func(cmd string) (string, uint32, bool) {
			if strings.Contains(cmd, "'operator' 'api'") {
				asked.Add(1)
			}
			return "PASSWORD=probe-Zq7Mark https://bob:out-Zq7Mark@host/", 1, name == "c4" && strings.Contains(cmd, "/etc/os-release")
		})
	}
	c.forgetWrites()
	before := c.tree()

	d := startDaemon(t, c)
	waitFor(t, "event", func() bool { return len(h.got("/ops")) > 0 })
	entries, metrics := d.entries(), d.get("/metrics")
	d.stop()

	var note gitops.Notification
	event := h.got("/ops")[0]
	if err := json.Unmarshal([]byte(event), &note); err != nil {
		t.Fatal(err)
	}
	if note.Event != "node-drifted" || note.Binding != "" || note.Summary != "2 of 5 nodes differ from the plan, 1 of 5 was not reached, 1 of 5 was not compared" ||
		note.Nodes == nil || note.Nodes.DriftedCount != 2 || !slices.Equal(note.Nodes.Unreachable, []string{"c3"}) || !slices.Equal(note.Nodes.NotCompared, []string{"c4"}) ||
		note.Nodes.Drifted[0].Node != "c1" || note.Nodes.Drifted[0].Changes[0] != "update "+nodeHCL ||
		note.Nodes.Drifted[1].Node != "c2" || note.Nodes.Drifted[1].Changes[0] != "update /etc/sysctl.d/99-norca-production.conf" {
		t.Errorf("event %s", event)
	}
	if len(h.got("/ops")) != 1 || len(h.got("/shop")) != 0 {
		t.Errorf("events %q, and for the binding %q", h.got("/ops"), h.got("/shop"))
	}

	if len(entries) != 1 || entries[0].Phase != gitops.PhaseNodes || entries[0].DurationMs <= 0 {
		t.Fatalf("%+v", entries)
	}
	for _, want := range []string{"5 nodes compared with the plan, 3 of them for the first time since the start: 2 differ, 1 not reached, 1 not compared. Differ: c1 (update " + nodeHCL,
		"the agent restarts: the configuration changes", "Not reached: c3 (connection error: ", "Not compared: c4 (the probe of the node failed: ", "PASSWORD: [REDACTED]",
		"Note: the host key of ", " is new and was not recorded: SHA256:"} {
		if !strings.Contains(entries[0].Details, want) {
			t.Errorf("no %q in %s", want, entries[0].Details)
		}
	}

	for _, want := range []string{"\nnorca_deployer_nodes_drifted 2\n", "\nnorca_deployer_nodes_unreachable 1\n", "\nnorca_deployer_nodes_not_compared 1\n", "\nnorca_deployer_node_checks_total{result=\"ok\"} 1\n"} {
		if !strings.Contains(metrics, want) {
			t.Errorf("no %q in\n%s", want, metrics)
		}
	}
	var certs []string
	for _, m := range regexp.MustCompile(`(?m)^norca_deployer_certificate_expiry_timestamp_seconds\{certificate="([^"]*)"\} [0-9.e+]+$`).FindAllStringSubmatch(metrics, -1) {
		certs = append(certs, m[1])
	}
	if want := []string{"cluster_ca", "node/c1", "node/c2", "node/s1"}; !slices.Equal(certs, want) {
		t.Errorf("certificates %q, want %q", certs, want)
	}

	if out := d.stdout.String(); !strings.Contains(out, "Nodes: the installed nodes are compared with the plan at the start and 6h0m0s after each check; nothing is changed on them\n") {
		t.Errorf("stdout %s", out)
	}
	entry, _ := json.Marshal(entries)
	for what, text := range map[string]string{"event": event, "log": string(entry), "metrics": metrics, "stdout": d.stdout.String(), "stderr": d.stderr.String()} {
		if i := strings.Index(text, mark); i >= 0 {
			t.Errorf("a secret in the %s: ...%s", what, text[max(0, i-200):i+len(mark)])
		}
	}
	if n := asked.Load(); n != 0 {
		t.Errorf("%d requests to the servers", n)
	}
	c.untouched(before)
}

// When all is well there is an entry and no event.
func TestGitOpsDaemon_NodesUnchanged(t *testing.T) {
	c := appliedPlan(t, 1)
	h := startHooks(t)
	c.watchNodes(h)
	c.forgetWrites()
	before := c.tree()
	d := startDaemon(t, c)
	waitFor(t, "check", func() bool { return len(d.entries()) > 0 })
	if e := d.entries()[0]; e.Details != "2 nodes compared with the plan, for the first time since the start: none differs" {
		t.Errorf("%+v", e)
	}
	if m := d.get("/metrics"); !strings.Contains(m, "\nnorca_deployer_nodes_drifted 0\n") || !strings.Contains(m, "\nnorca_deployer_nodes_unreachable 0\n") {
		t.Errorf("metrics %s", m)
	}
	d.stop()
	if d.cfg.NodeCheckEvery != 6*time.Hour {
		t.Errorf("the daemon checks the nodes every %s, the plan says 6h", d.cfg.NodeCheckEvery)
	}
	if d.cfg.ErrOut != io.Writer(&d.stderr) {
		t.Errorf("the daemon says what it loses to %T", d.cfg.ErrOut)
	}
	if got := h.got("/ops"); len(got) != 0 {
		t.Errorf("events %q", got)
	}
	c.untouched(before)
}

// A daemon without the setting is what it was: it connects no node, needs no key of one,
// and has no line, no entry and no series about them.
func TestGitOpsDaemon_NoNodeCheck(t *testing.T) {
	c := appliedPlan(t, 1)
	c.changePlan("inventory:\n", "gitops: {enabled: true}\ninventory:\n")
	c.changePlan("ssh_password: fake-login", "ssh_key_path: keys/none")
	var asked atomic.Int32
	for _, n := range c.nodes {
		n.set(func(string) (string, uint32, bool) { asked.Add(1); return "", 0, false })
	}
	d := startDaemon(t, c)
	waitFor(t, "daemon", func() bool { return d.get("/healthz") != "" })
	if m := d.get("/metrics"); strings.Contains(m, "node") || strings.Contains(m, "certificate") {
		t.Errorf("metrics %s", m)
	}
	if log := d.get("/v1/gitops/logs"); strings.TrimSpace(log) != "null" {
		t.Errorf("log %s", log)
	}
	d.stop()
	if d.cfg.NodeCheck != nil { // else a check could start later than the test looks
		t.Error("the daemon has a check of the nodes")
	}
	if strings.Contains(d.stdout.String(), "Nodes") || asked.Load() != 0 {
		t.Errorf("%d commands on the nodes, stdout %s", asked.Load(), d.stdout.String())
	}
}

// The daemon ends promptly in the middle of a check, also when a node hangs, and says
// nothing of that check.
func TestGitOpsDaemon_StopDuringNodeCheck(t *testing.T) {
	c := appliedPlan(t, 2)
	h := startHooks(t)
	c.watchNodes(h)
	reached, hang := make(chan struct{}), make(chan struct{})
	var once sync.Once
	c.nodes["c1"].set(func(cmd string) (string, uint32, bool) {
		if strings.Contains(cmd, "/etc/os-release") {
			once.Do(func() { close(reached) })
			<-hang
		}
		return "", 0, false
	})
	defer close(hang)
	d := startDaemon(t, c)
	select {
	case <-reached:
	case <-time.After(2 * time.Minute):
		t.Fatal("the check does not reach the node")
	}
	start := time.Now()
	d.stop()
	if took := time.Since(start); took > 25*time.Second { // a node that hangs costs a check 3 minutes
		t.Errorf("the end took %s", took)
	}
	if got := h.got("/ops"); len(got) != 0 {
		t.Errorf("events %q", got)
	}
}

// A key that the check lacks stops the start with a text that names it.
func TestGitOpsDaemon_NodeCheckNeedsKeys(t *testing.T) {
	start := func(c *fakeCluster) string {
		t.Helper()
		code, stdout, stderr := execute(t, "gitops", "daemon", "-c", c.plan, "--addr", "127.0.0.1:0", "--no-poll")
		if code != exitError || strings.Contains(stdout, "Listening") {
			t.Errorf("exit code %d, stdout %s", code, stdout)
		}
		return stderr
	}
	const head = "[ERROR] gitops: node_drift_interval: the daemon cannot compare the nodes with the plan: "
	old := untilStopped
	defer func() { untilStopped = old }()
	untilStopped = func() (context.Context, context.CancelFunc) { return context.WithCancel(canceled()) }

	c := appliedPlan(t, 1)
	c.watchNodes(startHooks(t))
	c.changePlan("ssh_password: fake-login", "ssh_key_path: keys/none")
	if stderr := start(c); !strings.Contains(stderr, head+"node s1: failed to read private key file (") || !strings.Contains(stderr, "none") {
		t.Errorf("no SSH key: %q", stderr)
	}

	c = newFakeCluster(t, readHead, 1, nil)
	testMasterKey(t)
	c.apply()
	c.watchNodes(startHooks(t))
	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", "")
	if stderr := start(c); !strings.Contains(stderr, head+"installed nodes: ") || !strings.Contains(stderr, "master key") {
		t.Errorf("no master key: %q", stderr)
	}
}

func canceled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestGitOpsDaemon_Help(t *testing.T) {
	code, stdout, _ := execute(t, "gitops", "daemon", "--help")
	for _, w := range []string{"node_drift_interval", "node-drifted", "SSH keys", "master key", ".norca-deployer", "certs", "/metrics", "Restart the daemon", "--addr"} {
		if !strings.Contains(stdout, w) {
			t.Errorf("the help has no %q:\n%s", w, stdout)
		}
	}
	if code != exitOK {
		t.Errorf("exit code %d", code)
	}
}

// Many checks of one daemon leave no goroutine, no connection and no directory behind,
// whatever the nodes do meanwhile.
func TestNodeCheck_ManyChecks(t *testing.T) {
	c := appliedPlan(t, 2)
	c.watchNodes(startHooks(t))
	c.forgetWrites()
	before := c.tree()
	plan, err := config.LoadFromFile(c.plan)
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, tmp)
	}
	var n atomic.Int32
	c.nodes["c1"].set(func(cmd string) (string, uint32, bool) {
		if !strings.Contains(cmd, "/etc/os-release") {
			return "", 0, false
		}
		n.Add(1)
		return "broken", 1, n.Load()%2 == 0
	})
	goroutines := runtime.NumGoroutine()
	check, _, err := nodeCheck(plan)
	if err != nil {
		t.Fatal(err)
	}
	logger := gitops.NewRingLogger(100)
	d := gitops.NewDaemon(gitops.DaemonConfig{ListenAddr: "127.0.0.1:0", Logger: logger, NodeCheck: check, NodeCheckEvery: time.Millisecond})
	old := untilStopped
	defer func() { untilStopped = old }()
	ctx, cancel := context.WithCancel(t.Context())
	untilStopped = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	done := make(chan error, 1)
	go func() { done <- serveDaemon(io.Discard, d) }()
	waitFor(t, "twenty checks", func() bool { return len(logger.All()) >= 20 })
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
	for i, e := range logger.All() {
		want := "3 nodes compared with the plan: none differs"
		if i%2 == 1 {
			want = "3 nodes compared with the plan: none known to differ, 1 not compared. "
		}
		if i == 0 {
			want = "3 nodes compared with the plan, for the first time since the start: none differs"
		}
		if e.Phase != gitops.PhaseNodes || !strings.HasPrefix(e.Details, want) {
			t.Errorf("check %d: %+v, want %s", i+1, e, want)
		}
	}
	c.untouched(before)
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("left in the temporary directory: %v", left)
	}
	waitFor(t, "end of the goroutines", func() bool { return runtime.NumGoroutine() <= goroutines })
}

// The daemon has the plan of its start. When the files of the plan are others, as after an
// apply of a new one, each healthy node would differ: the check fails and says why, without
// a connection. A plan that is as before again ends it.
func TestNodeCheck_PlanChanged(t *testing.T) {
	c := appliedPlan(t, 1)
	c.watchNodes(startHooks(t))
	plan, err := config.LoadFromFile(c.plan)
	if err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int32
	var during atomic.Pointer[func()]
	c.nodes["c1"].set(func(cmd string) (string, uint32, bool) {
		asked.Add(1)
		if f := during.Swap(nil); f != nil {
			(*f)()
		}
		return "", 0, false
	})
	check, _, err := nodeCheck(plan)
	if err != nil {
		t.Fatal(err)
	}
	run := func(when string, fails bool) {
		t.Helper()
		asked.Store(0)
		res, err := check(t.Context())
		const want = "the plan changed since the daemon started; restart the daemon"
		if fails && (err == nil || err.Error() != want || len(res.Nodes) != 0) || !fails && (err != nil || len(res.Nodes) != 2) {
			t.Errorf("%s: %d nodes, %v", when, len(res.Nodes), err)
		}
	}
	text, err := os.ReadFile(c.plan)
	if err != nil {
		t.Fatal(err)
	}
	change := func(more string) {
		if err := os.WriteFile(c.plan, append(slices.Clone(text), more...), 0o600); err != nil {
			t.Error(err)
		}
	}
	run("as at the start", false)
	if asked.Load() == 0 {
		t.Error("the node was not asked")
	}
	change("# another plan\n")
	run("changed", true)
	run("still changed", true)
	if n := asked.Load(); n != 0 {
		t.Errorf("%d commands on the node", n)
	}
	change("")
	run("taken back", false)

	during.Store(new(func() { change("# another plan\n") }))
	run("changed during the check", true)
	change("")
	run("taken back", false)

	if err := os.Remove(c.plan); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(c.plan, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := check(t.Context()); err == nil || !strings.HasPrefix(err.Error(), "the plan cannot be read: ") {
		t.Errorf("a plan that cannot be read: %v", err)
	}
}

// A file that the plan only names is read once in a check. When it changes and an apply runs
// meanwhile, the nodes are as they should be, and are compared once more.
func TestNodeCheck_NamedFileChanged(t *testing.T) {
	c := newFakeCluster(t, "consul: {address: \"127.0.0.1:8500\", token_file: consul.token}\n"+readHead, 1, map[string]string{
		"c1": "      client_settings: {driver_options: {docker: {auth: {config_file: docker.json}}}}\n"})
	login := func(text string) string {
		return `{"auths":{"registry.example":{"auth":"` + base64.StdEncoding.EncodeToString([]byte("bob:"+text)) + `"}}}`
	}
	c.write("consul.token", "token-0-Zq7Mark\n")
	c.write("docker.json", login("login-0-Zq7Mark"))
	c.apply()
	c.watchNodes(startHooks(t))
	plan, err := config.LoadFromFile(c.plan)
	if err != nil {
		t.Fatal(err)
	}
	check, _, err := nodeCheck(plan)
	if err != nil {
		t.Fatal(err)
	}
	const probe, dockerAuth = "/etc/os-release", "/etc/norca.d/tls/docker-auth.json"
	var mu sync.Mutex
	var checks int
	var during func(n int) // at the start of check n
	c.nodes["c1"].set(func(cmd string) (string, uint32, bool) {
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(cmd, probe) {
			checks++
			during(checks)
		}
		return "", 0, false
	})
	token, docker := 0, 0
	changeToken := func(int) {
		from, to := fmt.Sprintf("token-%d-Zq7Mark", token), fmt.Sprintf("token-%d-Zq7Mark", token+1)
		token++
		c.write("consul.token", to+"\n")
		for _, h := range c.nodes {
			h.edit(t, nodeHCL, from, to)
		}
	}
	changeDocker := func(int) {
		from, to := login(fmt.Sprintf("login-%d-Zq7Mark", docker)), login(fmt.Sprintf("login-%d-Zq7Mark", docker+1))
		docker++
		c.write("docker.json", to)
		c.nodes["c1"].edit(t, dockerAuth, from, to)
	}
	once := func(f func(int)) func(int) {
		return func(n int) {
			if n == 1 {
				f(n)
			}
		}
	}
	for _, tt := range []struct {
		name   string
		during func(int)
		checks int
		nodes  int
		says   string // of the file
	}{
		{"nothing changes", func(int) {}, 1, 2, ""},
		{"the same content is written", func(int) { c.write("consul.token", fmt.Sprintf("token-%d-Zq7Mark\n", token)) }, 1, 2, ""},
		{"the Consul token", once(changeToken), 2, 2, "the nodes were compared twice, as files that the plan names changed the first time: " + filepath.Join(c.dir, "consul.token")},
		{"the logins of Docker", once(changeDocker), 2, 2, "the nodes were compared twice, as files that the plan names changed the first time: " + filepath.Join(c.dir, "docker.json")},
		{"each time", changeToken, 2, 0, "files that the plan names changed while they were compared, and again the second time: " + filepath.Join(c.dir, "consul.token")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mu.Lock()
			checks, during = 0, tt.during
			mu.Unlock()
			res, err := check(t.Context())
			mu.Lock()
			defer mu.Unlock()
			if err != nil || len(res.Nodes) != tt.nodes || checks != tt.checks {
				t.Errorf("%d nodes after %d checks, want %d after %d, %v", len(res.Nodes), checks, tt.nodes, tt.checks, err)
			}
			for _, n := range res.Nodes {
				if n.Digest != "" || n.Unknown != "" {
					t.Errorf("%s: %q %s", n.Name, n.Changes, n.Unknown)
				}
			}
			if got := strings.Join(res.Notes, "|") + res.Void; got != tt.says {
				t.Errorf("it says %q, want %q", got, tt.says)
			}
			if text := fmt.Sprintf("%+v", res); strings.Contains(text, "Zq7Mark") {
				t.Errorf("a secret in %s", text)
			}
		})
	}
}

// The marker with which an apply begins on a node is told apart from other differences: it
// is there while each apply runs.
func TestNodeCheck_RestartOpen(t *testing.T) {
	c := appliedPlan(t, 3)
	c.watchNodes(startHooks(t))
	const marker = "/var/lib/norca-deployer/restart-pending"
	c.nodes["c1"].put(marker, "x")
	c.nodes["c2"].put(marker, "x")
	c.nodes["c2"].edit(t, nodeHCL, "client {", "client {\n  # x")
	c.nodes["c3"].edit(t, nodeHCL, "client {", "client {\n  # x")
	plan, err := config.LoadFromFile(c.plan)
	if err != nil {
		t.Fatal(err)
	}
	check, _, err := nodeCheck(plan)
	if err != nil {
		t.Fatal(err)
	}
	res, err := check(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range res.Nodes {
		if want := n.Name != "s1"; (n.Digest != "") != want {
			t.Errorf("%+v", n)
		}
		if n.RestartOpen != (n.Name == "c1") {
			t.Errorf("%s: open %t, %q", n.Name, n.RestartOpen, n.Changes)
		}
	}
}

// The digest of a node is another one when its differences are, and only then.
func TestNodeDifferences(t *testing.T) {
	file := engine.PlanChange{Kind: string(connector.ChangeUpdate), What: "/x", Diff: []engine.DiffLine{{Op: "+", Text: "a"}}}
	other := file
	other.Diff = []engine.DiffLine{{Op: "+", Text: "b"}}
	cert := func(detail string) engine.PlanChange {
		return engine.PlanChange{Kind: string(connector.ChangeUpdate), What: "/client.pem", Detail: detail}
	}
	node := func(restart string, changes ...engine.PlanChange) engine.NodePlan {
		return engine.NodePlan{Key: "a", Restart: restart != "", Reason: restart, Changes: changes}
	}
	always := engine.PlanChange{Kind: string(connector.ChangeRun), What: "script each runs", EveryTime: true}
	unknown := engine.PlanChange{Kind: string(connector.ChangeUnknown), What: "firewall rules"}
	for _, tt := range []struct {
		name string
		a, b engine.NodePlan
		same bool
	}{
		{"equal", node("", file), node("", file), true},
		{"other lines", node("", file), node("", other), false},
		{"one more", node("", file), node("", file, cert("issued")), false},
		{"the change that it depends on", node("", engine.PlanChange{Kind: "run", What: "x", DependsOn: "a"}), node("", engine.PlanChange{Kind: "run", What: "x", DependsOn: "b"}), false},
		{"the days that are left", node("", cert("issued again (ends in 12 days)")), node("", cert("issued again (ends in 1 day)")), true},
		{"another reason", node("", cert("issued again (ends in 12 days)")), node("", cert("issued again (has other names than the plan gives it)")), false},
		{"a restart", node("", file), node("the configuration changes", file), false},
		{"what each apply does", node("", file), node("", file, always), true},
		{"what was not compared", node("", file), node("", file, unknown), true},
	} {
		_, a := nodeDifferences(&tt.a)
		_, b := nodeDifferences(&tt.b)
		if (a == b) != tt.same {
			t.Errorf("%s: same %t", tt.name, a == b)
		}
	}

	stopped := node("the agent does not run", engine.PlanChange{Kind: string(connector.ChangeRun), What: "norca binary", DependsOn: "package norca 1.0 is installed"},
		cert("issued"), always, unknown)
	stopped.Starts = true
	words, _ := nodeDifferences(&stopped)
	if want := []string{"norca binary, which depends on: package norca 1.0 is installed", "update /client.pem (issued)", "the agent does not run"}; !slices.Equal(words, want) {
		t.Errorf("words %q, want %q", words, want)
	}
}

// What a check found beside the nodes is in the notes of the entry, the reasons for which
// nodes are missing first: only the first notes are shown.
func TestNodeCheckResult_Notes(t *testing.T) {
	res := nodeCheckResult(&engine.NodeCheck{
		Stopped:           true,
		Rotation:          "One apply does all steps",
		CertificateFaults: []string{"open certs/cli.pem: access is denied"},
		Notes: engine.Notes{
			Refusals:    []engine.Refusal{{Reason: "the server s1 has another CA"}},
			NewHostKeys: []engine.NewHostKey{{Host: "10.0.0.1:22", Fingerprint: "SHA256:a"}, {Host: "10.0.0.2:22", Fingerprint: "SHA256:b"}},
			Warnings:    []string{"the command plan shows it"},
		},
	})
	want := []string{
		"the check took too long and was stopped, so the nodes that were left are not compared",
		"One apply does all steps",
		"a certificate on this machine has no metric: open certs/cli.pem: access is denied",
		"an apply would stop: the server s1 has another CA",
		"the host key of 10.0.0.1:22 is new and was not recorded: SHA256:a",
		"the host key of 10.0.0.2:22 is new and was not recorded: SHA256:b",
	}
	if !slices.Equal(res.Notes, want) {
		t.Errorf("notes %q, want %q", res.Notes, want)
	}
}

// A node has the class in the daemon that the command plan gives it.
func TestCheckedNode(t *testing.T) {
	end := time.Unix(1_800_000_000, 0)
	for _, tt := range []struct {
		name    string
		node    engine.NodePlan
		unknown string
		differs bool
	}{
		{"as the plan has it", engine.NodePlan{}, "", false},
		{"only what each apply does", engine.NodePlan{Changes: []engine.PlanChange{{Kind: "run", What: "x", EveryTime: true}}}, "", false},
		{"a change", engine.NodePlan{Changes: []engine.PlanChange{{Kind: "update", What: "x"}}}, "", true},
		{"only an open restart", engine.NodePlan{Restart: true, Reason: "an earlier apply left a restart open"}, "", true},
		{"the agent does not run", engine.NodePlan{Restart: true, Starts: true, Reason: "the agent does not run"}, "", true},
		{"an open restart and a change that needs none", engine.NodePlan{Restart: true, Reason: "an earlier apply left a restart open", Changes: []engine.PlanChange{{Kind: "update", What: "x"}}}, "", true},
		{"not reached", engine.NodePlan{Error: "not reached: x", NotReached: true}, "x", false},
		{"compared in part", engine.NodePlan{Error: "not compared: x", Changes: []engine.PlanChange{{Kind: "update", What: "x"}}}, "x", false},
		{"something is not known", engine.NodePlan{Changes: []engine.PlanChange{{Kind: "unknown", What: "x"}, {Kind: "unknown", What: "y"}}}, "x, y", false},
	} {
		if open := tt.name == "only an open restart"; checkedNode(&tt.node).RestartOpen != open {
			t.Errorf("%s: an open restart %t", tt.name, !open)
		}
		tt.node.Key, tt.node.CertEnd = "a", end
		got := checkedNode(&tt.node)
		if got.Name != "a" || !got.CertEnd.Equal(end) || got.Unknown != tt.unknown || got.NotReached != tt.node.NotReached || (got.Digest != "") != tt.differs || (len(got.Changes) > 0) != tt.differs {
			t.Errorf("%s: %+v", tt.name, got)
		}
	}
}
