// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const (
	serverS1 = "10.0.0.1"
	serverS2 = "10.0.0.2"
	serverS3 = "10.0.0.3"
	clientC1 = "10.0.0.4"
)

// dyingConn is a connection that breaks at a question, and has no answer from then on.
type dyingConn struct {
	connector.Connector
	at   func(question string) bool
	dead atomic.Bool
}

func (d *dyingConn) broken(question string) error {
	if d.dead.Load() || d.at(question) {
		d.dead.Store(true)
		return errors.New("connection lost") // as SFTP says it, which does not tell it from another fault
	}
	return nil
}

func (d *dyingConn) ExecuteCommand(cmd string) (string, error) {
	if d.broken(cmd) != nil {
		return "", fmt.Errorf("the connection broke: %w", io.EOF)
	}
	return d.Connector.ExecuteCommand(cmd)
}

func (d *dyingConn) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	if err := d.broken(dest); err != nil {
		return err
	}
	return d.Connector.CopyFile(src, dest, mode)
}

func (d *dyingConn) ReadFile(path string) ([]byte, error) {
	if err := d.broken(path); err != nil {
		return nil, err
	}
	return d.Connector.ReadFile(path)
}

func (d *dyingConn) FileExists(path string) (bool, error) {
	if err := d.broken(path); err != nil {
		return false, err
	}
	return d.Connector.FileExists(path)
}

// diesAt lets the connections of hosts break at a question.
func (c *readCluster) diesAt(at func(question string) bool, hosts ...string) {
	c.wrap = func(host string, conn connector.Connector) connector.Connector {
		if !slices.Contains(hosts, host) {
			return conn
		}
		return &dyingConn{Connector: conn, at: at}
	}
}

// noLeader lets a server know of no leader.
func noLeader(h *previewHost) {
	answerFirst(h, func(cmd string) (string, error, bool) {
		return answer200 + `""`, nil, strings.Contains(cmd, "/v1/status/leader")
	})
}

// noService stops the service of a host. Its API answers all the same.
func noService(h *previewHost) {
	answerFirst(h, func(cmd string) (string, error, bool) {
		return "", errors.New("exit status 3"), strings.HasPrefix(cmd, "systemctl is-active --quiet norca")
	})
}

// A client is repaired while a server does not answer, when most servers answer and one of them
// knows a leader. Else, and for each run about a server, the run stops as before. A plan refuses
// what the apply refuses, with its words.
func TestLimit_SilentServer(t *testing.T) {
	const s2Silent = "the server s2 does not answer, and the run goes on without it, as 2 of 3 servers answer and the cluster has a leader: "
	gone := func(hosts ...string) func(*testing.T, *readCluster) {
		return func(_ *testing.T, c *readCluster) {
			for _, host := range hosts {
				c.hosts[host] = nil
			}
		}
	}
	// released gives the plan a release that can be compared with that of the servers.
	released := func(t *testing.T, c *readCluster, release string, versions map[string]string) {
		for host, version := range versions {
			runVersion(c.hosts[host], version)
		}
		c.downloads(t)
		c.plan.Release.Version = release
	}
	has := func(text string) func(string) bool { return func(q string) bool { return strings.Contains(q, text) } }
	readsCA := func(q string) bool { return strings.HasSuffix(q, "/ca.pem") } // and not a command that names it
	dies := func(at func(string) bool, hosts ...string) func(*testing.T, *readCluster) {
		return func(t *testing.T, c *readCluster) {
			released(t, c, "v0.2.0", map[string]string{serverS1: "0.2.0", serverS2: "0.2.0", serverS3: "0.2.0"})
			c.diesAt(at, hosts...)
		}
	}
	for _, tt := range []struct {
		name  string
		limit []string // c1 without one
		plan  string   // threeServersPlan without one
		set   func(t *testing.T, c *readCluster)
		// err are the parts of the error although --yes is given. Without it the run goes on.
		err []string
		// withoutYes are the parts of the error without --yes, when they are not those of err.
		withoutYes []string
		// ahead: a plan reads the CA before the first check, so it has another first refusal.
		ahead bool
	}{
		{name: "one of three", set: gone(serverS2), withoutYes: []string{"release.source local-path has no version to compare; the server s2 does not answer", "--yes"}},
		{name: "a release to compare", set: func(t *testing.T, c *readCluster) {
			released(t, c, "v0.2.0", map[string]string{serverS1: "0.2.0", serverS3: "0.2.0"})
			c.hosts[serverS2] = nil
		}, withoutYes: []string{"(nothing was changed): the server s2 does not answer.\n", "--yes"}},
		{name: "another server is older", set: func(t *testing.T, c *readCluster) {
			released(t, c, "v0.3.0", map[string]string{serverS1: "0.2.0", serverS3: "0.3.0"})
			c.hosts[serverS2] = nil
		}, err: []string{"would get Norca v0.3.0", "these servers run: s1 (v0.2.0) (nothing"}},
		{name: "two of three", set: gone(serverS2, serverS3),
			err: []string{"node [10.0.0.2]: ", "node [10.0.0.3]: ", "Here 1 of 3 servers answers", "nothing was changed"}},
		{name: "one of two", set: gone(serverS2), plan: strings.Replace(threeServersPlan, "    - {host: 10.0.0.3, hostname: s3, client_settings: {node_pool: infra}}\n", "", 1),
			err: []string{"node [10.0.0.2]: ", "Here 1 of 2 servers answers"}},
		{name: "all", set: gone(serverS1, serverS2, serverS3), err: []string{"node [10.0.0.1]: ", "Here 0 of 3 servers answer"}},
		{name: "no leader", set: func(_ *testing.T, c *readCluster) {
			c.hosts[serverS2] = nil
			noLeader(c.hosts[serverS1])
			noLeader(c.hosts[serverS3])
		}, err: []string{"node [10.0.0.2]: ", "Here no server that answers knows a leader"}},
		{name: "one server knows a leader", set: func(_ *testing.T, c *readCluster) {
			c.hosts[serverS2] = nil
			noLeader(c.hosts[serverS1])
		}, withoutYes: []string{"the server s2 does not answer"}},
		// Silence is no stop: nobody may say that no server runs.
		{name: "the others are stopped", set: func(_ *testing.T, c *readCluster) {
			c.hosts[serverS2] = nil
			stopAgent(c.hosts[serverS1])
			stopAgent(c.hosts[serverS3])
			noLeader(c.hosts[serverS1])
			noLeader(c.hosts[serverS3])
		}, err: []string{"node [10.0.0.2]: ", "Here no server that answers knows a leader"}},
		{name: "the others are stopped, and one knew a leader", set: func(_ *testing.T, c *readCluster) {
			c.hosts[serverS2] = nil
			noService(c.hosts[serverS1])
			noService(c.hosts[serverS3])
		}, err: []string{"node [10.0.0.2]: ", "Here no server that answers runs"}},
		{name: "a server that no apply installed", set: func(t *testing.T, c *readCluster) {
			c.changeList(t, func(nodes map[string]*state.InstalledNode) { delete(nodes, "s2") })
			c.hosts[serverS2] = nil
		}, err: []string{"leaves out a server that no apply has installed: s2 is not installed yet"}},

		// Each run about a server needs all of them.
		{name: "a server is selected", limit: []string{"c1", "s1"}, set: gone(serverS2), err: []string{"node [10.0.0.2]: "}},
		{name: "a server with a client is selected", limit: []string{"node_pool=infra"}, set: gone(serverS2), err: []string{"node [10.0.0.2]: "}},

		// A server that answers with a fault is not silent.
		{name: "a login that is refused", set: func(_ *testing.T, c *readCluster) {
			c.wrap = func(host string, conn connector.Connector) connector.Connector {
				if host != serverS2 {
					return conn
				}
				return faultyConn{conn}
			}
		}, err: []string{"node [10.0.0.2]: ", "no such shell"}},
		{name: "a record that nobody can read", set: func(_ *testing.T, c *readCluster) {
			c.hosts[serverS3].files[libvirt.RecordPath] = []byte("{")
		}, err: []string{"node [10.0.0.3]: ", "fix it, or remove"}},

		// A server that stops to answer on the way is like one that never did.
		{name: "it breaks in the probe", set: dies(has("/etc/os-release"), serverS2), withoutYes: []string{"the server s2 does not answer"}},
		{name: "it breaks at its record of libvirt", set: dies(func(q string) bool { return q == libvirt.RecordPath }, serverS2),
			withoutYes: []string{"the server s2 does not answer"}},
		{name: "it breaks at its service", set: dies(has("systemctl is-active"), serverS2), withoutYes: []string{"the server s2 does not answer"}},
		{name: "it breaks at its version", set: dies(has("/v1/agent/self"), serverS2), withoutYes: []string{"the server s2 does not answer"}},
		{name: "it breaks at its CA", set: dies(readsCA, serverS2), withoutYes: []string{"(nothing was changed): the server s2 does not answer.\n", "--yes"}},
		{name: "it breaks after the checks", set: dies(has("norca yes"), serverS2), withoutYes: []string{"the server s2 does not answer"}},
		{name: "it was the only one whose service runs", set: func(t *testing.T, c *readCluster) {
			dies(readsCA, serverS2)(t, c)
			noService(c.hosts[serverS1])
			noService(c.hosts[serverS3])
		}, err: []string{"node [10.0.0.2]: ", "Here no server that answers runs"}},
		{name: "two break after the checks", set: dies(has("norca yes"), serverS2, serverS3), err: []string{"node [10.0.0.2]: ", "node [10.0.0.3]: ", "Here 1 of 3 servers answers"}},
		{name: "two break on the way", set: dies(has("/v1/agent/self"), serverS2, serverS3), err: []string{"node [10.0.0.2]: ", "node [10.0.0.3]: ", "Here 1 of 3 servers answers"}},
		{name: "one was silent and another one breaks", set: func(t *testing.T, c *readCluster) {
			dies(readsCA, serverS3)(t, c)
			c.hosts[serverS2] = nil
		}, err: []string{"node [10.0.0.2]: ", "node [10.0.0.3]: ", "Here 1 of 3 servers answers"}, withoutYes: []string{"the server s2 does not answer"}, ahead: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			text := tt.plan
			if text == "" {
				text = threeServersPlan
			}
			limit := tt.limit
			if limit == nil {
				limit = []string{"c1"}
			}
			c, _ := appliedThreeServers(t, text)
			c.hosts[clientC1].remove(agentConfig)
			all := maps.Clone(c.hosts)
			tt.set(t, c)
			files := map[string]map[string][]byte{}
			for host, h := range all {
				files[host] = filesOf(h)
			}
			same := func(when string, but ...string) {
				t.Helper()
				for host, h := range all {
					if !slices.Contains(but, host) && !maps.EqualFunc(filesOf(h), files[host], slices.Equal[[]byte]) {
						t.Errorf("%s: %s has other files", when, host)
					}
				}
			}
			refused := func(err error, parts []string) {
				t.Helper()
				for _, part := range parts {
					if err == nil || !strings.Contains(err.Error(), part) {
						t.Errorf("err %v, want %q", err, part)
					}
				}
				if err != nil && strings.Contains(err.Error(), "no server of the plan runs") {
					t.Errorf("a silent server counts as stopped: %v", err)
				}
			}

			_, notes, _ := c.limitedPreview(t, limit...)
			run := c.limitedApply(t, func(r *Runner) { r.AcceptRelease = false }, limit...)
			parts := tt.withoutYes
			if parts == nil {
				parts = tt.err
			}
			refused(run.err, parts)
			same("without --yes")
			if !tt.ahead {
				// Only an apply says that it tried to provision.
				said := strings.Replace(fmt.Sprint(run.err), "master node provisioning failed (nothing was changed): ", "a server cannot be read, and an apply changes nothing then: ", 1)
				if run.err == nil || len(notes.Refusals) == 0 || notes.Refusals[0].Reason != said {
					t.Errorf("the plan refuses %q, and the apply says %v", notes.Refusals, run.err)
				}
			}

			run = c.limitedApply(t, nil, limit...)
			if len(tt.err) > 0 {
				refused(run.err, tt.err)
				same("with --yes")
				return
			}
			if run.err != nil {
				t.Fatalf("%v\n%s", run.err, run.out)
			}
			same("with --yes", clientC1)
			if now, _ := c.hosts[clientC1].file(agentConfig); string(now) == "" {
				t.Error("c1 is not repaired")
			}
			if n := strings.Count(run.out, "    [WARN] "+s2Silent); n != 1 {
				t.Errorf("%d warnings of s2 in\n%s", n, run.out)
			}
			if !slices.ContainsFunc(notes.Warnings, func(w string) bool { return strings.HasPrefix(w, s2Silent) }) {
				t.Errorf("warnings of the plan %q", notes.Warnings)
			}
			if !strings.Contains(run.out, "\n    Left out: s1, s2, s3, c2\n    Without an answer: s2. ") {
				t.Errorf("the end of the run:\n%s", run.out)
			}
		})
	}
}

// faultyConn is a node that answers, and on which nothing works.
type faultyConn struct{ connector.Connector }

func (f faultyConn) ExecuteCommand(cmd string) (string, error) {
	if strings.Contains(cmd, "norca yes") {
		return f.Connector.ExecuteCommand(cmd)
	}
	return "", errors.New("exit status 127: no such shell")
}

// A server that hangs holds up the run for the time limit of one question, and counts as one
// that does not answer then.
func TestLimit_SilentServerHangs(t *testing.T) {
	c, _ := appliedThreeServers(t, threeServersPlan)
	setReadLimit(t, 500*time.Millisecond)
	end := make(chan struct{})
	defer close(end)
	c.hosts[serverS2].before = func(what string) {
		if strings.HasPrefix(what, "systemctl is-active") {
			select {
			case <-end:
			case <-time.After(30 * time.Second): // so that a run without a limit fails and does not hang
			}
		}
	}
	begin := time.Now()
	run := c.limitedApply(t, nil, "c1")
	if run.err != nil || !strings.Contains(run.out, "[WARN] the server s2 does not answer, and the run goes on without it") {
		t.Errorf("err %v\n%s", run.err, run.out)
	}
	if n := strings.Count(run.out, "[WARN] cannot tell whether the clients of this run get a newer Norca"); n != 1 {
		t.Errorf("%d warnings of the release in\n%s", n, run.out)
	}
	if took := time.Since(begin); took > 20*time.Second {
		t.Errorf("the run took %v", took)
	}
}

// Only a connection that nobody answered makes a server a silent one. A refused login, or a
// host key that changed, can be another machine at its address.
func TestLimit_ServerRefusesLogin(t *testing.T) {
	for _, tt := range []struct {
		err    error
		silent bool
	}{
		{&net.OpError{Op: "dial", Err: errors.New("connection refused")}, true},
		{errors.New("ssh: handshake failed: ssh: unable to authenticate"), false},
		{&bastionError{&net.OpError{Op: "dial", Err: errors.New("connection refused")}}, true},
		{&bastionError{errors.New("ssh: handshake failed: ssh: unable to authenticate")}, false},
		{errors.New("ssh: handshake failed: host key of 10.0.0.2 changed"), false},
	} {
		c, _ := appliedThreeServers(t, threeServersPlan)
		r := c.runner()
		r.Selection, r.AcceptRelease = selected(t, c.plan, "c1"), true
		r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
			if n.Host == serverS2 {
				return nil, tt.err
			}
			return c.hosts[n.Host], nil
		}
		var err error
		captureStdout(t, func() { err = r.Apply(t.Context()) })
		if tt.silent != (err == nil) || !tt.silent && !strings.Contains(err.Error(), tt.err.Error()) {
			t.Errorf("%v: the run says %v", tt.err, err)
		}
	}
}
