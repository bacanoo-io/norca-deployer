// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// posted records what the notifier posts, by the host of the URL, without a network.
type posted struct {
	mu     sync.Mutex
	bodies map[string][]string
}

func (p *posted) RoundTrip(r *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(r.Body)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.bodies[r.URL.Host] = append(p.bodies[r.URL.Host], string(body))
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
}

// take returns what was posted to a host since the last call.
func (p *posted) take(host string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	res := p.bodies[host]
	delete(p.bodies, host)
	return res
}

// nodeDaemon is a daemon with a check of the nodes, whose notification "all" goes to
// the host all.
func nodeDaemon(check func(context.Context) (NodeCheckResult, error), more ...config.GitOpsNotification) (*Daemon, *posted) {
	d := NewDaemon(DaemonConfig{ListenAddr: "127.0.0.1:0", NodeCheck: check, NodeCheckEvery: 40 * time.Minute, // not the default
		Notifications: append([]config.GitOpsNotification{{Name: "all", URL: "https://all/x"}}, more...)})
	p := &posted{bodies: map[string][]string{}}
	d.notifier.client = &http.Client{Transport: p}
	return d, p
}

func metricsText(d *Daemon) string {
	var b bytes.Buffer
	d.metrics.Write(&b)
	return b.String()
}

// nodeLines are the metrics of the nodes, without the comments.
func nodeLines(d *Daemon) []string {
	var res []string
	for line := range strings.Lines(metricsText(d)) {
		if !strings.HasPrefix(line, "#") && !strings.HasPrefix(line, metricPrefix) {
			res = append(res, strings.TrimSpace(line))
		}
	}
	return res
}

func same(name string) CheckedNode { return CheckedNode{Name: name} }
func gone(name string) CheckedNode {
	return CheckedNode{Name: name, Unknown: "connection refused", NotReached: true}
}
func unread(name string) CheckedNode {
	return CheckedNode{Name: name, Unknown: "the probe of the node failed"}
}
func restartOpen(name string) CheckedNode {
	return CheckedNode{Name: name, Changes: []string{"the agent restarts: an earlier apply left a restart open"}, Digest: "restart", RestartOpen: true}
}
func differs(name, digest string) CheckedNode {
	return CheckedNode{Name: name, Changes: []string{"update /etc/norca.d/norca.hcl"}, Digest: digest}
}

// An event tells each change of the nodes that differ, once, and that none does any more.
// A node that is not reached keeps what the last comparison found, so it makes no event
// when it goes and none when it comes back as it was.
func TestNodeCheck_Transitions(t *testing.T) {
	type step struct {
		nodes []CheckedNode
		// event is the summary of the one that is sent, "" for none, and drifted are
		// the nodes that it names.
		event   string
		drifted []string
	}
	const back = "no node differs from the plan any more"
	for _, tt := range []struct {
		name  string
		steps []step
	}{
		{"all is well from the start", []step{
			{[]CheckedNode{same("a"), same("b")}, "", nil},
			{[]CheckedNode{same("a"), same("b")}, "", nil}}},
		{"a node differs, stays, and is well again", []step{
			{[]CheckedNode{same("a"), same("b")}, "", nil},
			{[]CheckedNode{differs("a", "1"), same("b")}, "1 of 2 nodes differs from the plan", []string{"a"}},
			{[]CheckedNode{differs("a", "1"), same("b")}, "", nil},
			{[]CheckedNode{same("a"), same("b")}, back, nil},
			{[]CheckedNode{same("a"), same("b")}, "", nil}}},
		{"it differs at the start", []step{
			{[]CheckedNode{differs("a", "1"), same("b")}, "1 of 2 nodes differs from the plan", []string{"a"}}}},
		{"it differs in another way", []step{
			{[]CheckedNode{differs("a", "1")}, "1 of 1 node differs from the plan", []string{"a"}},
			{[]CheckedNode{differs("a", "2")}, "1 of 1 node differs from the plan", []string{"a"}}}},
		{"one more, and one less", []step{
			{[]CheckedNode{differs("a", "1"), same("b")}, "1 of 2 nodes differs from the plan", []string{"a"}},
			{[]CheckedNode{differs("a", "1"), differs("b", "1")}, "2 of 2 nodes differ from the plan", []string{"a", "b"}},
			{[]CheckedNode{same("a"), differs("b", "1")}, "1 of 2 nodes differs from the plan", []string{"b"}}}},
		{"a node that is well is away for one check", []step{
			{[]CheckedNode{same("a"), same("b")}, "", nil},
			{[]CheckedNode{gone("a"), same("b")}, "", nil},
			{[]CheckedNode{same("a"), same("b")}, "", nil}}},
		{"a node that differs is away for one check", []step{
			{[]CheckedNode{differs("a", "1"), same("b")}, "1 of 2 nodes differs from the plan", []string{"a"}},
			{[]CheckedNode{gone("a"), same("b")}, "", nil},
			{[]CheckedNode{differs("a", "1"), same("b")}, "", nil}}},
		{"it comes back in another state", []step{
			{[]CheckedNode{same("a"), same("b")}, "", nil},
			{[]CheckedNode{gone("a"), same("b")}, "", nil},
			{[]CheckedNode{differs("a", "1"), same("b")}, "1 of 2 nodes differs from the plan", []string{"a"}},
			{[]CheckedNode{gone("a"), same("b")}, "", nil},
			{[]CheckedNode{same("a"), same("b")}, back, nil}}},
		{"another node changes while one that differs is away", []step{
			{[]CheckedNode{differs("a", "1"), same("b")}, "1 of 2 nodes differs from the plan", []string{"a"}},
			{[]CheckedNode{gone("a"), differs("b", "1")}, "2 of 2 nodes differ from the plan, 1 of 2 was not reached", []string{"a", "b"}}}},
		{"well again, but nobody knows it of all", []step{
			{[]CheckedNode{differs("a", "1"), same("b")}, "1 of 2 nodes differs from the plan", []string{"a"}},
			{[]CheckedNode{same("a"), gone("b")}, back + ", 1 of 2 was not reached", nil}}},
		{"not reached and not compared", []step{
			{[]CheckedNode{differs("a", "1"), gone("b"), unread("c"), unread("d")},
				"1 of 4 nodes differs from the plan, 1 of 4 was not reached, 2 of 4 were not compared", []string{"a"}},
			{[]CheckedNode{unread("a"), unread("b"), gone("c"), same("d")}, "", nil}}},
		{"an apply runs during one check", []step{
			{[]CheckedNode{same("a"), same("b")}, "", nil},
			{[]CheckedNode{restartOpen("a"), restartOpen("b")}, "", nil},
			{[]CheckedNode{same("a"), same("b")}, "", nil},
			{[]CheckedNode{restartOpen("a"), same("b")}, "", nil}}},
		{"a restart stays open", []step{
			{[]CheckedNode{restartOpen("a"), same("b")}, "", nil},
			{[]CheckedNode{restartOpen("a"), same("b")}, "1 of 2 nodes differs from the plan", []string{"a"}},
			{[]CheckedNode{restartOpen("a"), same("b")}, "", nil},
			{[]CheckedNode{same("a"), same("b")}, back, nil}}},
		{"a restart is open before and after the node is away", []step{
			{[]CheckedNode{restartOpen("a"), same("b")}, "", nil},
			{[]CheckedNode{gone("a"), same("b")}, "", nil},
			{[]CheckedNode{restartOpen("a"), same("b")}, "1 of 2 nodes differs from the plan", []string{"a"}}}},
		{"an apply repairs a node during a check", []step{
			{[]CheckedNode{differs("a", "1"), same("b")}, "1 of 2 nodes differs from the plan", []string{"a"}},
			{[]CheckedNode{restartOpen("a"), same("b")}, "", nil},
			{[]CheckedNode{same("a"), same("b")}, back, nil}}},
		{"a node is well again while an apply runs on another", []step{
			{[]CheckedNode{differs("a", "1"), same("b")}, "1 of 2 nodes differs from the plan", []string{"a"}},
			{[]CheckedNode{same("a"), restartOpen("b")}, back + ", 1 of 2 has an open restart", nil}}},
		{"never reached", []step{
			{[]CheckedNode{gone("a"), gone("b")}, "", nil},
			{[]CheckedNode{gone("a"), gone("b")}, "", nil}}},
		{"a node that differed left the cluster", []step{
			{[]CheckedNode{differs("a", "1"), same("b")}, "1 of 2 nodes differs from the plan", []string{"a"}},
			{[]CheckedNode{same("b")}, back, nil}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				i := 0
				d, sent := nodeDaemon(func(context.Context) (NodeCheckResult, error) {
					return NodeCheckResult{Nodes: tt.steps[i].nodes}, nil
				})
				for i = range tt.steps {
					d.nodes.pass(t.Context())
					synctest.Wait()
					step, got := tt.steps[i], sent.take("all")
					if step.event == "" {
						if len(got) != 0 {
							t.Fatalf("check %d: %s", i+1, got)
						}
						continue
					}
					if len(got) != 1 {
						t.Fatalf("check %d: %d events, want one: %s", i+1, len(got), got)
					}
					var note Notification
					if err := json.Unmarshal([]byte(got[0]), &note); err != nil {
						t.Fatal(err)
					}
					var names []string
					for _, n := range note.Nodes.Drifted {
						names = append(names, n.Node)
					}
					if note.Event != "node-drifted" || note.Binding != "" || note.Summary != step.event || !slices.Equal(names, step.drifted) || note.Nodes.DriftedCount != len(names) {
						t.Errorf("check %d: %s, want %q %q", i+1, got[0], step.event, step.drifted)
					}
				}
			})
		})
	}
}

// A check runs when the daemon starts and then the interval after the end of the one before,
// however long that took: none starts while one runs, and none is made up for.
func TestNodeCheck_NoOverlap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var mu sync.Mutex
		var starts []time.Duration
		var running atomic.Int32
		d, _ := nodeDaemon(func(context.Context) (NodeCheckResult, error) {
			mu.Lock()
			starts = append(starts, time.Since(start))
			mu.Unlock()
			if running.Add(1) != 1 {
				t.Error("two checks at once")
			}
			time.Sleep(150 * time.Minute) // longer than three intervals
			running.Add(-1)
			return NodeCheckResult{Nodes: []CheckedNode{same("a")}}, nil
		})
		d.startMaintenance()
		time.Sleep(9 * time.Hour)
		if err := d.Shutdown(t.Context()); err != nil {
			t.Error(err)
		}
		if want := []time.Duration{0, 190 * time.Minute, 380 * time.Minute}; !slices.Equal(starts, want) {
			t.Errorf("the checks started after %v, want %v", starts, want)
		}
		for _, e := range d.logger.All() {
			if e.DurationMs != (150 * time.Minute).Milliseconds() {
				t.Errorf("duration %d ms", e.DurationMs)
			}
		}
	})
}

// The check and the maintenance have loops of their own: a check that takes hours holds up
// nothing.
func TestNodeCheck_BesideTheMaintenance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var passes atomic.Int32
		d := NewDaemon(DaemonConfig{ListenAddr: "127.0.0.1:0", MaintainEvery: time.Hour, NodeCheckEvery: time.Hour,
			Maintain:  func(context.Context) (string, error) { passes.Add(1); return "", nil },
			NodeCheck: func(ctx context.Context) (NodeCheckResult, error) { <-ctx.Done(); return NodeCheckResult{}, ctx.Err() },
		})
		d.startMaintenance()
		time.Sleep(5*time.Hour + time.Minute)
		if n := passes.Load(); n != 6 {
			t.Errorf("%d passes of the maintenance", n)
		}
		if err := d.Shutdown(t.Context()); err != nil {
			t.Error(err)
		}
	})
}

// Shutdown ends a check in the middle, at once, and what it says then is nothing: no event,
// no entry and no failure. No check starts after it.
func TestNodeCheck_Shutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		d, sent := nodeDaemon(func(ctx context.Context) (NodeCheckResult, error) {
			if calls.Add(1) == 1 {
				return NodeCheckResult{Nodes: []CheckedNode{same("a")}}, nil
			}
			<-ctx.Done()
			return NodeCheckResult{Nodes: []CheckedNode{differs("a", "1")}}, nil
		})
		d.startMaintenance()
		time.Sleep(90 * time.Minute)
		start, before := time.Now(), nodeLines(d)
		if err := d.Shutdown(t.Context()); err != nil {
			t.Error(err)
		}
		if took := time.Since(start); took != 0 {
			t.Errorf("the end took %s", took)
		}
		d.startMaintenance()
		time.Sleep(3 * time.Hour)
		if n := calls.Load(); n != 2 {
			t.Errorf("%d checks", n)
		}
		if got := sent.take("all"); len(got) != 0 || len(d.logger.All()) != 1 || !slices.Equal(nodeLines(d), before) {
			t.Errorf("a check that was cut says something: %s, %+v, %q", got, d.logger.All(), nodeLines(d))
		}
	})
}

// A check that fails is visible: an entry with the error, and a counter. What the checks
// before it found stays, and it is no event.
func TestNodeCheck_Failure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var fail bool
		d, sent := nodeDaemon(func(context.Context) (NodeCheckResult, error) {
			time.Sleep(time.Second)
			if fail {
				return NodeCheckResult{}, errors.New("no master key")
			}
			return NodeCheckResult{Nodes: []CheckedNode{differs("a", "1"), same("b")}}, nil
		})
		run := func(failing bool) {
			fail = failing
			d.nodes.pass(t.Context())
			synctest.Wait()
		}
		counters := []string{`norca_deployer_node_checks_total{result="error"} 0`, `norca_deployer_node_checks_total{result="ok"} 0`}
		if got := nodeLines(d); !slices.Equal(got, counters) {
			t.Errorf("before the first check: %q", got)
		}
		// A number of nodes would be made up here.
		run(true)
		counters[0] = `norca_deployer_node_checks_total{result="error"} 1`
		if got := nodeLines(d); !slices.Equal(got, counters) {
			t.Errorf("after a first check that failed: %q", got)
		}
		if e := d.logger.All()[0]; e.Phase != "FAILED" || e.Trigger != "node-check" || e.Error != "no master key" || e.DurationMs != 1000 || !strings.Contains(e.Details, "not compared") {
			t.Errorf("%+v", e)
		}
		run(false)
		sent.take("all")
		run(true)
		want := []string{`norca_deployer_node_checks_total{result="error"} 2`, `norca_deployer_node_checks_total{result="ok"} 1`,
			"norca_deployer_nodes_drifted 1", "norca_deployer_nodes_not_compared 0", "norca_deployer_nodes_unreachable 0"}
		if got := nodeLines(d); !slices.Equal(got, want) {
			t.Errorf("%q, want %q", got, want)
		}
		run(false)
		if got := sent.take("all"); len(got) != 0 {
			t.Errorf("an event after a failure between two equal checks: %s", got)
		}
	})
}

// A node that was not reached and one that was reached and not compared to the end have a
// gauge each: one node without its address can leave a whole datacenter not compared, and
// that is no outage.
func TestNodeCheck_Gauges(t *testing.T) {
	d, _ := nodeDaemon(func(context.Context) (NodeCheckResult, error) {
		return NodeCheckResult{Nodes: []CheckedNode{same("a"), gone("b"), unread("c"), unread("d"), differs("e", "1")}}, nil
	})
	d.nodes.pass(t.Context())
	want := []string{"norca_deployer_nodes_drifted 1", "norca_deployer_nodes_not_compared 2", "norca_deployer_nodes_unreachable 1"}
	if got := nodeLines(d)[2:]; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}

// A node that differs and is away then still differs, as far as anybody knows: the gauge and
// the entry say so as the event does, or an alert would end without a repair.
func TestNodeCheck_DiffersAndAway(t *testing.T) {
	var nodes []CheckedNode
	d, _ := nodeDaemon(func(context.Context) (NodeCheckResult, error) { return NodeCheckResult{Nodes: nodes}, nil })
	for _, tt := range []struct {
		nodes   []CheckedNode
		drifted string
		entry   string
	}{
		{[]CheckedNode{differs("a", "1"), same("b")}, "1",
			"2 nodes compared with the plan, for the first time since the start: 1 differs. Differs: a (update /etc/norca.d/norca.hcl)"},
		{[]CheckedNode{gone("a"), same("b")}, "1",
			"2 nodes compared with the plan: 1 differs, 1 not reached. Differs: a (update /etc/norca.d/norca.hcl). Not reached: a (connection refused)"},
		{[]CheckedNode{unread("a"), gone("b")}, "1",
			"2 nodes compared with the plan: 1 differs, 1 not reached, 1 not compared. Differs: a (update /etc/norca.d/norca.hcl). " +
				"Not reached: b (connection refused). Not compared: a (the probe of the node failed)"},
		{[]CheckedNode{same("a"), gone("b")}, "0",
			"2 nodes compared with the plan: none known to differ, 1 not reached. Not reached: b (connection refused)"},
	} {
		nodes = tt.nodes
		d.nodes.pass(t.Context())
		entries := d.logger.All()
		if got := entries[len(entries)-1].Details; got != tt.entry {
			t.Errorf("entry %s\nwant  %s", got, tt.entry)
		}
		if got := nodeLines(d)[2]; got != "norca_deployer_nodes_drifted "+tt.drifted {
			t.Errorf("%s: %s", tt.entry, got)
		}
	}
}

// The first comparison since the start says that it is the first: what the daemon knew
// before is gone, so a node that is well again now makes no event.
func TestNodeCheck_First(t *testing.T) {
	var fail error
	d, _ := nodeDaemon(func(context.Context) (NodeCheckResult, error) {
		return NodeCheckResult{Nodes: []CheckedNode{same("a")}}, fail
	})
	for i, want := range []string{"The nodes were not compared with the plan",
		"1 node compared with the plan, for the first time since the start: none differs", "1 node compared with the plan: none differs"} {
		if fail = nil; i == 0 {
			fail = errors.New("no plan")
		}
		d.nodes.pass(t.Context())
		if got := d.logger.All()[i].Details; got != want {
			t.Errorf("check %d: %s, want %s", i+1, got, want)
		}
	}
}

// A node that was away was not compared, so that is its first time when it is back. A check that
// compares none is the first one of nobody.
func TestNodeCheck_FirstOfEachNode(t *testing.T) {
	var nodes []CheckedNode
	d, _ := nodeDaemon(func(context.Context) (NodeCheckResult, error) { return NodeCheckResult{Nodes: nodes}, nil })
	for i, tt := range []struct {
		nodes []CheckedNode
		want  string
	}{
		{[]CheckedNode{gone("a"), unread("b"), gone("c")}, "3 nodes compared with the plan: none known to differ, 2 not reached, 1 not compared. "},
		{[]CheckedNode{restartOpen("a"), gone("b"), gone("c")}, "3 nodes compared with the plan, 1 of them for the first time since the start: none known to differ, 2 not reached, 1 with an open restart. "},
		{[]CheckedNode{gone("a"), gone("b"), gone("c")}, "3 nodes compared with the plan: none known to differ, 3 not reached. "},
		{[]CheckedNode{same("a"), differs("b", "1"), same("c")}, "3 nodes compared with the plan, 2 of them for the first time since the start: 1 differs. "},
		{[]CheckedNode{same("a"), same("b"), same("c")}, "3 nodes compared with the plan: none differs"},
		{[]CheckedNode{same("d")}, "1 node compared with the plan, for the first time since the start: none differs"},
	} {
		nodes = tt.nodes
		d.nodes.pass(t.Context())
		if got := d.logger.All()[i].Details; !strings.HasPrefix(got, tt.want) {
			t.Errorf("check %d: %s\nwant %s", i+1, got, tt.want)
		}
	}
}

// A check that was overtaken by a change of the files that it read is neither a result nor a
// failure: an entry says it, and all that was known stays.
func TestNodeCheck_Void(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var res NodeCheckResult
		d, sent := nodeDaemon(func(context.Context) (NodeCheckResult, error) { return res, nil })
		run := func(r NodeCheckResult, want string) {
			t.Helper()
			res = r
			d.nodes.pass(t.Context())
			synctest.Wait()
			entries := d.logger.All()
			if e := entries[len(entries)-1]; e.Details != want || e.Phase != PhaseNodes || e.Trigger != "node-check" || e.Error != "" {
				t.Errorf("%+v\nwant %s", e, want)
			}
		}
		void := NodeCheckResult{Void: "certs/ca.pem changed\npassword=hunter22222"}
		const said = "The nodes were not compared with the plan: certs/ca.pem changed password: [REDACTED]"
		run(void, said)
		run(NodeCheckResult{Nodes: []CheckedNode{differs("a", "1"), same("b")}},
			"2 nodes compared with the plan, for the first time since the start: 1 differs. Differs: a (update /etc/norca.d/norca.hcl)")
		if got := sent.take("all"); len(got) != 1 {
			t.Fatalf("events %q", got)
		}
		before := nodeLines(d)
		run(void, said)
		if after := nodeLines(d); !slices.Equal(before, after) {
			t.Errorf("metrics %q, before %q", after, before)
		}
		run(NodeCheckResult{Nodes: []CheckedNode{gone("a"), same("b")}},
			"2 nodes compared with the plan: 1 differs, 1 not reached. Differs: a (update /etc/norca.d/norca.hcl). Not reached: a (connection refused)")
		if got := sent.take("all"); len(got) != 0 {
			t.Errorf("events %q", got)
		}
	})
}

// A node with nothing but an open restart is not called well, and does not count before the
// next check finds it too.
func TestNodeCheck_RestartOpen(t *testing.T) {
	d, _ := nodeDaemon(func(context.Context) (NodeCheckResult, error) {
		return NodeCheckResult{Nodes: []CheckedNode{same("a"), restartOpen("b")}}, nil
	})
	for i, want := range []string{
		"2 nodes compared with the plan, for the first time since the start: none known to differ, 1 with an open restart. " +
			"An open restart, as while an apply runs, counts when the next check finds it too: b",
		"2 nodes compared with the plan: 1 differs. Differs: b (the agent restarts: an earlier apply left a restart open)",
		"2 nodes compared with the plan: 1 differs. Differs: b (the agent restarts: an earlier apply left a restart open)",
	} {
		d.nodes.pass(t.Context())
		if got := d.logger.All()[i].Details; got != want {
			t.Errorf("entry %s\nwant  %s", got, want)
		}
		if got := nodeLines(d)[2]; got != fmt.Sprintf("norca_deployer_nodes_drifted %d", min(i, 1)) {
			t.Errorf("check %d: %s", i+1, got)
		}
	}
}

// A node with an open restart that is away now is named once, as one that is away.
func TestNodeCheck_RestartOpenAndAway(t *testing.T) {
	nodes := []CheckedNode{same("a"), restartOpen("b"), restartOpen("c")}
	d, _ := nodeDaemon(func(context.Context) (NodeCheckResult, error) { return NodeCheckResult{Nodes: nodes}, nil })
	d.nodes.pass(t.Context())
	nodes = []CheckedNode{same("a"), gone("b"), unread("c")}
	d.nodes.pass(t.Context())
	const want = "3 nodes compared with the plan: none known to differ, 1 not reached, 1 not compared. " +
		"Not reached: b (connection refused). Not compared: c (the probe of the node failed)"
	if got := d.logger.All()[1].Details; got != want {
		t.Errorf("entry %s\nwant  %s", got, want)
	}
	// A third one has an open restart: the list has only that one.
	nodes = []CheckedNode{restartOpen("a"), gone("b"), unread("c")}
	d.nodes.pass(t.Context())
	if got := d.logger.All()[2].Details; !strings.HasSuffix(got, ", 1 with an open restart. Not reached: b (connection refused). Not compared: c (the probe of the node failed). "+
		"An open restart, as while an apply runs, counts when the next check finds it too: a") {
		t.Errorf("entry %s", got)
	}
}

// The certificates: one series for each installed node and each file here, never one that
// was. A node that is not reached keeps its end.
func TestNodeCheck_Certificates(t *testing.T) {
	end := func(days int) time.Time { return time.Unix(1_800_000_000, 0).Add(time.Duration(days) * 24 * time.Hour) }
	with := func(n CheckedNode, days int) CheckedNode { n.CertEnd = end(days); return n }
	const name = "norca_deployer_certificate_expiry_timestamp_seconds"
	var res NodeCheckResult
	d, _ := nodeDaemon(func(context.Context) (NodeCheckResult, error) { return res, nil })
	for i, tt := range []struct {
		res  NodeCheckResult
		want map[string]int
	}{
		{NodeCheckResult{Nodes: []CheckedNode{with(same("a"), 1), with(same(`b"\`), 2), same("c")}, Certificates: map[string]time.Time{"cluster_ca": end(3), "local/cli.pem": end(4)}},
			map[string]int{"cluster_ca": 3, "local/cli.pem": 4, "node/a": 1, `node/b\"\\`: 2}},
		{NodeCheckResult{Nodes: []CheckedNode{gone("a"), with(gone(`b"\`), 5), with(same("c"), 6)}, Certificates: map[string]time.Time{"cluster_ca": end(3)}},
			map[string]int{"cluster_ca": 3, "node/a": 1, `node/b\"\\`: 5, "node/c": 6}},
		{NodeCheckResult{Nodes: []CheckedNode{gone("a"), with(restartOpen("c"), 7)}}, map[string]int{"node/a": 1, "node/c": 7}},
		{NodeCheckResult{Nodes: []CheckedNode{gone("a"), same("c")}}, map[string]int{"node/a": 1}},
		{NodeCheckResult{Nodes: []CheckedNode{same("c")}}, nil},
	} {
		res = tt.res
		d.nodes.pass(t.Context())
		var want []string
		for _, label := range sortedKeys(tt.want) {
			want = append(want, fmt.Sprintf(`%s{certificate="%s"} %s`, name, label, number(float64(end(tt.want[label]).Unix()))))
		}
		got := slices.DeleteFunc(nodeLines(d), func(l string) bool { return !strings.HasPrefix(l, name) })
		if !slices.Equal(got, want) {
			t.Errorf("check %d: %q, want %q", i+1, got, want)
		}
	}
}

// A daemon without the check says nothing of nodes: no series, no comment of one, no
// entry.
func TestNodeCheck_Off(t *testing.T) {
	d := NewDaemon(DaemonConfig{ListenAddr: "127.0.0.1:0"})
	d.startMaintenance()
	if err := d.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if text := metricsText(d); strings.Contains(text, "node") || strings.Contains(text, "certificate") || len(d.logger.All()) != 0 {
		t.Errorf("entries %+v, metrics\n%s", d.logger.All(), text)
	}
}

// The event belongs to no binding.
func TestNodeCheck_Filters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, sent := nodeDaemon(func(context.Context) (NodeCheckResult, error) {
			return NodeCheckResult{Nodes: []CheckedNode{differs("a", "1")}}, nil
		}, config.GitOpsNotification{Name: "shop", URL: "https://shop/x", Bindings: []string{"shop"}},
			config.GitOpsNotification{Name: "nodes", URL: "https://nodes/x", Events: []string{config.NotifyNodeDrifted}, Format: config.NotificationFormatSlack},
			config.GitOpsNotification{Name: "drifted", URL: "https://drifted/x", Events: []string{config.NotifyDrifted}})
		d.nodes.pass(t.Context())
		synctest.Wait()
		for host, want := range map[string]int{"all": 1, "nodes": 1, "shop": 0, "drifted": 0} {
			got := sent.take(host)
			if len(got) != want {
				t.Errorf("%s got %d events, want %d", host, len(got), want)
			}
			if host == "nodes" && !slices.Equal(got, []string{`{"text":"[node-drifted] 1 of 1 node differs from the plan\n- a: update /etc/norca.d/norca.hcl"}`}) {
				t.Errorf("text %s", got)
			}
		}
	})
}

// A node that differed and is not reached when another one changes is in both lists of the
// event, and so is one that was not compared.
func TestNodeCheck_InBothLists(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		nodes := []CheckedNode{differs("a", "1"), differs("b", "1"), same("c")}
		d, sent := nodeDaemon(func(context.Context) (NodeCheckResult, error) { return NodeCheckResult{Nodes: nodes}, nil })
		d.nodes.pass(t.Context())
		synctest.Wait()
		sent.take("all")
		nodes = []CheckedNode{gone("a"), unread("b"), differs("c", "1")}
		d.nodes.pass(t.Context())
		synctest.Wait()
		var note Notification
		if err := json.Unmarshal([]byte(sent.take("all")[0]), &note); err != nil {
			t.Fatal(err)
		}
		n := note.Nodes
		if n.DriftedCount != 3 || len(n.Drifted) != 3 || n.Drifted[0].Node != "a" || n.Drifted[1].Node != "b" || len(n.Drifted[0].Changes) != 1 ||
			!slices.Equal(n.Unreachable, []string{"a"}) || !slices.Equal(n.NotCompared, []string{"b"}) {
			t.Errorf("%+v", n)
		}
	})
}

// The metrics and the log are read while checks run (for the race detector).
func TestNodeCheck_ReadDuringChecks(t *testing.T) {
	var fails bool
	d, _ := nodeDaemon(func(context.Context) (NodeCheckResult, error) {
		if fails = !fails; fails {
			return NodeCheckResult{}, errors.New("no plan")
		}
		return NodeCheckResult{Nodes: []CheckedNode{differs("a", "1")}, Certificates: map[string]time.Time{"cluster_ca": time.Unix(1, 0)}}, nil
	})
	var readers sync.WaitGroup
	ctx, cancel := context.WithCancel(t.Context())
	for range 2 {
		readers.Go(func() {
			for ctx.Err() == nil {
				metricsText(d)
				d.logger.All()
			}
		})
	}
	for range 200 {
		d.nodes.pass(t.Context())
	}
	cancel()
	readers.Wait()
	if got := nodeLines(d)[:2]; !slices.Equal(got, []string{`norca_deployer_node_checks_total{result="error"} 100`, `norca_deployer_node_checks_total{result="ok"} 100`}) {
		t.Errorf("%q", got)
	}
	d.notifier.Wait(t.Context())
}

// Ten thousand nodes that differ make an event and an entry of twenty names and a number,
// and so do as many that are not reached. Long texts are cut.
func TestNodeCheck_ManyNodes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var res NodeCheckResult
		for i := range 10_000 {
			n := differs(fmt.Sprintf("drift-%05d", i), "1")
			for j := range 100 {
				n.Changes = append(n.Changes, fmt.Sprintf("update /opt/%d%s", j, strings.Repeat("x", 1000)))
			}
			res.Nodes = append(res.Nodes, n)
			u := gone(fmt.Sprintf("away-%05d", i))
			u.Unknown += strings.Repeat("y", 10_000)
			res.Nodes = append(res.Nodes, u)
			u = unread(fmt.Sprintf("part-%05d", i))
			u.Unknown += strings.Repeat("y", 10_000)
			res.Nodes = append(res.Nodes, u)
			res.Notes = append(res.Notes, "note "+strings.Repeat("z", 10_000))
		}
		d, sent := nodeDaemon(func(context.Context) (NodeCheckResult, error) { return res, nil },
			config.GitOpsNotification{Name: "text", URL: "https://text/x", Format: config.NotificationFormatSlack})
		d.nodes.pass(t.Context())
		synctest.Wait()
		body := sent.take("all")[0]
		var note Notification
		if err := json.Unmarshal([]byte(body), &note); err != nil {
			t.Fatal(err)
		}
		n := note.Nodes
		if n.Checked != 30_000 || n.DriftedCount != 10_000 || len(n.Drifted) != 20 || n.UnreachableCount != 10_000 || len(n.Unreachable) != 20 || n.NotComparedCount != 10_000 || len(n.NotCompared) != 20 ||
			len(n.Drifted[0].Changes) != 5 || n.Drifted[0].MoreChanges != 96 || len(body) > 40_000 {
			t.Errorf("%d bytes: %.3000s", len(body), body)
		}
		if text := sent.take("text")[0]; !strings.Contains(text, `, and 96 more\n`) || !strings.HasSuffix(text, `\n- and 9980 more"}`) || len(text) > 40_000 {
			t.Errorf("%d bytes: ...%s", len(text), text[max(0, len(text)-200):])
		}
		e := d.logger.All()[0]
		if strings.Count(e.Details, "drift-") != 20 || strings.Count(e.Details, "away-") != 20 || strings.Count(e.Details, "part-") != 20 || strings.Count(e.Details, ", and 9980 more") != 3 || len(e.Details) > 60_000 {
			t.Errorf("%d bytes: %.3000s", len(e.Details), e.Details)
		}
	})
}

// The entry of a check, which gitops logs prints on one line.
func TestNodeCheck_Entry(t *testing.T) {
	for _, tt := range []struct {
		name string
		res  NodeCheckResult
		want string
	}{
		{"all is well", NodeCheckResult{Nodes: []CheckedNode{same("a"), same("b")}}, "2 nodes compared with the plan, for the first time since the start: none differs"},
		{"one node", NodeCheckResult{Nodes: []CheckedNode{same("a")}}, "1 node compared with the plan, for the first time since the start: none differs"},
		{"some differ", NodeCheckResult{Nodes: []CheckedNode{same("a"), {Name: "b", Changes: []string{"update /x", "the agent restarts: the configuration changes"}, Digest: "1"}, gone("c"), unread("d")},
			Notes: []string{"new host key of 10.0.0.9: SHA256:abc"}},
			"4 nodes compared with the plan, 2 of them for the first time since the start: 1 differs, 1 not reached, 1 not compared. Differs: b (update /x; the agent restarts: the configuration changes). " +
				"Not reached: c (connection refused). Not compared: d (the probe of the node failed). Note: new host key of 10.0.0.9: SHA256:abc"},
		{"none is reached", NodeCheckResult{Nodes: []CheckedNode{gone("a")}},
			"1 node compared with the plan: none known to differ, 1 not reached. Not reached: a (connection refused)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, _ := nodeDaemon(func(context.Context) (NodeCheckResult, error) { return tt.res, nil })
			d.nodes.pass(t.Context())
			e := d.logger.All()[0]
			if e.Phase != "NODES" || e.Trigger != "node-check" || e.BindingName != "" || e.Error != "" || e.Details != tt.want {
				t.Errorf("%+v\nwant %s", e, tt.want)
			}
		})
	}
}

// The text of a node is redacted before it is cut: of a secret over the cut its beginning
// would stay.
func TestNodeCheck_SecretOverTheCut(t *testing.T) {
	const secret = "Zq7Mark0123456789"
	over := func(limit int, head string) string {
		return strings.Repeat("x", limit-len(head)-7) + head + secret
	}
	for _, head := range []string{"://bob:", "token="} {
		tail := "@host/"
		d, sent := nodeDaemon(func(context.Context) (NodeCheckResult, error) {
			return NodeCheckResult{Nodes: []CheckedNode{
				{Name: "a", Digest: "1", Changes: []string{over(maxChangeBytes, head) + tail}},
				{Name: "b", Unknown: over(maxReasonBytes, head) + tail},
			}, Notes: []string{over(maxReasonBytes, head) + tail}}, nil
		}, config.GitOpsNotification{Name: "ops", URL: "https://ops.example/x"})
		d.nodes.pass(t.Context())
		d.nodes.check = func(context.Context) (NodeCheckResult, error) {
			return NodeCheckResult{}, errors.New(over(maxMessageBytes, head) + tail)
		}
		d.nodes.pass(t.Context())
		d.notifier.Wait(t.Context())
		events := sent.take("ops.example")
		if len(events) != 1 || len(d.logger.All()) != 2 {
			t.Fatalf("%d events, %d entries", len(events), len(d.logger.All()))
		}
		for _, text := range append(events, d.logger.All()[0].Details, d.logger.All()[1].Error) {
			if i := strings.Index(text, "Zq7"); i >= 0 {
				t.Errorf("%s: the beginning of a secret stays: ...%s", head, text[max(0, i-20):min(len(text), i+30)])
			}
		}
	}
}
