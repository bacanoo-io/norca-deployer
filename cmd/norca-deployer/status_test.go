// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-pki"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/engine"
)

const (
	statusHead = `
metadata: {name: prod, region: eu}
security: {tls_enabled: true, gossip_encryption_key: AUTO_GENERATE, acl: {enabled: true, auto_bootstrap: false}}
backup: {enabled: true, schedule: "0 3 * * *", destination: {name: local, type: directory, path: /backup}, encryption: {recipients: [age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p]}}
`
	forbidden = "< HTTP/1.1 403 Forbidden\nPermission denied"
)

// statusCluster is a cluster that an apply set up, and what its servers answer.
type statusCluster struct {
	*fakeCluster

	mu sync.Mutex
	// api are the answers of the servers by the path without its query.
	api map[string]string
	// version is what the program of a node says, by the name of the node.
	version map[string]string
	// asked are the paths of the requests, with the query.
	asked []string
	// silent, when set, says that a request to a server has no answer.
	silent func(server, path string) bool
}

var apiPathRe = regexp.MustCompile(`'operator' 'api' '-verbose' '-X' '([A-Z]+)' '([^']+)'`)

// newStatusCluster has a server, some clients and the management token.
func newStatusCluster(t *testing.T, clients int) *statusCluster {
	t.Helper()
	return newStatusServers(t, 1, clients)
}

// newStatusServers is newStatusCluster with more servers.
func newStatusServers(t *testing.T, servers, clients int) *statusCluster {
	t.Helper()
	c := &statusCluster{fakeCluster: newFakeServers(t, statusHead, servers, clients, nil), version: map[string]string{}}
	var peers, members, health, seals []string
	for i := range servers {
		addr, name, leader := fmt.Sprintf("127.0.0.%d", i+1), fmt.Sprintf("s%d", i+1), i == 0
		peers = append(peers, `"`+addr+`:4647"`)
		members = append(members, fmt.Sprintf(`{"Name":"%s.eu","Addr":%q,"Port":4648,"Status":"alive","Tags":{"norca_vsn":"0.3.0","rpc_addr":%[2]q,"port":"4647","region":"eu"}}`, name, addr))
		health = append(health, fmt.Sprintf(`{"ID":%[1]q,"Name":"%[1]s.eu","Address":"%[2]s:4647","SerfStatus":"alive","Version":"1.6.5","Leader":%[3]t,"Healthy":true,"Voter":true,"Role":"voter","LastContact":"0s","ClockAhead":"0s"}`, name, addr, leader))
		seals = append(seals, fmt.Sprintf(`{"ID":%[1]q,"Name":%[1]q,"Address":"%[2]s:4647","Leader":%[3]t,"Sealed":false,"Initialized":true}`, name, addr, leader))
		c.nodes[name].set(func(cmd string) (string, uint32, bool) {
			return httpOK + "[" + strings.Join(peers, ",") + "]", 0, strings.Contains(cmd, "/v1/status/peers")
		})
	}
	c.apply()
	c.write(".norca-deployer/management-token-eu", "the-token-stored")

	var nodes []string
	for i := range clients {
		name := fmt.Sprintf("c%d", i+1)
		nodes = append(nodes, fmt.Sprintf(`{"ID":"id-%s","Name":%q,"Address":"127.0.0.%d","Attributes":{"norca.version":"0.3.0"},"Status":"ready","SchedulingEligibility":"eligible"}`, name, name, servers+i+1))
	}
	at := time.Now().Add(-5 * time.Hour).UTC().Format(time.RFC3339)
	c.api = map[string]string{
		"/v1/status/leader":             `"127.0.0.1:4647"`,
		"/v1/status/peers":              "[" + strings.Join(peers, ",") + "]",
		"/v1/acl/token/self":            `{"Type":"management"}`,
		"/v1/agent/members":             `{"ServerName":"s1","Members":[` + strings.Join(members, ",") + "]}",
		"/v1/operator/autopilot/health": `{"Healthy":true,"FailureTolerance":0,"Servers":[` + strings.Join(health, ",") + "]}",
		"/v1/operator/seal":             `{"Config":{},"Servers":[` + strings.Join(seals, ",") + "]}",
		"/v1/nodes":                     "[" + strings.Join(nodes, ",") + "]",
		"/v1/operator/backups":          `{"Backups":[{"ID":"b1","Trigger":"schedule","Status":"complete","StartedAt":"` + at + `","CompletedAt":"` + at + `"}],"Schedule":{"Enabled":true,"LastSuccess":"` + at + `"}}`,
	}
	for name, h := range c.nodes {
		h.set(func(cmd string) (string, uint32, bool) { return c.answer(name, cmd) })
	}
	return c
}

func (c *statusCluster) answer(node, cmd string) (string, uint32, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if strings.HasSuffix(cmd, "/norca' version") {
		if v := c.version[node]; v != "" {
			return "Norca v" + v + "\nRevision abc\n", 0, true
		}
		return "Norca v0.3.0\n", 0, true
	}
	m := apiPathRe.FindStringSubmatch(cmd)
	if m == nil {
		return "", 0, false
	}
	if m[1] != "GET" {
		c.t.Errorf("status sends %s %s", m[1], m[2])
	}
	c.asked = append(c.asked, m[2])
	if c.silent != nil && c.silent(node, m[2]) {
		return "Error making request: dial tcp 127.0.0.1:4646: connect: connection refused\n", 1, true
	}
	path, _, _ := strings.Cut(m[2], "?")
	if strings.Contains(m[2], "filter=") {
		return httpOK + "[]", 0, true // nothing comes from node scaling
	}
	switch out := c.api[path]; {
	case out == "":
		c.t.Errorf("status asks %s", m[2])
		return "< HTTP/1.1 404 Not Found\n", 1, true
	case strings.HasPrefix(out, "< HTTP/"):
		return out, 1, true
	default:
		return httpOK + out, 0, true
	}
}

// edit replaces a text in an answer of the servers.
func (c *statusCluster) edit(path, from, to string) {
	c.t.Helper()
	if !strings.Contains(c.api[path], from) {
		c.t.Fatalf("%s has no %q", path, from)
	}
	c.api[path] = strings.Replace(c.api[path], from, to, 1)
}

// certificate puts a certificate that ends after valid on a node.
func (c *statusCluster) certificate(node, name string, valid time.Duration) {
	c.t.Helper()
	ca, err := pki.NewCA("prod", 10, nil)
	if err != nil {
		c.t.Fatal(err)
	}
	// IssueFor makes no certificate that ended.
	b, err := ca.IssueFor(pki.ClientIdentity("eu"), max(valid, time.Millisecond))
	if err != nil {
		c.t.Fatal(err)
	}
	c.nodes[node].put("/etc/norca.d/tls/"+name, string(b.CertPEM))
	if valid <= 0 {
		time.Sleep(1100 * time.Millisecond) // a certificate has seconds
	}
}

// status runs the command status. The output has no token.
func (c *statusCluster) status(args ...string) (code int, stdout, stderr string) {
	c.t.Helper()
	code, stdout, stderr = c.read("status", args...)
	if strings.Contains(stdout+stderr, "the-token") {
		c.t.Errorf("the token is printed: %q\n%s", stderr, stdout)
	}
	return code, stdout, stderr
}

// readStatus reads the document of status -o json, the only thing on the standard output.
func readStatus(t *testing.T, stdout string) statusResult {
	t.Helper()
	var res statusResult
	dec := json.NewDecoder(strings.NewReader(stdout))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&res); err != nil || dec.More() {
		t.Fatalf("no single document: %v\n%s", err, stdout)
	}
	if strings.Contains(stdout, ": null") {
		t.Errorf("a null in\n%s", stdout)
	}
	return res
}

var dateRe = regexp.MustCompile(`20\d\d-\d\d-\d\d`)

func TestStatus_AllWell(t *testing.T) {
	c := newStatusCluster(t, 2)
	code, stdout, stderr := c.status()
	const want = `Cluster prod, region eu, datacenter dc1

Nodes (3):
  ok        s1   running, v0.3.0
  ok        c1   running, v0.3.0
  ok        c2   running, v0.3.0

Servers (4):
  ok        leader      s1
  ok        peers       1, as in the plan
  ok        autopilot   healthy, 0 servers can fail
  ok        s1          leader, voter, not sealed

Clients (2):
  ok        c1   ready, eligible
  ok        c2   ready, eligible

Certificates (4):
  ok        cluster CA   ends on DATE
  ok        node s1      ends on DATE
  ok        node c1      ends on DATE
  ok        node c2      ends on DATE

Backup (1):
  ok        last backup   complete, 5 hours ago

Status: all is well.
`
	if got := dateRe.ReplaceAllString(stdout, "DATE"); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if code != exitOK || stderr != "" {
		t.Errorf("exit code %d, stderr %q", code, stderr)
	}
	seen := map[string]int{}
	for _, p := range c.asked {
		seen[p]++
		if seen[p] > 1 {
			t.Errorf("%s is asked %d times", p, seen[p])
		}
	}

	code, stdout, stderr = c.status("-o", "json")
	res := readStatus(t, stdout)
	if code != exitOK || stderr != "" || res.Level != engine.LevelOK || !res.Summary.Complete || res.Summary.OK != 14 ||
		res.Cluster != "prod" || res.Region != "eu" || res.Datacenter != "dc1" || len(res.Nodes) != 3 || len(res.OtherNodes) != 0 {
		t.Errorf("exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
	n := res.Nodes[0]
	if n.Name != "s1" || n.Host != "127.0.0.1" || n.Role != "master" || n.Reached == nil || !*n.Reached || n.Running == nil || !*n.Running || n.RestartPending == nil || *n.RestartPending ||
		n.VersionPlan != "" || n.VersionFile != "v0.3.0" || n.VersionAgent != "v0.3.0" {
		t.Errorf("node %+v", n)
	}
	for _, cert := range res.Certificates {
		if cert.End == nil || time.Until(*cert.End) < 24*time.Hour {
			t.Errorf("certificate %+v", cert)
		}
	}
}

// Each thing that is wrong has a line with its level, the rest of the output is there
// too, and the exit code is 2.
func TestStatus_Attention(t *testing.T) {
	const day = 24 * time.Hour
	for _, tt := range []struct {
		name string
		set  func(t *testing.T, c *statusCluster)
		code int
		want []string // lines, each up to the end or to ...
	}{
		{"a dead client", func(_ *testing.T, c *statusCluster) {
			c.nodes["c1"].Stop()
			c.edit("/v1/nodes", `"Status":"ready"`, `"Status":"down"`)
		}, exitChanges, []string{"  error     c1   not reached: ...", "  error     c1   down, eligible", "  unknown   node c1      the node was not reached", "  ok        c2   running, v0.3.0"}},
		{"an agent that does not run", func(_ *testing.T, c *statusCluster) { c.nodes["c1"].halt() }, exitChanges,
			[]string{"  error     c1   the service does not run; v0.3.0"}},
		{"a sealed server", func(_ *testing.T, c *statusCluster) { c.edit("/v1/operator/seal", `"Sealed":false`, `"Sealed":true`) }, exitChanges,
			[]string{"  error     s1          sealed; leader, voter", "  ok        c1   ready, eligible"}},
		{"an ended certificate", func(_ *testing.T, c *statusCluster) { c.certificate("c1", "client.pem", 0) }, exitChanges,
			[]string{"  error     node c1      ended on ..."}},
		{"an ending certificate", func(_ *testing.T, c *statusCluster) { c.certificate("c1", "client.pem", 29*day) }, exitChanges,
			[]string{"  warn      node c1      ends on ..."}},
		{"a certificate with more than 30 days", func(_ *testing.T, c *statusCluster) { c.certificate("c1", "client.pem", 31*day) }, exitOK,
			[]string{"  ok        node c1      ends on ..."}},
		{"no certificate", func(_ *testing.T, c *statusCluster) {
			delete(c.nodes["c1"].files, "/etc/norca.d/tls/client.pem")
		}, exitChanges,
			[]string{"  error     node c1      the node has no certificate"}},
		{"an open restart marker", func(_ *testing.T, c *statusCluster) {
			c.nodes["c1"].put("/var/lib/norca-deployer/restart-pending", "x")
		}, exitChanges, []string{"  warn      c1   an apply left the restart of the agent open; running, v0.3.0", "  ok        node c1      ends on DATE; the running agent may still use an older one, as its restart is open"}},
		{"another program", func(_ *testing.T, c *statusCluster) { c.version["c1"] = "0.2.0" }, exitChanges,
			[]string{"  warn      c1   the running agent is v0.3.0, not the installed program; running, v0.2.0"}},
		{"an old agent", func(_ *testing.T, c *statusCluster) { c.edit("/v1/nodes", "0.3.0", "0.2.0") }, exitChanges,
			[]string{"  warn      c1   the running agent is v0.2.0, not the installed program; running, v0.3.0"}},
		{"no leader", func(_ *testing.T, c *statusCluster) { c.api["/v1/status/leader"] = `""` }, exitChanges,
			[]string{"  error     leader      the servers have no leader", "  error     s1          sees no leader; not sealed", "  unknown   autopilot   not asked: no leader", "  ok        c1   ready, eligible"}},
		{"a client that takes no work", func(_ *testing.T, c *statusCluster) { c.edit("/v1/nodes", `"eligible"`, `"ineligible"`) }, exitChanges,
			[]string{"  warn      c1   ready, ineligible"}},
		{"a client that the servers do not know", func(_ *testing.T, c *statusCluster) { c.edit("/v1/nodes", `"Name":"c1"`, `"Name":"other"`) }, exitChanges,
			[]string{"  error     c1   the servers do not know it", "  ok        other   joined by hand, ready, eligible"}},
		{"a server that is not healthy", func(_ *testing.T, c *statusCluster) {
			c.api["/v1/operator/autopilot/health"] = "< HTTP/1.1 429 Too Many Requests\n" + strings.ReplaceAll(c.api["/v1/operator/autopilot/health"], `"Healthy":true`, `"Healthy":false`)
		}, exitChanges, []string{"  warn      autopilot   not healthy, 0 servers can fail", "  warn      s1          not healthy; leader, voter, not sealed"}},
		{"a failed backup", func(_ *testing.T, c *statusCluster) {
			c.edit("/v1/operator/backups", `"Status":"complete"`, `"Status":"failed","StatusDescription":"disk full"`)
		}, exitChanges, []string{"  error     last backup   failed, 5 hours ago: disk full; ..."}},
		{"no backup", func(_ *testing.T, c *statusCluster) {
			c.api["/v1/operator/backups"] = `{"Backups":[],"Schedule":{"Enabled":true}}`
		}, exitChanges,
			[]string{"  warn      last backup   there is no backup yet"}},
		{"backups that are off", func(_ *testing.T, c *statusCluster) {
			c.changePlan("backup: {enabled: true", "backup: {enabled: false")
		}, exitOK,
			[]string{"  ok        last backup   not asked: the plan has the backups off"}},
		{"another number of peers", func(_ *testing.T, c *statusCluster) {
			c.api["/v1/status/peers"] = `["127.0.0.1:4647","127.0.0.9:4647"]`
		}, exitChanges, []string{"  warn      peers       2, the plan has 1 server; 127.0.0.9:4647 is not in the plan"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newStatusCluster(t, 2)
			tt.set(t, c)
			code, stdout, stderr := c.status()
			if code != tt.code || stderr != "" {
				t.Errorf("exit code %d, stderr %q", code, stderr)
			}
			lines := "\n" + dateRe.ReplaceAllString(stdout, "DATE")
			for _, w := range tt.want {
				start, open := strings.CutSuffix(w, "...")
				if !open {
					start += "\n"
				}
				if !strings.Contains(lines, "\n"+start) {
					t.Errorf("no line %q in\n%s", w, stdout)
				}
			}
			if tt.code == exitChanges && strings.Contains(stdout, "all is well") {
				t.Errorf("it looks well:\n%s", stdout)
			}
			code, stdout, _ = c.status("-o", "json")
			res := readStatus(t, stdout)
			if code != tt.code || (res.Level == engine.LevelOK) != (code == exitOK) || !res.Summary.Complete || (res.Summary.Warn+res.Summary.Error > 0) != (code == exitChanges) {
				t.Errorf("JSON: exit code %d\n%s", code, stdout)
			}
		})
	}
}

// Without a token the parts that need one say so, and the exit code is that of the rest.
func TestStatus_NoToken(t *testing.T) {
	c := newStatusCluster(t, 1)
	if err := os.Remove(filepath.Join(c.dir, ".norca-deployer", "management-token-eu")); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := c.status()
	if code != exitOK || stderr != "" {
		t.Errorf("exit code %d, stderr %q", code, stderr)
	}
	for _, w := range []string{
		"  unknown   s1   version of the running agent: no token; running, v0.3.0\n",
		"  ok        leader      s1\n", "  ok        peers       1, as in the plan\n",
		"  unknown   autopilot   no token\n", "  unknown   s1          health and seal: no token; sees the leader\n",
		"\nClients:\n  unknown   no token\n", "\nBackup (1):\n  unknown   last backup   no token\n", "  ok        node s1      ends on ",
		"\nStatus: nothing needs attention. 6 lines are unknown.\n",
	} {
		if !strings.Contains(stdout, w) {
			t.Errorf("no %q in\n%s", w, stdout)
		}
	}
	for _, p := range c.asked {
		if !strings.HasPrefix(p, "/v1/status/") {
			t.Errorf("%s is asked without a token", p)
		}
	}
	code, stdout, _ = c.status("-o", "json")
	if res := readStatus(t, stdout); code != exitOK || res.Level != engine.LevelUnknown || res.Summary.Unknown != 6 {
		t.Errorf("exit code %d\n%s", code, stdout)
	}
	// Something that is wrong is still an error.
	c.nodes["c1"].halt()
	if code, stdout, _ := c.status(); code != exitChanges {
		t.Errorf("exit code %d\n%s", code, stdout)
	}
}

// A token with too few rights, and one that the cluster does not accept.
func TestStatus_SmallToken(t *testing.T) {
	c := newStatusCluster(t, 1)
	t.Setenv("NORCA_TOKEN", "the-token-env")
	c.api["/v1/nodes"], c.api["/v1/agent/members"] = forbidden, forbidden
	code, stdout, stderr := c.status()
	for _, w := range []string{"  unknown   s1   version of the running agent: the token has no right node:read; running, v0.3.0\n",
		"\nClients:\n  unknown   the token has no right node:read\n", "  ok        s1          leader, voter, not sealed\n"} {
		if !strings.Contains(stdout, w) {
			t.Errorf("no %q in\n%s", w, stdout)
		}
	}
	if code != exitOK || stderr != "" {
		t.Errorf("exit code %d, stderr %q", code, stderr)
	}
	c.api["/v1/operator/autopilot/health"], c.api["/v1/operator/seal"], c.api["/v1/operator/backups"] = forbidden, forbidden, forbidden
	_, stdout, _ = c.status()
	for _, w := range []string{"  unknown   autopilot   the token has no right operator:read\n", "  unknown   last backup   the token has no right backup:read\n"} {
		if !strings.Contains(stdout, w) {
			t.Errorf("no %q in\n%s", w, stdout)
		}
	}

	c.api["/v1/acl/token/self"] = "< HTTP/1.1 403 Forbidden\nACL token not found"
	c.asked = nil
	code, stdout, _ = c.status()
	for _, w := range []string{"  warn      ACL token   the cluster does not accept it\n", "\nClients:\n  unknown   the cluster does not accept the ACL token\n", "  ok        leader      s1\n"} {
		if !strings.Contains(stdout, w) {
			t.Errorf("no %q in\n%s", w, stdout)
		}
	}
	if code != exitChanges || len(c.asked) != 3 {
		t.Errorf("exit code %d, asked %q", code, c.asked)
	}
}

// The servers answer who the leader is, and then fail. Nothing that fails looks like something
// that nobody may see: it needs attention.
func TestStatus_ServersFail(t *testing.T) {
	afterLeader := func(_, path string) bool { return !strings.HasPrefix(path, "/v1/status/leader") }
	for _, tt := range []struct {
		name    string
		servers int
		silent  func(server, path string) bool
		http500 bool
		want    []string // lines up to the end or to ...
	}{
		{"one server", 1, afterLeader, false, []string{
			"  ok        leader      s1", "  error     s1          its agent stopped to answer: ...", "  error     peers       no server answers any more: ...", "  error     autopilot   no server ...",
			"  error     no server answers any more: ...", "  error     last backup   no server answers ..."}},
		{"all of three", 3, afterLeader, false, []string{
			"  ok        leader      s1", "  error     s1          its agent stopped ...", "  error     s2          its agent stopped ...", "  error     s3          its agent stopped ...",
			"  error     no server answers any more: ..."}},
		{"one of three", 3, func(server, path string) bool { return server == "s1" && afterLeader("", path) }, false, []string{
			"  ok        leader      s1", "  error     s1          its agent stopped to answer: ...", "  ok        s2          voter, not sealed", "  ok        c1   ready, eligible"}},
		{"HTTP 500", 3, nil, true, []string{
			"  ok        leader      s1", "  error     peers       HTTP 500: No cluster leader", "  error     autopilot   HTTP 500: No cluster leader", "  error     HTTP 500: No cluster leader",
			"  error     last backup   HTTP 500: No cluster leader", "  error     s2          its agent answers with an error: HTTP 500: No cluster leader; sees the leader", "  warn      c1   version of the running agent: HTTP 500: No cluster leader; running, v0.3.0"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newStatusServers(t, tt.servers, 1)
			c.silent = tt.silent
			for path := range c.api {
				if tt.http500 && afterLeader("", path) {
					c.api[path] = "< HTTP/1.1 500 Internal Server Error\nNo cluster leader"
				}
			}
			code, stdout, stderr := c.status()
			if code != exitChanges || stderr != "" {
				t.Errorf("exit code %d, stderr %q", code, stderr)
			}
			for _, w := range tt.want {
				start, open := strings.CutSuffix(w, "...")
				if !open {
					start += "\n"
				}
				if !strings.Contains(stdout, "\n"+start) {
					t.Errorf("no line %q in\n%s", w, stdout)
				}
			}
			code, stdout, _ = c.status("-o", "json")
			if res := readStatus(t, stdout); code != exitChanges || res.Level != engine.LevelError {
				t.Errorf("JSON: exit code %d, level %s", code, res.Level)
			}
		})
	}
}

// Every server is down: the nodes and the certificates of this machine are there.
func TestStatus_NoServer(t *testing.T) {
	c := newStatusCluster(t, 1)
	c.nodes["s1"].Stop()
	code, stdout, stderr := c.status()
	for _, w := range []string{"  error     s1   not reached: ", "  error     leader      no server was reached\n", "  unknown   s1          the node was not reached\n",
		"\nClients:\n  error     no server was reached\n", "  ok        cluster CA   ends on ", "  ok        node c1      ends on "} {
		if !strings.Contains(stdout, w) {
			t.Errorf("no %q in\n%s", w, stdout)
		}
	}
	if code != exitChanges || stderr != "" {
		t.Errorf("exit code %d, stderr %q", code, stderr)
	}
}

// What fails in the command itself is 1. A damaged list of the installed nodes is none: the
// nodes of the plan can be read. But the next apply needs it, so it is a line.
func TestStatus_LocalErrors(t *testing.T) {
	c := newStatusCluster(t, 1)
	c.write("empty", " \n")
	c.write("damaged.yaml", "metadata: {name: prod, region: eu, colour: red}\n")
	for _, tt := range []struct {
		args        []string
		key, stderr string
	}{
		{[]string{"--token-file", c.dir + "/missing"}, "", "--token-file: "},
		{[]string{"--token-file", c.dir + "/empty"}, "", "--token-file: "},
		{[]string{"--token-file="}, "", "--token-file names no file"},
		{nil, "no-key", ""},
		{[]string{"-c", c.dir + "/missing.yaml"}, "", ""},
		{[]string{"-c", c.dir + "/damaged.yaml"}, "", ""},
	} {
		t.Setenv("NORCA_DEPLOYER_SECRET_KEY", tt.key)
		if code, stdout, stderr := c.status(tt.args...); code != exitError || stdout != "" || !strings.HasPrefix(stderr, "[ERROR] "+tt.stderr) {
			t.Errorf("%q: exit code %d, stderr %q\n%s", tt.args, code, stderr, stdout)
		}
		// The document of a monitoring check never looks well.
		code, stdout, stderr := c.status(append([]string{"-o", "json"}, tt.args...)...)
		res := readStatus(t, stdout)
		if code != exitError || res.Error == "" || stderr != "[ERROR] "+res.Error+"\n" || res.Level != engine.LevelUnknown || res.Summary != (statusSummary{}) {
			t.Errorf("%q: exit code %d, stderr %q\n%s", tt.args, code, stderr, stdout)
		}
	}
	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", "")
	for _, args := range [][]string{{"-o", "yaml"}, {"x"}, {"--full"}} {
		if code, stdout, stderr := c.status(args...); code != exitUsage || stdout != "" || stderr == "" {
			t.Errorf("%q: exit code %d, stderr %q\n%s", args, code, stderr, stdout)
		}
	}
	if code, _, _ := execute(t, "status", "-c", filepath.Join(c.dir, "missing.yaml")); code != exitError {
		t.Errorf("no plan: exit code %d", code)
	}
	c.write(".norca-deployer/nodes-eu.json", "damaged")
	code, stdout, stderr := c.status()
	if code != exitChanges || stderr != "" || !strings.Contains(stdout, "\n  warn      installed nodes   ") || !strings.Contains(stdout, "\nStatus: 1 warning.\n") {
		t.Errorf("exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
}

// The name of the cluster in the head can be a secret too.
func TestStatus_SecretInHead(t *testing.T) {
	c := newStatusCluster(t, 0)
	c.changePlan("name: prod", "name: fake-login")
	for _, args := range [][]string{nil, {"-o", "json"}} {
		if _, stdout, _ := c.status(args...); strings.Contains(stdout, "fake-login") || !strings.Contains(stdout, "<not shown>") {
			t.Errorf("%q:\n%s", args, stdout)
		}
	}
}

// The token comes from the flag, then NORCA_TOKEN, then the stored one. An encrypted file is
// decrypted.
func TestStatus_Token(t *testing.T) {
	c := newStatusCluster(t, 0)
	used := func(args ...string) string {
		t.Helper()
		tokens := map[string]bool{}
		c.nodes["s1"].set(func(cmd string) (string, uint32, bool) {
			if _, name, ok := strings.Cut(cmd, "/cli-"); ok {
				env := c.nodes["s1"].content("/var/lib/norca-deployer/cli-" + name[:len("0123456789abcdef.env")])
				_, env, _ = strings.Cut(env, "NORCA_TOKEN='")
				env, _, _ = strings.Cut(env, "'")
				tokens[env] = true
			}
			return c.answer("s1", cmd)
		})
		if code, stdout, stderr := c.status(args...); code != exitOK || stderr != "" {
			t.Errorf("%q: exit code %d, stderr %q\n%s", args, code, stderr, stdout)
		}
		return strings.Join(slices.Sorted(maps.Keys(tokens)), ",")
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
	c.write("encrypted", encrypted)
	if got := used(); got != "the-token-stored" {
		t.Errorf("the stored token: %q", got)
	}
	t.Setenv("NORCA_TOKEN", "the-token-env")
	if got := used(); got != "the-token-env" {
		t.Errorf("NORCA_TOKEN: %q", got)
	}
	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", key)
	if got := used("--token-file", c.dir+"/encrypted"); got != "the-token-encrypted" {
		t.Errorf("an encrypted file: %q", got)
	}
}

// A text that is cut looks like a whole one, so an error of the write is an error.
func TestStatus_OutputNotWritten(t *testing.T) {
	c := newStatusCluster(t, 1)
	for _, args := range [][]string{nil, {"-o", "json"}} {
		_, whole, _ := c.status(args...)
		for _, n := range []int{0, len(whole) / 2, len(whole) - 1} {
			var stderr strings.Builder
			code := run(append([]string{"status", "-c", c.plan}, args...), &fullDisk{n}, &stderr)
			if code != exitError || !strings.Contains(stderr.String(), "no space left on device") {
				t.Errorf("%q after %d bytes: exit code %d, stderr %q", args, n, code, stderr.String())
			}
		}
	}
}

// An interrupt ends with 130, and what was read until then is there.
func TestStatus_Interrupt(t *testing.T) {
	c := newStatusCluster(t, 2)
	for _, format := range []string{formatText, formatJSON} {
		t.Run(format, func(t *testing.T) {
			sig := make(chan os.Signal, 2)
			old := notifyInterrupts
			t.Cleanup(func() { notifyInterrupts = old })
			notifyInterrupts = func(...os.Signal) (<-chan os.Signal, func()) { return sig, func() {} }
			hang := make(chan struct{})
			c.nodes["c2"].set(func(cmd string) (string, uint32, bool) {
				if strings.Contains(cmd, "/etc/os-release") {
					time.AfterFunc(700*time.Millisecond, func() { sig <- syscall.SIGINT })
					<-hang
				}
				return "", 0, false
			})
			time.AfterFunc(8*time.Second, func() { close(hang) })
			start := time.Now()
			code, stdout, stderr := c.status("-o", format)
			if time.Since(start) > 6*time.Second {
				t.Error("the command waited for the node")
			}
			if code != exitInterrupted || !strings.HasPrefix(stderr, "Interrupted: ") || !strings.Contains(stderr, "\n[ERROR] ") {
				t.Errorf("exit code %d, stderr %q", code, stderr)
			}
			if format == formatJSON {
				res := readStatus(t, stdout)
				if res.Error == "" || res.Summary.Complete || len(res.Nodes) != 3 || res.Nodes[2].Level != engine.LevelUnknown || res.Level == engine.LevelOK {
					t.Errorf("%s", stdout)
				}
				return
			}
			if !strings.Contains(stdout, "  unknown   c2   interrupted\n") || !strings.Contains(stdout, "  c1   ") || !strings.Contains(stdout, "\nStatus: not complete, because it was interrupted. ") {
				t.Errorf("%s", stdout)
			}
		})
	}
}

// No secret of the plan, of a node or of an answer is printed.
func TestStatus_NoSecret(t *testing.T) {
	const mark = "Zq7Mark"
	c := newStatusCluster(t, 3)
	c.changePlan("ssh_password: fake-login", "ssh_password: ssh-Zq7Mark-login")
	t.Setenv("NORCA_TOKEN", "api-Zq7Mark-token")
	c.nodes["c1"].put("/etc/norca.d/tls/client.pem", "-----BEGIN PRIVATE KEY-----\nkey-Zq7Mark\n-----END PRIVATE KEY-----\n")
	c.version["c2"] = "0.3.0 token=api-Zq7Mark-token"
	c.nodes["c3"].set(func(cmd string) (string, uint32, bool) {
		return "PASSWORD=probe-Zq7Mark https://bob:out-Zq7Mark@host/", 1, strings.Contains(cmd, "/etc/os-release")
	})
	c.edit("/v1/operator/backups", `"Status":"complete"`, `"Status":"failed","StatusDescription":"https://bob:out-Zq7Mark@s3/ secret_key=key-Zq7Mark"`)
	c.edit("/v1/nodes", `"Name":"c1"`, `"Name":"ssh-Zq7Mark-login"`)
	c.api["/v1/operator/seal"] = "< HTTP/1.1 500 Internal\ntoken=answer-Zq7Mark api-Zq7Mark-token"
	for _, format := range []string{formatText, formatJSON} {
		code, stdout, stderr := c.status("-o", format)
		if code != exitChanges || !strings.Contains(stdout, "HTTP 500") || !strings.Contains(stdout, "failed") {
			t.Errorf("exit code %d, stderr %q\n%s", code, stderr, stdout)
		}
		for _, text := range []string{stdout, stderr} {
			if i := strings.Index(text, mark); i >= 0 {
				t.Errorf("a secret: ...%s", text[max(0, i-200):i+len(mark)])
			}
		}
	}
}

// The text counts what is well and what is equal, and names the rest.
func TestStatusText_ManyNodes(t *testing.T) {
	report := &engine.StatusReport{}
	add := func(section *[]engine.StatusLine, n int, l engine.StatusLine) {
		for i := range n {
			l.Name = fmt.Sprintf("client-%05d", i)
			*section = append(*section, l)
		}
	}
	report.Nodes = []engine.StatusLine{{Level: engine.LevelError, Kind: "node", Name: "x", Detail: "not reached: y"}}
	add(&report.Nodes, 10000, engine.StatusLine{Level: engine.LevelOK, Kind: "node", Detail: "running"})
	add(&report.Nodes, 21, engine.StatusLine{Level: engine.LevelUnknown, Kind: "node", Detail: "version of the running agent: no token"})
	for i := range 21 {
		end := time.Date(2030, 1, 30-i, 0, 0, 0, 0, time.UTC)
		report.Certificates = append(report.Certificates, engine.StatusLine{Level: engine.LevelOK, Kind: "node_certificate", Name: fmt.Sprintf("node %d", i), Detail: "ends on " + end.Format(time.DateOnly), End: &end})
	}
	add(&report.Clients, 20, engine.StatusLine{Level: engine.LevelOK, Kind: "client", Detail: "ready"})
	report.Level = engine.LevelError
	var b strings.Builder
	statusText{&b}.write(&statusReading{report: report})
	got := b.String()
	for _, w := range []string{
		"\nNodes (10022):\n  error     x   not reached: y\n  ok        10000 lines (-o json names them)\n  unknown   21 lines: version of the running agent: no token (-o json names them)\n",
		"\nCertificates (21):\n  ok        21 lines, the first ends on 2030-01-10 (-o json names them)\n",
		"\nStatus: 1 error. 21 lines are unknown.\n",
	} {
		if !strings.Contains(got, w) {
			t.Errorf("no\n%s\nin\n%s", w, got)
		}
	}
	if strings.Count(got, "   ready\n") != 20 {
		t.Errorf("20 lines are written:\n%s", got)
	}
}

func TestStatus_Help(t *testing.T) {
	code, stdout, _ := execute(t, "status", "--help")
	for _, w := range []string{"ok", "warn", "error", "unknown", "Exit codes:\n  0  ", "\n  1  ", "\n  2  ", "130", "NORCA_TOKEN", "node:read", "operator:read", "backup:read", "30 days", "180 days", "--token-file", "--output"} {
		if !strings.Contains(stdout, w) {
			t.Errorf("the help has no %q:\n%s", w, stdout)
		}
	}
	if code != exitOK {
		t.Errorf("exit code %d", code)
	}
}
