// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// limitedPreview is a preview with a limit, or a full one without it. The connections of nodes
// that the run must not need are counted.
func (c *readCluster) limitedPreview(t *testing.T, limit ...string) (Preview, Notes, map[string]int) {
	t.Helper()
	return c.limitedPreviewWith(t, "", limit...)
}

// limitedPreviewWith is limitedPreview with a token of the user.
func (c *readCluster) limitedPreviewWith(t *testing.T, token string, limit ...string) (Preview, Notes, map[string]int) {
	t.Helper()
	r := c.runner()
	if len(limit) > 0 {
		r.Selection = selected(t, c.plan, limit...)
	}
	connected := c.countConnections(r)
	var res Preview
	var err error
	captureStdout(t, func() { res, err = r.Preview(t.Context(), token) })
	if err != nil {
		t.Fatal(err)
	}
	if token != "" && strings.Contains(fmt.Sprint(res, r.Notes()), token) {
		t.Errorf("the plan has its token: %+v %+v", res, r.Notes())
	}
	return res, r.Notes(), connected
}

// A plan with a limit has the selected nodes only, and of the cluster what the limited apply
// writes on this machine.
func TestPreviewLimit(t *testing.T) {
	c, f := appliedThreeServers(t, threeServersPlan)
	c.plan.Metadata.Datacenter = "dc9" // each node differs
	c.plan.Namespaces = append(c.plan.Namespaces, config.NamespaceConfig{Name: "lab"})
	for _, h := range c.hosts {
		runVersion(h, "0.2.0")
	}
	c.downloads(t)
	c.plan.Security.VerifyHTTPSClient = true // an apply makes the certificate of the CLI
	tree := func() map[string]string {
		res := dirTree(t, c.plan.BaseDir())
		maps.DeleteFunc(res, func(p, _ string) bool {
			return strings.HasPrefix(p, filepath.Join(c.plan.BaseDir(), config.StateDirName))
		})
		return res
	}
	before := tree()
	files := map[string]map[string][]byte{}
	for host, h := range c.hosts {
		files[host] = filesOf(h)
	}
	f.calls = nil
	// A server that is left out is asked whether it runs, and is not compared.
	for _, host := range []string{"10.0.0.1", "10.0.0.3"} {
		c.hosts[host].before = func(what string) {
			if strings.Contains(what, "norca.service") || what == agentConfig {
				t.Errorf("%s was compared: %s", host, what)
			}
		}
	}

	res, notes, connected := c.limitedPreview(t, "s2", "c1")
	var keys []string
	for _, n := range res.Nodes {
		keys = append(keys, n.Key)
		if n.Error != "" || !n.Restart || len(n.Changes) == 0 {
			t.Errorf("%s: %+v", n.Key, n)
		}
	}
	if want := []string{"s2", "c1"}; !slices.Equal(keys, want) {
		t.Errorf("nodes %q, want %q", keys, want)
	}
	r := c.runner()
	r.Selection = selected(t, c.plan, "s2", "c1")
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) { return c.hosts[n.Host], nil }
	captureStdout(t, func() {
		if nodes, err := r.previewNodes(t.Context()); err != nil || len(nodes) != 2 || nodes[0].Key != "s2" || nodes[1].Key != "c1" {
			t.Errorf("previewNodes: %+v, err %v", nodes, err)
		}
	})
	var cluster []string
	for _, change := range res.Cluster {
		cluster = append(cluster, change.Name)
	}
	if want := []string{"local certificate cli.pem"}; !slices.Equal(cluster, want) {
		t.Errorf("cluster %q, want %q", cluster, want)
	}
	if len(notes.Refusals) > 0 {
		t.Errorf("refusals %q", notes.Refusals)
	}
	for _, call := range f.calls {
		if call != "GET /v1/agent/self" {
			t.Errorf("the plan asked %s", call)
		}
	}
	if connected["10.0.0.5"] != 0 {
		t.Error("c2 was connected")
	}
	for host, h := range c.hosts {
		if !maps.EqualFunc(filesOf(h), files[host], slices.Equal[[]byte]) {
			t.Errorf("%s was written", host)
		}
	}
	sameTree(t, before, tree())
}

// A limited plan refuses what the limited apply refuses, with its words.
func TestPreviewLimit_Refusals(t *testing.T) {
	for _, tt := range []struct {
		name, limit string
		set         func(t *testing.T, c *readCluster)
	}{
		{"no server runs", "c1", func(_ *testing.T, c *readCluster) {
			for _, host := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
				stopAgent(c.hosts[host])
			}
		}},
		{"a server is not installed", "c1", func(t *testing.T, c *readCluster) {
			c.changeList(t, func(nodes map[string]*state.InstalledNode) { delete(nodes, "s2") })
		}},
		{"no version to compare", "c1", func(*testing.T, *readCluster) {}},
		{"a newer client", "c1", func(t *testing.T, c *readCluster) {
			for _, host := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
				runVersion(c.hosts[host], "0.2.0")
			}
			c.downloads(t)
			c.plan.Release.Version = "v0.3.0"
		}},
		{"all is well", "s1", func(*testing.T, *readCluster) {}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := appliedThreeServers(t, threeServersPlan)
			tt.set(t, c)
			_, notes, _ := c.limitedPreview(t, tt.limit)
			run := c.limitedApply(t, func(r *Runner) { r.AcceptRelease = false }, tt.limit)
			switch {
			case run.err == nil && len(notes.Refusals) == 0:
			case run.err == nil || len(notes.Refusals) != 1 || notes.Refusals[0].Reason != run.err.Error():
				t.Errorf("the plan refuses %q, and the apply says %v", notes.Refusals, run.err)
			}
			if (tt.limit == "s1") != (run.err == nil) {
				t.Errorf("the apply says %v", run.err)
			}
		})
	}
}

// The token with which the servers are asked for their version is in no text of the plan.
func TestPreviewLimit_HidesToken(t *testing.T) {
	c, _ := appliedThreeServers(t, threeServersPlan)
	token, err := os.ReadFile(filepath.Join(c.plan.BaseDir(), config.StateDirName, "management-token-eu"))
	if err != nil {
		t.Fatal(err)
	}
	secret := strings.TrimSpace(string(token))
	answerFirst(c.hosts["10.0.0.2"], func(cmd string) (string, error, bool) {
		return "< HTTP/1.1 500 x\nno rights for " + secret, nil, strings.Contains(cmd, "/v1/agent/self")
	})
	for _, host := range []string{"10.0.0.1", "10.0.0.3"} {
		runVersion(c.hosts[host], "0.2.0")
	}
	c.downloads(t)
	c.plan.Release.Version = "v0.2.0"
	_, notes, _ := c.limitedPreview(t, "c1")
	if len(notes.Refusals) != 1 || !strings.Contains(notes.Refusals[0].Reason, "no rights for") || strings.Contains(notes.Refusals[0].Reason, secret) || secret == "" {
		t.Errorf("refusals %q, the token is %q", notes.Refusals, secret)
	}
}

// A plan asks the servers with the token that the user gave it. An apply does not have it, so
// what only this token may not do stops no apply. But the apply stops without a stored token that
// the servers take, and the plan says so.
func TestPreviewLimit_GivenToken(t *testing.T) {
	const (
		given     = "token-of-the-user"
		forbidden = "< HTTP/1.1 403 Forbidden\nPermission denied for " + given
		older     = "which is newer than what these servers run: s3 (v0.1.0)"
		fails     = "< HTTP/1.1 500 x\nno leader for THE-STORED-TOKEN" // and says a secret
	)
	says := func(version string) string { return answer200 + `{"norca_version":"` + version + `"}` }
	for _, tt := range []struct {
		name    string
		answers [3]string // of s1, s2 and s3
		stored  string    // the management token of the deployer, "-" for none
		empty   bool      // its file is empty
		strange bool      // the servers do not know it
		none    bool      // the user gives no token
		refuses []string
		unknown string // of the part of the cluster
		asked   bool
	}{
		{name: "the token has the right", answers: [3]string{says("0.2.0"), says("0.2.0"), says("0.2.0")}, asked: true},
		{name: "the token has no right", answers: [3]string{forbidden, forbidden, says("0.2.0")}, asked: true, unknown: "the release of s1, s2"},
		{name: "a server is older", answers: [3]string{forbidden, says("0.2.0"), says("0.1.0")}, asked: true, unknown: "the release of s1", refuses: []string{older}},
		{name: "a server that fails", answers: [3]string{fails, says("0.2.0"), says("0.2.0")}, asked: true, refuses: []string{"s1: the version of its agent: HTTP 500: no leader for ", "--yes"}},
		{name: "no management token is stored", answers: [3]string{says("0.2.0"), says("0.2.0"), says("0.2.0")}, stored: "-",
			refuses: []string{"the deployer has no management token of this cluster, and an apply does not use the token of this plan", "add --yes to the apply"}},
		{name: "no token at all", answers: [3]string{says("0.2.0"), says("0.2.0"), says("0.2.0")}, stored: "-", none: true,
			refuses: []string{"the deployer has no management token of this cluster.\n"}},
		{name: "the stored token is empty", answers: [3]string{says("0.2.0"), says("0.2.0"), says("0.2.0")}, empty: true,
			refuses: []string{"the deployer has no management token of this cluster, and an apply does not use the token of this plan", "add --yes to the apply"}},
		{name: "the stored token is empty, and the user gives none", answers: [3]string{says("0.2.0"), says("0.2.0"), says("0.2.0")}, empty: true, none: true,
			refuses: []string{"the deployer has no management token of this cluster.\n"}},
		{name: "the servers refuse the stored token", answers: [3]string{says("0.2.0"), says("0.2.0"), says("0.2.0")}, strange: true,
			refuses: []string{"s1: the version of its agent: HTTP 403: ACL token not found; s2: ", "s3: ", "--yes"}},
		{name: "it is the management token", answers: [3]string{forbidden, says("0.2.0"), says("0.2.0")}, stored: given, asked: true, refuses: []string{"s1", "HTTP 403", "--yes"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := appliedThreeServers(t, threeServersPlan)
			file := filepath.Join(c.plan.BaseDir(), config.StateDirName, "management-token-eu")
			switch {
			case tt.stored == "-":
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
			case tt.stored != "" || tt.empty:
				if err := os.WriteFile(file, []byte(tt.stored), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			data, _ := os.ReadFile(file)
			stored := strings.TrimSpace(string(data))
			var mu sync.Mutex
			var tokens []string // the ones that the user gave
			byStored := 0
			for i, answer := range tt.answers {
				h := c.hosts[fmt.Sprintf("10.0.0.%d", i+1)]
				failing := answer == fails
				answer = strings.Replace(answer, "THE-STORED-TOKEN", stored, 1)
				answerFirst(h, func(cmd string) (string, error, bool) {
					if !strings.Contains(cmd, "/v1/agent/self") {
						return "", nil, false
					}
					env, _ := h.file(callFile(cmd, "env"))
					mu.Lock()
					defer mu.Unlock()
					if strings.Contains(string(env), "NORCA_TOKEN='"+given+"'") {
						tokens = append(tokens, string(env))
						return answer, nil, true
					}
					byStored++
					switch {
					case tt.strange:
						return "< HTTP/1.1 403 Forbidden\nACL token not found", nil, true
					case failing:
						return answer, nil, true
					}
					return says("0.2.0"), nil, true
				})
			}
			c.downloads(t)
			token := given
			if tt.none {
				token = ""
			}
			res, notes, _ := c.limitedPreviewWith(t, token, "c1")
			if want := map[bool]int{true: 3}[tt.asked]; len(tokens) != want {
				t.Errorf("%d requests with the given token, want %d", len(tokens), want)
			}
			// One question finds out whether the servers take the other one.
			if want := map[bool]int{true: 1}[(tt.asked || tt.strange) && tt.stored != given]; byStored != want {
				t.Errorf("%d requests with another token, want %d", byStored, want)
			}
			if len(notes.Refusals) != min(len(tt.refuses), 1) {
				t.Fatalf("refusals %q, want %q", notes.Refusals, tt.refuses)
			}
			for _, want := range tt.refuses {
				if !strings.Contains(notes.Refusals[0].Reason, want) {
					t.Errorf("the plan refuses %q, want %q", notes.Refusals[0].Reason, want)
				}
				if stored != "" && strings.Contains(notes.Refusals[0].Reason, stored) || strings.Contains(notes.Refusals[0].Reason, "; s2: ") == tt.asked {
					t.Errorf("the plan refuses %q", notes.Refusals[0].Reason)
				}
			}
			var unknown []string
			for _, ch := range res.Cluster {
				if ch.Kind == string(connector.ChangeUnknown) && strings.HasPrefix(ch.Name, "the release of") {
					unknown = append(unknown, ch.Name)
					if ch.Detail != "not compared: the token has no right agent:read" {
						t.Errorf("%s: %q", ch.Name, ch.Detail)
					}
				}
			}
			if strings.Join(unknown, "") != tt.unknown {
				t.Errorf("not compared: %q, want %q", unknown, tt.unknown)
			}
		})
	}
}

// The warnings of a limited apply are those of its plan too.
func TestPreviewLimit_Warnings(t *testing.T) {
	c, _ := appliedThreeServers(t, threeServersPlan)
	for _, host := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
		runVersion(c.hosts[host], "0.2.0")
	}
	c.downloads(t)
	c.plan.Release.Version = "v0.3.0"
	c.hosts["10.0.0.1"].files["/usr/local/bin/norca"] = []byte("the program of v0.2.0")
	_, notes, _ := c.limitedPreview(t, "s1")
	if !slices.ContainsFunc(notes.Warnings, func(w string) bool { return strings.HasPrefix(w, "s1 gets another release than s2, s3 have") }) {
		t.Errorf("warnings %q", notes.Warnings)
	}
}

// A full plan says that an apply stops when the servers of an installed cluster do not run, and
// which flag starts them.
func TestPreview_InstalledServersAllStopped(t *testing.T) {
	c, _ := appliedThreeServers(t, threeServersPlan)
	for _, host := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
		stopAgent(c.hosts[host])
	}
	_, notes, _ := c.limitedPreview(t)
	run := c.limitedApply(t, nil)
	if run.err == nil || len(notes.Refusals) != 1 || notes.Refusals[0].Reason != run.err.Error() || !strings.Contains(run.err.Error(), "--start-stopped-cluster") {
		t.Errorf("the plan refuses %q, and the apply says %v", notes.Refusals, run.err)
	}

	c, _ = newThreeServers(t, threeServersPlan) // a new cluster
	for _, h := range c.hosts {
		stopAgent(h)
	}
	if _, notes, _ := c.limitedPreview(t); len(notes.Refusals) > 0 {
		t.Errorf("the plan of a new cluster refuses %q", notes.Refusals)
	}
}
