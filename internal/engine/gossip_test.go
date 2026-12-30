// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// gossipCluster is a cluster of three servers with a gossip key of the deployer, and that key
// as a server has it.
func gossipCluster(t *testing.T) (c *readCluster, f *clusterAPI, keyFile, key string) {
	t.Helper()
	c, f = appliedThreeServers(t, strings.Replace(threeServersPlan, "  tls_enabled: true\n", "  tls_enabled: true\n  gossip_encryption_key: AUTO_GENERATE\n", 1))
	f.applies = true
	m := regexp.MustCompile(`encrypt += "([^"]+)"`).FindSubmatch(c.hosts["10.0.0.1"].files[agentConfig])
	if m == nil {
		t.Fatal("the servers have no gossip key")
	}
	keyFile = filepath.Join(c.plan.BaseDir(), ".norca-deployer", "gossip.key")
	if data, err := os.ReadFile(keyFile); err != nil || strings.TrimSpace(string(data)) != string(m[1]) {
		t.Fatalf("%s: %v", keyFile, err)
	}
	return c, f, keyFile, string(m[1])
}

func remove(t *testing.T, path string) {
	t.Helper()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
}

// Without the gossip key that the servers have, an apply would make another one: the agents
// keep theirs in their data directory, and a server that comes later could not join them. It
// stops before the first change, whichever apply it is.
func TestApply_LostGossipKey(t *testing.T) {
	stopAll := func(c *readCluster) {
		for _, host := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
			stopAgent(c.hosts[host])
		}
	}
	for _, tt := range []struct {
		name  string
		limit []string
		all   bool // .norca-deployer is gone, and not only the key
		set   func(*readCluster, *Runner)
	}{
		{name: "a full apply"},
		{name: "a full apply without the state", all: true},
		{name: "a run about clients", limit: []string{"c1"}},
		{name: "a run about a server", limit: []string{"s2"}},
		{name: "a stopped cluster", set: func(c *readCluster, r *Runner) { stopAll(c); r.StartStoppedCluster = true }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _, keyFile, key := gossipCluster(t)
			remove(t, keyFile)
			if tt.all {
				remove(t, filepath.Dir(keyFile))
			}
			run := c.limitedApply(t, func(r *Runner) {
				if tt.set != nil {
					tt.set(c, r)
				}
			}, tt.limit...)
			if run.err == nil {
				t.Fatal("no error")
			}
			for _, want := range []string{"nothing was changed", "node [10.0.0.1]: " + agentConfig, "node [10.0.0.3]: " + agentConfig, keyFile,
				"restore .norca-deployer/", "security.gossip_encryption_key", "secret encrypt"} {
				if !strings.Contains(run.err.Error(), want) {
					t.Errorf("no %q in %v", want, run.err)
				}
			}
			if strings.Contains(run.err.Error()+run.out, key) {
				t.Error("the key was printed")
			}
			for host, l := range run.logs {
				if got := l.changes(); len(got) > 0 {
					t.Errorf("%s was changed: %q", host, got)
				}
			}
			if !noLocalFile(keyFile) {
				t.Error("another key was made")
			}
		})
	}
}

// A plan says what an apply says, and has no key.
func TestPreview_LostGossipKey(t *testing.T) {
	c, _, keyFile, key := gossipCluster(t)
	remove(t, keyFile)
	_, notes, _ := c.limitedPreview(t)
	if len(notes.Refusals) != 1 || !strings.Contains(notes.Refusals[0].Reason, "node [10.0.0.2]: "+agentConfig) || strings.Contains(notes.Refusals[0].Reason, key) {
		t.Errorf("refusals %+v", notes.Refusals)
	}
	if !noLocalFile(keyFile) {
		t.Error("the plan made a key")
	}
}

// What is no lost key goes on: the key of the servers in the plan, which changes nothing on
// them, and servers that have none yet.
func TestApply_GossipKeyNotLost(t *testing.T) {
	t.Run("the key of the servers in the plan", func(t *testing.T) {
		c, _, keyFile, key := gossipCluster(t)
		remove(t, keyFile)
		c.plan.Security.GossipEncryptionKey = key
		run := c.limitedApply(t, nil)
		if run.err != nil {
			t.Fatal(run.err)
		}
		for host, l := range run.logs {
			if l.restarts() != 0 {
				t.Errorf("%s was restarted", host)
			}
		}
	})
	t.Run("servers without a key", func(t *testing.T) {
		c, f := appliedThreeServers(t, threeServersPlan)
		f.applies = true
		c.plan.Security.GossipEncryptionKey = config.GossipAutoGenerate
		if run := c.limitedApply(t, nil); run.err != nil {
			t.Fatal(run.err)
		}
		if !strings.Contains(string(c.hosts["10.0.0.1"].files[agentConfig]), "  encrypt ") {
			t.Error("the servers got no key")
		}
	})
	t.Run("the state is there", func(t *testing.T) {
		c, _, _, _ := gossipCluster(t)
		if run := c.limitedApply(t, nil); run.err != nil {
			t.Fatal(run.err)
		}
	})
}

// A server that cannot say whether it has a key stops the apply too.
func TestCheckGossipKey_Unreadable(t *testing.T) {
	c, _, keyFile, _ := gossipCluster(t)
	remove(t, keyFile)
	for host, h := range c.hosts {
		if host != "10.0.0.2" {
			delete(h.files, agentConfig)
		}
	}
	c.wrap = func(host string, conn connector.Connector) connector.Connector {
		if host == "10.0.0.2" {
			return unreadableFile{conn, agentConfig}
		}
		return conn
	}
	run := c.limitedApply(t, nil)
	if run.err == nil || !strings.Contains(run.err.Error(), "cannot tell whether the servers have a gossip key (nothing was changed)") ||
		!strings.Contains(run.err.Error(), "node [10.0.0.2]: "+agentConfig+": permission denied") {
		t.Errorf("err %v", run.err)
	}
}

// Which files have a gossip key, and which nodes are asked for one.
func TestCheckGossipKey(t *testing.T) {
	const key = "server {\n  enabled = true\n  encrypt          = \"a2V5\"\n}\n"
	for _, tt := range []struct {
		name          string
		server, other string // norca.hcl of s1, and of the other nodes
		want          []string
	}{
		{name: "one server has a key", server: key, want: []string{"node [10.0.0.1]: " + agentConfig}},
		{name: "no configuration"},
		{name: "a line without a key", server: "server {\n  encrypt = \"\"\n}\n"},
		{name: "a comment", server: "server {\n  # encrypt = \"a2V5\"\n}\n"},
		{name: "a client", other: key},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, masters, clients, _ := testRunner(t, 2, 1)
			r.plan.Security.GossipEncryptionKey = config.GossipAutoGenerate
			for _, ts := range slices.Concat(masters, clients) {
				h := &equivHost{files: map[string][]byte{}, modes: map[string]os.FileMode{}}
				if text := tt.other; !ts.isMaster && text != "" {
					h.files[agentConfig] = []byte(text)
				}
				if ts.node.Host == "10.0.0.1" && tt.server != "" {
					h.files[agentConfig] = []byte(tt.server)
				}
				ts.conn = h
			}
			notConnected := &target{node: &config.NodeConfig{Host: "10.0.0.9"}, isMaster: true}
			err := r.checkGossipKey(slices.Concat(masters, clients, []*target{notConnected}))
			if (err != nil) != (len(tt.want) > 0) {
				t.Fatalf("err %v", err)
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), "\n - "+want+"\n") {
					t.Errorf("no %q in %v", want, err)
				}
			}
		})
	}
	t.Run("a node that cannot say whether the file is there", func(t *testing.T) {
		r, masters, _, _ := testRunner(t, 1, 0)
		r.plan.Security.GossipEncryptionKey = config.GossipAutoGenerate
		masters[0].conn = noAnswer{}
		if err := r.checkGossipKey(masters); err == nil || !strings.Contains(err.Error(), "cannot tell whether") {
			t.Errorf("err %v", err)
		}
	})
}

// noAnswer is a node that cannot say which files it has.
type noAnswer struct{ connector.Connector }

func (noAnswer) FileExists(string) (bool, error) { return false, errors.New("the connection broke") }

// unreadableFile is a node that does not give one of its files.
type unreadableFile struct {
	connector.Connector

	path string
}

func (u unreadableFile) ReadFile(path string) ([]byte, error) {
	if path == u.path {
		return nil, errors.New("permission denied")
	}
	return u.Connector.ReadFile(path)
}
