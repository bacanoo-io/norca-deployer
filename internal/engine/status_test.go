// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-pki"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// threeServers has servers of which one can be down.
const threeServers = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
security: {tls_enabled: true}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1}
    - {host: 10.0.0.2, hostname: s2}
    - {host: 10.0.0.3, hostname: s3}
  clients:
    - {host: 10.0.1.1, hostname: c1}
`

// fakeClient is a client in the node list. Its meta is only there for a filter and for a
// request for the one client.
type fakeClient struct {
	ID, Name, Address, Status, SchedulingEligibility string
	Drain                                            bool
	Attributes                                       map[string]string
	ModifyIndex                                      uint64
	meta                                             map[string]string
}

// statusAPI is a cluster that answers the requests of a status on each of its servers.
type statusAPI struct {
	mu sync.Mutex
	// answers are those that are not the default, by "host path" or path without the
	// query.
	answers map[string]string
	clients []fakeClient
	records map[string]time.Time // the join records
	version string               // what the program says of itself
	// names are the names of the machines by their host, else the hostname of the plan.
	names map[string]string
	// clock is how far the clocks of the nodes are ahead.
	clock time.Duration
	// calls are the requests, each "host path?query".
	calls []string
}

// newStatusCluster is a cluster after an apply. Its agents run and are well. prepare gets it
// before the apply.
func newStatusCluster(t *testing.T, text string, prepare ...func(*readCluster)) (*readCluster, *statusAPI) {
	t.Helper()
	c := newReadCluster(t, text)
	for _, h := range c.hosts {
		agreeHost(h)
		var peers []string
		for _, n := range c.plan.Inventory.Masters {
			peers = append(peers, `"`+n.Host+`:4647"`)
		}
		answerFirst(h, func(cmd string) (string, error, bool) {
			return answer200 + "[" + strings.Join(peers, ",") + "]", nil, strings.Contains(cmd, peersPath)
		})
	}
	for _, f := range prepare {
		f(c)
	}
	c.apply(t)
	f := &statusAPI{answers: map[string]string{}, records: map[string]time.Time{}, version: "v0.2.0", names: map[string]string{}}
	for _, n := range c.plan.Inventory.Clients {
		f.clients = append(f.clients, client(n.Hostname))
	}
	for _, n := range slices.Concat(c.plan.Inventory.Masters, c.plan.Inventory.Clients) {
		f.names[n.Host] = n.Hostname
	}
	for host, h := range c.hosts {
		answerFirst(h, func(cmd string) (string, error, bool) {
			if strings.HasSuffix(cmd, "norca' version") || strings.HasSuffix(cmd, "norca.exe' version") {
				f.mu.Lock()
				defer f.mu.Unlock()
				return fmt.Sprintf("norca-name %s\r\nnorca-time %d\r\nNorca %s\nBuildDate x\n", f.names[host], time.Now().Add(f.clock).Unix(), f.version), nil, true
			}
			m := apiCallRe.FindStringSubmatch(cmd)
			if m == nil {
				return "", nil, false
			}
			for _, ext := range []string{"env", "body", "token"} {
				h.remove(callFile(cmd, ext))
			}
			if m[1] != "GET" {
				t.Errorf("status sends %s %s", m[1], m[2])
			}
			return f.answer(c.plan, host, m[2])
		})
	}
	return c, f
}

func client(name string) fakeClient {
	return fakeClient{ID: "id-" + name, Name: name, Address: "10.9.9.9", Status: "ready", SchedulingEligibility: "eligible", Attributes: map[string]string{"norca.version": "0.2.0"}}
}

// scaled is a client of node scaling whose certificate ends after left.
func scaledClient(name string, left time.Duration) fakeClient {
	c := client(name)
	c.meta = map[string]string{"norca.node_group": "edge", "norca.cert_expires": time.Now().Add(left).UTC().Format(time.RFC3339)}
	return c
}

var expiresRe = regexp.MustCompile(`matches "([^"]+)"$`)

func (f *statusAPI) answer(plan *config.DeploymentPlan, host, call string) (string, error, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, host+" "+call)
	path, query, _ := strings.Cut(call, "?")
	q, _ := url.ParseQuery(query)
	for _, key := range []string{host + " " + path, path} {
		if out, ok := f.answers[key]; ok {
			if strings.HasPrefix(out, "< HTTP/") {
				return out, errors.New("exit status 1"), true
			}
			return answer200 + out, nil, true
		}
	}
	reply := func(v any) (string, error, bool) {
		data, err := json.Marshal(v)
		return answer200 + string(data), err, true
	}
	type object = map[string]any
	leader := plan.Inventory.Masters[0].Host + ":4647"
	var servers []object
	var peers []string
	for i, n := range plan.Inventory.Masters {
		peers = append(peers, n.Host+":4647")
		servers = append(servers, object{"Name": n.Hostname + ".eu", "Address": n.Host + ":4647", "SerfStatus": "alive", "Leader": i == 0, "Voter": true, "Healthy": true, "Role": "voter", "Initialized": true,
			"Status": "alive", "Tags": map[string]string{"norca_vsn": "0.2.0", "rpc_addr": n.Host, "port": "4647"}})
	}
	switch path {
	case leaderPath:
		return reply(leader)
	case peersPath:
		return reply(peers)
	case selfPath:
		return reply(object{"Type": "management"})
	case membersPath:
		return reply(object{"Members": servers})
	case healthPath:
		return reply(object{"Healthy": true, "FailureTolerance": 1, "Servers": servers})
	case sealPath:
		return reply(object{"Servers": servers})
	case varsPath:
		records := []object{}
		for name, at := range f.records {
			records = append(records, object{"Path": "nodescaler/join/eu/" + name, "ModifyTime": at.UnixNano()})
		}
		if q.Get("namespace") != "norca-system" || q.Get("prefix") != "nodescaler/join/eu/" {
			records = nil
		}
		return reply(records)
	case nodesPath:
		var list []fakeClient
		for _, c := range f.clients {
			if filter := q.Get("filter"); filter != "" {
				re := expiresRe.FindStringSubmatch(filter)
				switch {
				case c.meta["norca.node_group"] == "",
					strings.Contains(filter, `"norca.identity"] == "join"`) && c.meta["norca.identity"] != "join",
					re != nil && !regexp.MustCompile(re[1]).MatchString(c.meta["norca.cert_expires"]):
					continue
				}
			}
			if c.ID >= q.Get("next_token") {
				list = append(list, c)
			}
		}
		slices.SortFunc(list, func(a, b fakeClient) int { return strings.Compare(a.ID, b.ID) })
		if n, _ := strconv.Atoi(q.Get("per_page")); n > 0 && len(list) > n {
			list = list[:n]
		}
		return reply(list)
	}
	if id, ok := strings.CutPrefix(path, "/v1/node/"); ok {
		for _, c := range f.clients {
			if c.ID == id {
				return reply(object{"ID": id, "Meta": c.meta})
			}
		}
	}
	return "< HTTP/1.1 404 Not Found\nno " + path, errors.New("exit status 1"), true
}

// status is Status, which must leave the hosts and the directory of the plan alone, print
// nothing and tell no secret.
func (c *readCluster) status(t *testing.T, r *Runner) *StatusReport {
	t.Helper()
	before := dirTree(t, c.plan.BaseDir())
	files := map[string]map[string][]byte{}
	for host, h := range c.hosts {
		files[host] = maps.Clone(h.files)
	}
	var res *StatusReport
	var err error
	if out := captureStdout(t, func() { res, err = r.Status(t.Context(), "") }); out != "" || err != nil {
		t.Fatalf("error %v, printed %q", err, out)
	}
	sameTree(t, before, dirTree(t, c.plan.BaseDir()))
	for host, h := range c.hosts {
		h.mu.Lock()
		if !maps.EqualFunc(files[host], h.files, slices.Equal[[]byte]) {
			t.Errorf("%s was written", host)
		}
		h.mu.Unlock()
	}
	return res
}

// linesOf are the lines of a section, each "level name: detail".
func linesOf(section []StatusLine) []string {
	var res []string
	for _, l := range section {
		res = append(res, dayRe.ReplaceAllString(l.Level+" "+l.Name+": "+l.Detail, "DATE"))
	}
	return res
}

var dayRe = regexp.MustCompile(`20\d\d-\d\d-\d\d`)

func setStatusLimit(t *testing.T, d time.Duration) {
	t.Helper()
	old := statusLimit
	statusLimit = d
	t.Cleanup(func() { statusLimit = old })
}

func count(calls []string, part string) int {
	n := 0
	for _, c := range calls {
		if strings.Contains(c, part) {
			n++
		}
	}
	return n
}

func TestStatus_AllWell(t *testing.T) {
	c, f := newStatusCluster(t, threeServers)
	res := c.status(t, c.runner())
	if res.Level != LevelOK {
		t.Errorf("level %s", res.Level)
	}
	sameLines(t, linesOf(res.Nodes), []string{"ok s1: running, v0.2.0", "ok s2: running, v0.2.0", "ok s3: running, v0.2.0", "ok c1: running, v0.2.0"})
	sameLines(t, linesOf(res.Servers), []string{"ok leader: s1", "ok peers: 3, as in the plan", "ok autopilot: healthy, 1 server can fail",
		"ok s1: leader, voter, not sealed", "ok s2: voter, not sealed", "ok s3: voter, not sealed"})
	sameLines(t, linesOf(res.Clients), []string{"ok c1: ready, eligible"})
	sameLines(t, linesOf(res.Certificates), []string{"ok cluster CA: ends on DATE", "ok node s1: ends on DATE", "ok node s2: ends on DATE", "ok node s3: ends on DATE", "ok node c1: ends on DATE"})
	if len(res.OtherNodes)+len(res.Backup) != 0 {
		t.Errorf("got %+v", res)
	}
	// Each server says what it sees of the leader. Everything else is asked once.
	if n := count(f.calls, leaderPath); n != 3 || len(f.calls) != 3+5 {
		t.Errorf("calls %q", f.calls)
	}
}

// A first server that is down, one whose agent is, and one that stops to answer in the
// middle: another server is asked.
func TestStatus_AnotherServer(t *testing.T) {
	t.Run("down", func(t *testing.T) {
		c, f := newStatusCluster(t, threeServers)
		r := c.runner()
		connect := r.connect
		r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
			if n.Hostname == "s1" {
				return nil, errors.New("no route to host")
			}
			return connect(n)
		}
		f.answers[leaderPath], f.answers[sealPath] = `"10.0.0.2:4647"`, `{"Servers":[{"Name":"s1","Error":"no answer"},{"Name":"s2"},{"Name":"s3"}]}`
		f.answers[healthPath] = "< HTTP/1.1 429 Too Many Requests\n" + `{"Healthy":false,"Servers":[{"Name":"s1.eu","SerfStatus":"failed","Voter":true},{"Name":"s2.eu","SerfStatus":"alive","Healthy":true,"Leader":true,"Voter":true},{"Name":"s3.eu","SerfStatus":"alive","Healthy":true,"Role":"standby"}]}`
		res := c.status(t, r)
		sameLines(t, linesOf(res.Nodes)[:2], []string{"error s1: not reached: connection error: no route to host", "ok s2: running, v0.2.0"})
		sameLines(t, linesOf(res.Servers), []string{"ok leader: s2", "ok peers: 3, as in the plan", "warn autopilot: not healthy, 0 servers can fail",
			"error s1: the other servers do not reach it (failed); seal: no answer; the node was not reached; voter", "ok s2: leader, voter, not sealed", "ok s3: no voter (standby), not sealed"})
		sameLines(t, linesOf(res.Clients), []string{"ok c1: ready, eligible"})
	})
	t.Run("sees no leader", func(t *testing.T) {
		c, f := newStatusCluster(t, threeServers)
		f.answers["10.0.0.1 "+leaderPath] = `""`
		res := c.status(t, c.runner())
		sameLines(t, linesOf(res.Servers)[:4], []string{"ok leader: s1", "ok peers: 3, as in the plan", "ok autopilot: healthy, 1 server can fail", "error s1: sees no leader; leader, voter, not sealed"})
		if n := count(f.calls, "10.0.0.1 "); n != 1 {
			t.Errorf("s1 was asked %d times: %q", n, f.calls)
		}
	})
	t.Run("do not agree", func(t *testing.T) {
		c, f := newStatusCluster(t, threeServers)
		f.answers["10.0.0.3 "+leaderPath] = `"10.0.0.3:4647"`
		sameLines(t, linesOf(c.status(t, c.runner()).Servers)[:1], []string{"warn leader: the servers do not agree: s1 sees s1, s2 sees s1, s3 sees s3"})
	})
	t.Run("hangs", func(t *testing.T) {
		setStatusLimit(t, 400*time.Millisecond)
		c, f := newStatusCluster(t, threeServers)
		end := make(chan struct{})
		t.Cleanup(func() { close(end) })
		answerFirst(c.hosts["10.0.0.1"], func(cmd string) (string, error, bool) {
			if strings.Contains(cmd, membersPath) {
				<-end
			}
			return "", nil, false
		})
		r := c.runner()
		start := time.Now()
		res, err := r.Status(t.Context(), "")
		if err != nil || time.Since(start) > 3*time.Second {
			t.Fatalf("error %v after %s", err, time.Since(start))
		}
		sameLines(t, linesOf(res.Clients), []string{"ok c1: ready, eligible"})
		sameLines(t, linesOf(res.Servers)[3:], []string{"error s1: its agent stopped to answer: the node gave no answer within 400ms; leader, voter, not sealed", "ok s2: voter, not sealed", "ok s3: voter, not sealed"})
		if res.Level != LevelError {
			t.Errorf("level %s", res.Level)
		}
		if count(f.calls, "10.0.0.2 "+membersPath) != 1 || count(f.calls, "10.0.0.1 "+healthPath) != 0 {
			t.Errorf("calls %q", f.calls)
		}
	})
}

// An HTTP status of 500 or more tells of the server that sent it, and not of the cluster: another
// one is asked, and the line of the first one says it. When all of them send one, all lines do.
func TestStatus_ServerHasErrors(t *testing.T) {
	const noLeader, broken = "< HTTP/1.1 500 Internal Server Error\nNo cluster leader", "< HTTP/1.1 503 Service Unavailable\nbroken"
	const said = "its agent answers with an error: HTTP 500: No cluster leader"
	well := []string{"ok leader: s1", "ok peers: 3, as in the plan", "ok autopilot: healthy, 1 server can fail"}
	t.Run("one", func(t *testing.T) {
		c, f := newStatusCluster(t, threeServers)
		for _, path := range []string{peersPath, membersPath, healthPath, nodesPath, sealPath} {
			f.answers["10.0.0.1 "+path] = noLeader
		}
		res := c.status(t, c.runner())
		sameLines(t, linesOf(res.Servers), append(slices.Clone(well), "error s1: "+said+"; leader, voter, not sealed", "ok s2: voter, not sealed", "ok s3: voter, not sealed"))
		sameLines(t, linesOf(res.Clients), []string{"ok c1: ready, eligible"})
		if res.Level != LevelError {
			t.Errorf("level %s", res.Level)
		}
		// It is asked last from then on.
		if count(f.calls, "10.0.0.1 ") != 2 || count(f.calls, "10.0.0.2 ") != 6 || count(f.calls, "10.0.0.3 ") != 1 {
			t.Errorf("calls %q", f.calls)
		}
	})
	t.Run("two, with an answer each", func(t *testing.T) {
		c, f := newStatusCluster(t, threeServers)
		f.answers["10.0.0.1 "+membersPath], f.answers["10.0.0.2 "+nodesPath] = noLeader, broken
		res := c.status(t, c.runner())
		sameLines(t, linesOf(res.Servers), append(slices.Clone(well), "error s1: "+said+"; leader, voter, not sealed",
			"error s2: its agent answers with an error: HTTP 503: broken; voter, not sealed", "ok s3: voter, not sealed"))
		sameLines(t, linesOf(res.Clients), []string{"ok c1: ready, eligible"})
	})
	t.Run("all, for one request", func(t *testing.T) {
		c, f := newStatusCluster(t, threeServers)
		f.answers[nodesPath] = noLeader
		res := c.status(t, c.runner())
		sameLines(t, linesOf(res.Servers), append(slices.Clone(well), "error s1: "+said+"; leader, voter, not sealed", "error s2: "+said+"; voter, not sealed", "error s3: "+said+"; voter, not sealed"))
		sameLines(t, linesOf(res.Clients), []string{"error : HTTP 500: No cluster leader"})
		if n := count(f.calls, nodesPath); n != 3 {
			t.Errorf("the node list was asked for %d times", n)
		}
	})
	t.Run("all, for the health and the seal", func(t *testing.T) {
		c, f := newStatusCluster(t, threeServers)
		f.answers[healthPath], f.answers[sealPath] = noLeader, noLeader
		sameLines(t, linesOf(c.status(t, c.runner()).Servers), []string{well[0], well[1], "error autopilot: HTTP 500: No cluster leader",
			"error s1: " + said + "; sees the leader", "error s2: " + said + "; sees the leader", "error s3: " + said + "; sees the leader"})
		f.answers[sealPath] = broken
		sameLines(t, linesOf(c.status(t, c.runner()).Servers)[3:4], []string{"error s1: " + said + "; seal: HTTP 503: broken; sees the leader"})
	})
	t.Run("one refuses the request", func(t *testing.T) { // so would the others
		c, f := newStatusCluster(t, threeServers)
		f.answers["10.0.0.1 "+nodesPath] = "< HTTP/1.1 429 Too Many Requests\nlater"
		res := c.status(t, c.runner())
		sameLines(t, linesOf(res.Servers), append(slices.Clone(well), "ok s1: leader, voter, not sealed", "ok s2: voter, not sealed", "ok s3: voter, not sealed"))
		sameLines(t, linesOf(res.Clients), []string{"error : HTTP 429: later"})
	})
	t.Run("one, and the next one stops to answer", func(t *testing.T) {
		setStatusLimit(t, 400*time.Millisecond)
		c, f := newStatusCluster(t, threeServers)
		f.answers["10.0.0.1 "+membersPath], f.answers["10.0.0.3 "+membersPath] = noLeader, broken
		end := make(chan struct{})
		t.Cleanup(func() { close(end) })
		answerFirst(c.hosts["10.0.0.2"], func(cmd string) (string, error, bool) {
			if strings.Contains(cmd, membersPath) {
				<-end
			}
			return "", nil, false
		})
		res, err := c.runner().Status(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		sameLines(t, linesOf(res.Servers)[2:], []string{well[2], "error s1: " + said + "; leader, voter, not sealed",
			"error s2: its agent stopped to answer: the node gave no answer within 400ms; voter, not sealed", "error s3: its agent answers with an error: HTTP 503: broken; voter, not sealed"})
		sameLines(t, linesOf(res.Nodes)[:1], []string{"warn s1: version of the running agent: HTTP 500: No cluster leader; running, v0.2.0"})
		sameLines(t, linesOf(res.Clients), []string{"ok c1: ready, eligible"})
	})
}

// What is unknown because nobody gave the means to look is LevelUnknown, and what is because
// something fails is not.
func TestStatus_LevelOf(t *testing.T) {
	for _, tt := range []struct {
		err        error
		want, side string
	}{
		{&levelError{LevelUnknown, "no token"}, LevelUnknown, LevelUnknown},
		{&rightError{rightNodes}, LevelUnknown, LevelUnknown},
		{errInterrupted, LevelUnknown, LevelUnknown},
		{&levelError{LevelWarn, "not yet"}, LevelWarn, LevelWarn},
		{&answerError{errNotFound}, LevelError, LevelWarn},
		{fmt.Errorf("no server answers any more: %w", errors.New("x")), LevelError, LevelWarn},
	} {
		if got, side := levelOf(tt.err), sideLevelOf(tt.err); got != tt.want || side != tt.side {
			t.Errorf("%v: %s and %s, want %s and %s", tt.err, got, side, tt.want, tt.side)
		}
	}
}

// Each request can fail alone, with an error of a server or an answer that nobody can read.
// The line of its fact says so, and needs attention. A missing right does not.
func TestStatus_RequestFails(t *testing.T) {
	const http500, text403 = "< HTTP/1.1 500 Internal Server Error\nbroken", "< HTTP/1.1 403 Forbidden\nPermission denied"
	section := func(res *StatusReport, name string) *StatusLine {
		for _, lines := range res.sections() {
			for i := range *lines {
				if l := &(*lines)[i]; l.Kind+" "+l.Name == name {
					return l
				}
			}
		}
		t.Fatalf("no line %q", name)
		return nil
	}
	for _, tt := range []struct {
		path, line, right string
		level             string
	}{
		{peersPath, "peers peers", "", LevelError},
		{membersPath, "node s1", rightNodes, LevelWarn},
		{healthPath, "autopilot autopilot", rightOperator, LevelError},
		{healthPath, "server s1", rightOperator, LevelError},
		{sealPath, "server s1", rightOperator, LevelError},
		{nodesPath, "client ", rightNodes, LevelError},
		{nodesPath, "node c1", rightNodes, LevelWarn},
		{backupsPath, "backup last backup", rightBackups, LevelError},
		{"/v1/node/id-ends", "scaled_certificate scaled machine ends", rightNodes, LevelError},
		{varsPath, "join_record scaled machine join", "to list the Variables", LevelError},
	} {
		c, f := newStatusCluster(t, threeServers)
		c.plan.Backup = &config.BackupConfig{Enabled: true}
		join := scaledClient("join", 0)
		join.meta["norca.identity"] = "join"
		f.clients = append(f.clients, scaledClient("ends", time.Hour), join)
		f.records["join"] = time.Now()
		for answer, want := range map[string]string{http500: "HTTP 500: broken", "nonsense": "an answer that cannot be read: "} {
			f.answers[tt.path] = answer
			if l := section(c.status(t, c.runner()), tt.line); l.Level != tt.level || !strings.Contains(l.Detail, want) {
				t.Errorf("%s: %s: got %s: %s", tt.path, answer, l.Level, l.Detail)
			}
		}
		if tt.right == "" {
			continue
		}
		f.answers[tt.path] = text403
		if l := section(c.status(t, c.runner()), tt.line); l.Level != LevelUnknown || !strings.Contains(l.Detail, "the token has no right "+tt.right) {
			t.Errorf("%s: 403: got %s: %s", tt.path, l.Level, l.Detail)
		}
	}
}

// A token that ended: the servers still know it for a while, and refuse every request.
func TestStatus_ExpiredToken(t *testing.T) {
	const text403 = "< HTTP/1.1 403 Forbidden\nPermission denied"
	c, f := newStatusCluster(t, threeServers)
	c.plan.Security.ACL = &config.ACLConfig{Enabled: true}
	run := func(token string) *StatusReport {
		t.Helper()
		res, err := c.runner().Status(t.Context(), token)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	end := time.Now().Add(-2 * time.Hour)
	f.answers[selfPath] = `{"Type":"client","ExpirationTime":"` + end.UTC().Format(time.RFC3339) + `"}`
	for _, path := range []string{nodesPath, membersPath, healthPath, sealPath} {
		f.answers[path] = text403
	}
	res := run("the-token")
	sameLines(t, linesOf(res.Servers)[:1], []string{"warn ACL token: it expired 2 hours ago"})
	sameLines(t, linesOf(res.Clients), []string{"unknown : the ACL token expired"})
	sameLines(t, linesOf(res.Servers)[4:5], []string{"unknown s1: health and seal: the ACL token expired; sees the leader"})
	// The clock of this machine is ahead, and the servers accept the token.
	f.answers = map[string]string{selfPath: f.answers[selfPath]}
	sameLines(t, linesOf(run("the-token").Servers)[:1], []string{"ok leader: s1"})

	// One that has some time left, and the token of a workload, which is no ACL token: the
	// requests tell what it may do. So they do when the servers cannot answer: that is their fault.
	for self, level := range map[string]string{`{"Type":"client","ExpirationTime":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`: LevelOK,
		`{"Type":"client","ExpirationTime":null}`: LevelOK, "< HTTP/1.1 404 Not Found\nACL token not found": LevelOK, "< HTTP/1.1 500 Internal Server Error\nbroken": LevelError} {
		f.answers = map[string]string{selfPath: self}
		res = run("the-token")
		if got := linesOf(res.Servers); res.Level != level || got[0] != "ok leader: s1" {
			t.Errorf("%s: level %s, %q", self, res.Level, got)
		}
		sameLines(t, linesOf(res.Clients), []string{"ok c1: ready, eligible"})
	}
	// One that the servers do not have any more: 404 as for a workload, but no request goes
	// through.
	f.answers = map[string]string{selfPath: "< HTTP/1.1 404 Not Found\nACL token not found"}
	for _, path := range []string{nodesPath, membersPath, healthPath, sealPath} {
		f.answers[path] = text403
	}
	res = run("the-token")
	sameLines(t, linesOf(res.Servers)[:1], []string{"warn ACL token: the cluster does not know it, or it has no right that status needs"})
	sameLines(t, linesOf(res.Clients), []string{"unknown : the token has no right node:read"})
	// It has one right.
	delete(f.answers, healthPath)
	if got := linesOf(run("the-token").Servers)[0]; got != "ok leader: s1" {
		t.Errorf("got %q", got)
	}

	f.answers[selfPath] = text403
	res = run("the-token")
	sameLines(t, linesOf(res.Servers)[:1], []string{"warn ACL token: the cluster does not accept it"})
	sameLines(t, linesOf(res.Clients), []string{"unknown : the cluster does not accept the ACL token"})
}

// The Rigger stack of the plan waits since a restore. A plan without one asks nothing.
func TestStatus_StackAfterRestore(t *testing.T) {
	c, f := newStatusCluster(t, threeServers)
	const path = "/v1/var/" + stackMarkPath
	of := func() string {
		t.Helper()
		for _, l := range c.status(t, c.runner()).Servers {
			if l.Kind == "rigger_stack" {
				return l.Level + " " + l.Name + ": " + l.Detail
			}
		}
		return ""
	}
	f.answers[path] = "< HTTP/1.1 403 Forbidden\nPermission denied"
	if got := of(); got != "" {
		t.Errorf("a plan without a stack: %s", got)
	}
	c.plan.Rigger = &config.RiggerConfig{StackDir: "stack"}
	if got, want := of(), "unknown Rigger stack: the token has no right to read the Variable "+stackMarkPath+" in the namespace default"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	f.answers[path] = "< HTTP/1.1 404 Not Found\nvariable not found"
	if got := of(); got != "" {
		t.Errorf("without a mark: %s", got)
	}
	for _, answer := range []string{"< HTTP/1.1 500 Internal Server Error\nvariable error: decrypt: no such key \"37f2\" in keyring", `{"ModifyIndex":3,"Items":{"restore":"{"}}`} {
		f.answers[path] = answer
		if got := of(); !strings.Contains(got, "cannot be read") || !strings.Contains(got, "`norca var purge -region=") {
			t.Errorf("a mark that nobody can read: %s", got)
		}
	}
	f.answers[path] = `{"ModifyIndex":3,"Items":{"restore":"{\"backup\":\"b1\",\"backup_time\":\"2026-12-24T14:00:00Z\",\"started_at\":\"2026-12-30T09:15:00Z\"}"}}`
	if got, want := of(), "warn Rigger stack: an apply leaves it out: the restore of 2026-12-30 09:15 UTC brought the releases of the backup b1 back"; !strings.HasPrefix(got, want) ||
		!strings.Contains(got, "`norca-deployer apply --after-restore` applies it") {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A text of a server that never ends must not fill the output, once for each line.
func TestStatus_LongText(t *testing.T) {
	c, f := newStatusCluster(t, threeServers)
	c.plan.Backup = &config.BackupConfig{Enabled: true}
	long := strings.Repeat("ő", 100_000)
	f.answers[healthPath] = "< HTTP/1.1 500 Internal Server Error\n" + long
	f.answers[nodesPath] = `[{"ID":"id-c1","Name":"c1","Status":"` + long + `"},{"ID":"x","Name":"` + long + `","Address":"10.0.9.9\u202e` + long + `","Status":"ready"}]`
	f.answers[backupsPath] = `{"Backups":[{"ID":"b","Status":"failed","StatusDescription":"` + long + `"}]}`
	res := c.status(t, c.runner())
	for _, section := range res.sections() {
		for _, l := range *section {
			for _, text := range []string{l.Name, l.Detail, l.Status, l.Host} {
				if n := len([]rune(text)); n > 1100 || strings.Contains(text, "\u202e") {
					t.Errorf("%s: %d characters, %.20q", l.Kind, n, text)
				}
			}
		}
	}
	if got := res.OtherNodes[0].Host; !strings.HasPrefix(got, "10.0.9.9") || !strings.HasSuffix(got, " more characters)") {
		t.Errorf("host %q", got)
	}
	// The rest of a line is still there.
	if got := linesOf(res.Servers)[3]; !strings.HasPrefix(got, "error s1: its agent answers with an error: HTTP 500: őő") || !strings.HasSuffix(got, "ő... (99700 more characters); sees the leader, not sealed") {
		t.Errorf("got %.100s ... %s", got, got[max(0, len(got)-100):])
	}
}

func TestStatus_Cut(t *testing.T) {
	for text, want := range map[string]string{"": "", "árvíz": "árvíz", "árvízt": "árvíz... (1 more characters)", "ő": "ő"} {
		if got := cut(text, 5); got != want {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
}

// The stored token: nobody gave the master key, or it is not the right one.
func TestStatus_StoredToken(t *testing.T) {
	vault := func() *crypto.Vault {
		_, raw, err := crypto.GenerateMasterKey()
		if err != nil {
			t.Fatal(err)
		}
		v, err := crypto.NewVault(raw)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	right := vault()
	encrypted, err := right.Encrypt("the-token")
	if err != nil {
		t.Fatal(err)
	}
	c, _ := newStatusCluster(t, threeServers)
	c.plan.Security.ACL = &config.ACLConfig{Enabled: true, ManagementTokenOutput: "token"}
	writeFiles(t, c.plan.BaseDir(), map[string]string{"token": encrypted})
	for _, tt := range []struct {
		vault         *crypto.Vault
		first, client string
	}{
		{nil, "ok leader: s1", "unknown : the stored management token: "},
		{vault(), "warn ACL token: the stored management token: ", "unknown : no token"},
		{right, "ok leader: s1", "ok c1: ready, eligible"},
	} {
		r := c.runner()
		r.vault = tt.vault
		res := c.status(t, r)
		if first, cl := linesOf(res.Servers)[0], linesOf(res.Clients)[0]; !strings.HasPrefix(first, tt.first) || !strings.HasPrefix(cl, tt.client) {
			t.Errorf("got %q and %q, want %q and %q", first, cl, tt.first, tt.client)
		}
	}
}

// No server answers: each fact says why it is unknown, and what the nodes know is there.
func TestStatus_NoServerAnswers(t *testing.T) {
	c, f := newStatusCluster(t, threeServers)
	f.answers[leaderPath] = "< HTTP/1.1 500 Internal Server Error\nbroken"
	res := c.status(t, c.runner())
	sameLines(t, linesOf(res.Servers), []string{"error leader: no server answers", "error peers: no server answers", "error autopilot: no server answers",
		"error s1: its agent does not answer: HTTP 500: broken; health and seal: no server answers", "error s2: its agent does not answer: HTTP 500: broken; health and seal: no server answers",
		"error s3: its agent does not answer: HTTP 500: broken; health and seal: no server answers"})
	sameLines(t, linesOf(res.Clients), []string{"error : no server answers"})
	sameLines(t, linesOf(res.Nodes)[3:], []string{"warn c1: version of the running agent: no server answers; running, v0.2.0"})
}

// Without a leader the servers are asked for what each of them has.
func TestStatus_NoLeader(t *testing.T) {
	c, f := newStatusCluster(t, threeServers)
	f.answers[leaderPath] = `""`
	res := c.status(t, c.runner())
	sameLines(t, linesOf(res.Servers)[:4], []string{"error leader: the servers have no leader", "ok peers: 3, as in the plan", "unknown autopilot: not asked: no leader", "error s1: sees no leader; not sealed"})
	sameLines(t, linesOf(res.Clients), []string{"ok c1: ready, eligible"})
	for _, call := range f.calls {
		if !strings.Contains(call, "stale") {
			t.Errorf("%s waits for a leader", call)
		}
	}
	if count(f.calls, healthPath) != 0 {
		t.Errorf("calls %q", f.calls)
	}
}

// The seal, the health and the clocks of the servers.
func TestStatus_Servers(t *testing.T) {
	c, f := newStatusCluster(t, threeServers)
	f.answers[sealPath] = `{"Servers":[{"Name":"s1","Sealed":true,"Threshold":3,"Progress":1},{"Name":"s2","SecretCoreRecovery":true},{"Name":"s3","SecretCoreInitialized":true,"SecretCoreSealed":true}]}`
	f.answers[healthPath] = `{"Healthy":true,"FailureTolerance":1,"Servers":[{"Name":"s1.eu","SerfStatus":"alive","Healthy":true,"Leader":true,"Voter":true},` +
		`{"Name":"s2.eu","SerfStatus":"alive","Healthy":true,"Voter":true,"ClockDiffers":true,"ClockAhead":"7s"},{"Name":"s9.eu","SerfStatus":"left","Healthy":false,"Voter":true}]}`
	f.answers[peersPath] = `["10.0.0.1:4647","10.0.0.3:4647"]`
	res := c.status(t, c.runner())
	sameLines(t, linesOf(res.Servers), []string{"ok leader: s1", "warn peers: 2, the plan has 3 servers", "ok autopilot: healthy, 1 server can fail",
		"error s1: sealed (1 of 3 shares entered); leader, voter",
		"warn s2: its clock differs from that of the leader by 7s; the secret store needs a recovery; voter, not sealed",
		"error s3: the servers do not know it; the secret store is sealed; not sealed",
		"warn s9: it is not in the plan; the other servers do not reach it (left); voter"})
	if s := res.Servers[3]; s.Sealed == nil || !*s.Sealed || s.Leader == nil || !*s.Leader || s.Healthy == nil || !*s.Healthy {
		t.Errorf("got %+v", s)
	}

	f.answers[sealPath] = `{"Servers":[{"Name":"s1"},{"Name":"s2","Error":"no route"}]}`
	delete(f.answers, healthPath)
	sameLines(t, linesOf(c.status(t, c.runner()).Servers)[3:], []string{"ok s1: leader, voter, not sealed", "warn s2: seal: no route; voter", "warn s3: seal: the servers do not know it; voter"})

	f.answers[healthPath] = "< HTTP/1.1 429 Too Many Requests\n" + `{"Healthy":false,"FailureTolerance":0}`
	sameLines(t, linesOf(c.status(t, c.runner()).Servers)[2:3], []string{"warn autopilot: the leader has not looked at the servers yet"})
}

// The status of a client, and one that has more than one entry in the node list.
func TestStatus_Clients(t *testing.T) {
	c, f := newStatusCluster(t, threeServers)
	c.plan.Inventory.Masters[1].ClientSettings = &config.ClientSettings{}
	old, drains := client("c1"), client("s2")
	old.ID, old.Status, old.ModifyIndex, old.Attributes = "id-0", "down", 99, map[string]string{"norca.version": "0.1.0"}
	drains.Drain, drains.SchedulingEligibility = true, "ineligible"
	f.clients = append(f.clients, old, drains)
	res := c.status(t, c.runner())
	sameLines(t, linesOf(res.Clients), []string{"warn s2: ready, draining", "ok c1: ready, eligible, and 1 more entry of this name, down"})
	sameLines(t, linesOf(res.OtherNodes), nil)
	sameLines(t, linesOf(res.Nodes)[3:], []string{"ok c1: running, v0.2.0"})
	for status, want := range map[string]string{"down": "error c1: down, eligible", "disconnected": "error c1: disconnected, eligible", "initializing": "warn c1: initializing, eligible"} {
		f.clients = []fakeClient{client("c1"), drains}
		f.clients[0].Status = status
		sameLines(t, linesOf(c.status(t, c.runner()).Clients)[1:], []string{want})
	}
	if l := res.Clients[1]; l.ID != "id-c1" || l.Status != "ready" || l.Eligibility != "eligible" {
		t.Errorf("got %+v", l)
	}
}

// A node without a hostname in the plan has the name of its machine, so its address tells.
func TestStatus_NoHostname(t *testing.T) {
	c, f := newStatusCluster(t, threeServers)
	c.plan.Inventory.Clients[0].Hostname, c.plan.Inventory.Masters[0].Hostname = "", ""
	f.clients[0].Name, f.clients[0].Address = "machine", "10.0.1.1"
	f.answers[healthPath] = `{"Healthy":true,"Servers":[{"Name":"other.eu","Address":"10.0.0.1:4647","SerfStatus":"alive","Healthy":true,"Leader":true,"Voter":true}]}`
	res := c.status(t, c.runner())
	sameLines(t, linesOf(res.Clients), []string{"ok 10.0.1.1: ready, eligible"})
	sameLines(t, linesOf(res.Servers)[3:4], []string{"ok 10.0.0.1: leader, voter, not sealed"})
	f.clients[0].Address = "10.0.1.7"
	sameLines(t, linesOf(c.status(t, c.runner()).Clients), []string{"error 10.0.1.1: the servers do not know it"})
}

// Machines of one image have one name. The address of the plan tells which entry is which, and
// one that is down does not hide behind another one that lives.
func TestStatus_OneNameTwoAddresses(t *testing.T) {
	c, f := newStatusCluster(t, threeServers+"    - {host: 10.0.1.2, hostname: c2}\n")
	entry := func(id, address, status, version string) fakeClient {
		n := client("localhost")
		n.ID, n.Address, n.Status, n.Attributes = id, address, status, map[string]string{"norca.version": version}
		return n
	}
	for i := range c.plan.Inventory.Clients {
		n := &c.plan.Inventory.Clients[i]
		n.Hostname, f.names[n.Host] = "", "localhost"
	}
	for _, tt := range []struct {
		name            string
		entries         []fakeClient
		clients, agents []string
		ids             string
		others          []string
	}{
		{"one is down", []fakeClient{entry("a", "10.0.1.1", "ready", "0.2.0"), entry("b", "10.0.1.2", "down", "0.2.0")},
			[]string{"ok 10.0.1.1: ready, eligible, and 1 more entry of this name, down", "error 10.0.1.2: down, eligible; 1 more entry of this name, not down"},
			[]string{"0.2.0", "0.2.0"}, "a b", nil},
		{"both live, with another version", []fakeClient{entry("a", "10.0.1.1", "ready", "0.2.0"), entry("b", "10.0.1.2", "ready", "0.1.0")},
			[]string{"warn 10.0.1.1: 1 more entry of this name, not down; ready, eligible", "warn 10.0.1.2: 1 more entry of this name, not down; ready, eligible"},
			[]string{"0.2.0", "0.1.0"}, "a b", nil},
		{"one was installed again", []fakeClient{entry("0", "10.0.1.2", "down", "0.1.0"), entry("a", "10.0.1.1", "ready", "0.2.0"), entry("b", "10.0.1.2", "ready", "0.2.0")},
			[]string{"warn 10.0.1.1: 1 more entry of this name, not down; ready, eligible, and 1 more entry of this name, down",
				"warn 10.0.1.2: 1 more entry of this name, not down; ready, eligible, and 1 more entry of this name, down"},
			[]string{"0.2.0", "0.2.0"}, "a b", nil},
		// The entry of a machine that the plan does not have is no proof for one that it has.
		{"one is not there", []fakeClient{entry("a", "10.0.1.1", "ready", "0.2.0")},
			[]string{"ok 10.0.1.1: ready, eligible", "error 10.0.1.2: the servers do not know it"}, []string{"0.2.0", ""}, "a ", nil},
		{"none is there, but a third one", []fakeClient{entry("x", "10.0.1.9", "ready", "0.2.0")},
			[]string{"error 10.0.1.1: the servers do not know it", "error 10.0.1.2: the servers do not know it"}, []string{"", ""}, " ",
			[]string{"ok localhost: joined by hand, ready, eligible"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f.clients = tt.entries
			res := c.status(t, c.runner())
			sameLines(t, linesOf(res.Clients), tt.clients)
			sameLines(t, linesOf(res.OtherNodes), tt.others)
			if got := res.Clients[0].ID + " " + res.Clients[1].ID; got != tt.ids {
				t.Errorf("IDs %q, want %q", got, tt.ids)
			}
			for i, want := range tt.agents {
				if got := res.Nodes[3+i].VersionAgent; got != withV(want) {
					t.Errorf("client %d: version of the agent %q, want %q", i+1, got, withV(want))
				}
			}
		})
	}
}

// dnsServers is a plan that says nothing of the names and the addresses in the cluster: its
// hosts are names of the DNS.
const dnsServers = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
security: {tls_enabled: true}
network: {bind_address: 0.0.0.0}
inventory:
  masters: [{host: srv1.example.com}, {host: srv2.example.com}, {host: srv3.example.com}]
  clients: [{host: work1.example.com}]
`

// dnsAnswers are the answers of the servers of dnsServers, which have IP addresses.
func (f *statusAPI) dnsAnswers() {
	var servers, peers []string
	for i := range 3 {
		addr := fmt.Sprintf("10.0.0.%d", i+1)
		peers = append(peers, `"`+addr+`:4647"`)
		servers = append(servers, fmt.Sprintf(`{"Name":"m%d.eu","Address":"%s:4647","SerfStatus":"alive","Healthy":true,"Voter":true,"Leader":%t,"Tags":{"norca_vsn":"0.2.0","rpc_addr":%[2]q,"port":"4647"}}`, i+1, addr, i == 0))
	}
	list := strings.Join(servers, ",")
	f.answers[leaderPath], f.answers[peersPath] = `"10.0.0.1:4647"`, "["+strings.Join(peers, ",")+"]"
	f.answers[healthPath], f.answers[membersPath], f.answers[sealPath] = `{"Healthy":true,"FailureTolerance":1,"Servers":[`+list+`]}`, `{"Members":[`+list+`]}`, `{"Servers":[`+list+`]}`
	f.clients = []fakeClient{client("w1")}
}

// A node without a hostname in the plan is asked for the name of its machine, which its agent
// has then.
func TestStatus_NameOfMachine(t *testing.T) {
	c, f := newStatusCluster(t, dnsServers)
	f.dnsAnswers()
	f.names = map[string]string{"srv1.example.com": "m1", "srv2.example.com": "m2", "srv3.example.com": "m3", "work1.example.com": "w1"}
	res := c.status(t, c.runner())
	sameLines(t, linesOf(res.Servers), []string{"ok leader: m1", "ok peers: 3, as in the plan", "ok autopilot: healthy, 1 server can fail",
		"ok srv1.example.com: leader, voter, not sealed", "ok srv2.example.com: voter, not sealed", "ok srv3.example.com: voter, not sealed"})
	sameLines(t, linesOf(res.Clients), []string{"ok work1.example.com: ready, eligible"})
	if res.Level != LevelOK || len(res.OtherNodes) != 0 {
		t.Errorf("level %s, %+v", res.Level, res.OtherNodes)
	}
	// A client that the servers do not have is still an error.
	f.names["work1.example.com"] = "w2"
	sameLines(t, linesOf(c.status(t, c.runner()).Clients), []string{"error work1.example.com: the servers do not know it"})
}

// Without the name nobody can say which server is which. That is no fault of the cluster, and
// no server is called one that the plan does not have.
func TestStatus_NoNameOfMachine(t *testing.T) {
	c, f := newStatusCluster(t, dnsServers)
	f.dnsAnswers()
	res := c.status(t, c.runner())
	const why = "the plan has no hostname and no IP address for it, and the node did not say its name"
	sameLines(t, linesOf(res.Servers)[2:], []string{"ok autopilot: healthy, 1 server can fail", "unknown srv1.example.com: health and seal: " + why,
		"unknown srv2.example.com: health and seal: " + why, "unknown srv3.example.com: health and seal: " + why})
	sameLines(t, linesOf(res.Clients), []string{"unknown work1.example.com: " + why})
	sameLines(t, linesOf(res.OtherNodes), []string{"ok w1: perhaps a node of the plan without a hostname, ready, eligible"})
	sameLines(t, linesOf(res.Nodes)[2:], []string{"unknown srv3.example.com: version of the running agent: " + why + "; running, v0.2.0",
		"unknown work1.example.com: version of the running agent: " + why + "; running, v0.2.0"})
	if res.Level != LevelUnknown {
		t.Errorf("level %s", res.Level)
	}
}

// The servers write a name with the region behind it, or without it. A hostname can end like
// the region too, and a name can be the start of another one.
func TestStatus_HostnameWithRegion(t *testing.T) {
	c, f := newStatusCluster(t, strings.NewReplacer("hostname: s1", "hostname: s1.eu", "hostname: s2", "hostname: s10").Replace(threeServers))
	f.answers[sealPath] = `{"Servers":[{"Name":"s1.eu","Sealed":true},{"Name":"s10"},{"Name":"s3.eu"}]}`
	res := c.status(t, c.runner())
	sameLines(t, linesOf(res.Servers)[2:], []string{"ok autopilot: healthy, 1 server can fail", "error s1.eu: sealed; leader, voter", "ok s10: voter, not sealed", "ok s3: voter, not sealed"})
	s := c.runner()
	run := &statusRun{Runner: s}
	node := &nodeState{target: &target{node: &config.NodeConfig{Hostname: "s1"}}}
	for name, want := range map[string]bool{"s1": true, "s1.eu": true, "s10": false, "s10.eu": false, "s": false, "s1.us": false, "s1.eu.eu": false, "": false} {
		if got := run.isServer(node, name, ""); got != want {
			t.Errorf("s1 is %q: %t", name, got)
		}
	}
}

// A server that is in Raft and that the others do not see has no name in the answer.
func TestStatus_ServerWithoutName(t *testing.T) {
	c, f := newStatusCluster(t, threeServers)
	health := func(address string) {
		f.answers[healthPath] = `{"Healthy":false,"Servers":[{"Name":"s1.eu","Address":"10.0.0.1:4647","SerfStatus":"alive","Healthy":true,"Leader":true,"Voter":true},` +
			`{"Name":"s2.eu","Address":"10.0.0.2:4647","SerfStatus":"alive","Healthy":true,"Voter":true},{"Name":"","Address":"` + address + `","Voter":true}]}`
	}
	health("10.0.0.3:4647")
	sameLines(t, linesOf(c.status(t, c.runner()).Servers)[3:], []string{"ok s1: leader, voter, not sealed", "ok s2: voter, not sealed", "error s3: the other servers do not reach it (none); voter, not sealed"})
	health("10.0.0.9:4647")
	sameLines(t, linesOf(c.status(t, c.runner()).Servers)[5:], []string{"error s3: the servers do not know it; not sealed", "warn 10.0.0.9:4647: it is not in the plan; the other servers do not reach it (none); voter"})
	// The plan does not tell the addresses, so it can be a server of the plan.
	c.plan.Network.InterfacePrefix = "wg"
	sameLines(t, linesOf(c.status(t, c.runner()).Servers)[6:], []string{"warn 10.0.0.9:4647: the other servers do not know its name; the other servers do not reach it (none); voter"})
}

// The number of the Raft peers can be right with one of them wrong.
func TestStatus_Peers(t *testing.T) {
	c, f := newStatusCluster(t, threeServers)
	line := func() string { return linesOf(c.status(t, c.runner()).Servers)[1] }
	for answer, want := range map[string]string{
		`["10.0.0.1:4647","10.0.0.2:4647","10.0.0.9:4647"]`:                  "warn peers: 3, but 10.0.0.9:4647 is not in the plan",
		`["10.0.0.1:4647","10.0.0.2:4647","10.0.0.3:4647","[fd00::9]:4647"]`: "warn peers: 4, the plan has 3 servers; [fd00::9]:4647 is not in the plan",
		`["10.0.0.1:4647","10.0.0.8:4647","10.0.0.9:4647"]`:                  "warn peers: 3, but 10.0.0.8:4647, 10.0.0.9:4647 are not in the plan",
	} {
		f.answers[peersPath] = answer
		if got := line(); got != want {
			t.Errorf("%s: got %q, want %q", answer, got, want)
		}
	}
	// A server of the plan with another address, and one that the servers name.
	f.answers[peersPath] = `["10.0.0.1:4647","10.0.0.2:4647","10.8.0.3:4647"]`
	member := func(name string) {
		f.answers[membersPath] = `{"Members":[{"Name":"` + name + `.eu","Tags":{"rpc_addr":"10.8.0.3","port":"4647"}}]}`
	}
	member("s3")
	if got := line(); got != "ok peers: 3, as in the plan" {
		t.Errorf("got %q", got)
	}
	member("s7")
	if got := line(); got != "warn peers: 3, but s7 is not in the plan" {
		t.Errorf("got %q", got)
	}
	// The plan does not have the addresses, and nobody may see the names: the number is all.
	c.plan.Network.InterfacePrefix, f.answers[membersPath] = "wg", "< HTTP/1.1 403 Forbidden\nPermission denied"
	if got := line(); got != "ok peers: 3, as many as in the plan" {
		t.Errorf("got %q", got)
	}
}

// The addresses of the plan are not those of the cluster when an interface is matched. And an
// IPv6 address has more than one form.
func TestStatus_Addresses(t *testing.T) {
	c, f := newStatusCluster(t, threeServers)
	f.dnsAnswers()
	for i := range c.plan.Inventory.Masters {
		n := &c.plan.Inventory.Masters[i]
		n.Hostname, n.ClusterAddress = "", []string{"10.0.0.2", "10.0.0.3", "10.0.0.1"}[i]
		f.names[n.Host] = fmt.Sprintf("m%d", i+1)
	}
	c.plan.Network.InterfacePrefix = "wg"
	res := c.status(t, c.runner())
	sameLines(t, linesOf(res.Servers)[3:4], []string{"ok 10.0.0.1: leader, voter, not sealed"})
	sameLines(t, linesOf(res.Servers)[:1], []string{"ok leader: m1"})

	c, f = newStatusCluster(t, threeServers)
	n := &c.plan.Inventory.Masters[0]
	n.Hostname, n.ClusterAddress, f.names[n.Host] = "", "fd00:0:0:0:0:0:0:1", ""
	f.answers[healthPath] = `{"Healthy":true,"Servers":[{"Name":"x.eu","Address":"[fd00::1]:4647","SerfStatus":"alive","Healthy":true,"Leader":true,"Voter":true}]}`
	f.answers[sealPath] = `{"Servers":[{"Name":"x","Address":"[fd00::1]:4647"}]}`
	res = c.status(t, c.runner())
	sameLines(t, linesOf(res.Servers)[3:4], []string{"ok 10.0.0.1: leader, voter, not sealed"})
}

// The nodes say their time beside their version. A clock that is far from that of this
// machine makes each end of a certificate doubtful.
func TestStatus_Clock(t *testing.T) {
	c, f := newStatusCluster(t, threeServers)
	for off, want := range map[time.Duration]string{
		0: "ok c1: running, v0.2.0", 4 * time.Minute: "ok c1: running, v0.2.0", -4 * time.Minute: "ok c1: running, v0.2.0",
		6*time.Minute + 30*time.Second: "warn c1: its clock is 6 minutes ahead of the one of this machine; running, v0.2.0",
		-60*day - time.Hour:            "warn c1: its clock is 60 days behind the one of this machine; running, v0.2.0",
	} {
		f.clock = off
		sameLines(t, linesOf(c.status(t, c.runner()).Nodes)[3:], []string{want})
	}
}

// The node list comes in pages, each once.
func TestStatus_Pages(t *testing.T) {
	old := nodesPerPage
	nodesPerPage = 3
	t.Cleanup(func() { nodesPerPage = old })
	c, f := newStatusCluster(t, threeServers)
	for i := range 6 {
		f.clients = append(f.clients, client(fmt.Sprintf("x%d", i)))
	}
	res := c.status(t, c.runner())
	if len(res.OtherNodes) != 6 || res.Level != LevelOK {
		t.Errorf("got %+v", res.OtherNodes)
	}
	if n := count(f.calls, nodesPath) - count(f.calls, "filter="); n != 3 {
		t.Errorf("%d pages: %q", n, f.calls)
	}
	// Servers that do not know pages would answer for ever.
	f.answers[nodesPath] = `[{"ID":"a","Name":"a"},{"ID":"b","Name":"b"},{"ID":"c","Name":"c"}]`
	sameLines(t, linesOf(c.status(t, c.runner()).Clients), []string{"error : the servers sent the same page of the node list again"})
}

// Images with one host name, or a machine that was installed again: the entry that lives is
// shown, and the text tells of the others. Of two that are down it is the newer one.
func TestStatus_SameName(t *testing.T) {
	c, f := newStatusCluster(t, threeServers)
	entry := func(id, status string, index uint64) fakeClient {
		n := client("x")
		n.ID, n.Status, n.ModifyIndex = id, status, index
		return n
	}
	for _, tt := range []struct {
		entries []fakeClient
		want    string
		id      string
	}{
		{[]fakeClient{entry("a", "ready", 1), entry("b", "down", 9)}, "ok x: joined by hand, ready, eligible, and 1 more entry of this name, down", "a"},
		{[]fakeClient{entry("a", "down", 9), entry("b", "ready", 1), entry("c", "down", 3)}, "ok x: joined by hand, ready, eligible, and 2 more entries of this name, down", "b"},
		{[]fakeClient{entry("a", "ready", 1), entry("b", "ready", 2)}, "warn x: 1 more entry of this name, not down; joined by hand, ready, eligible", "b"},
		{[]fakeClient{entry("a", "down", 5), entry("b", "down", 7), entry("c", "down", 6)}, "warn x: joined by hand, down, eligible; and 2 more entries of this name, down", "b"},
	} {
		f.clients = append([]fakeClient{client("c1")}, tt.entries...)
		res := c.status(t, c.runner())
		sameLines(t, linesOf(res.OtherNodes), []string{tt.want})
		if len(res.OtherNodes) == 1 && res.OtherNodes[0].ID != tt.id {
			t.Errorf("%s: shown is %s", tt.want, res.OtherNodes[0].ID)
		}
	}
	// A node of the plan too: two machines that live with one name take work from each other.
	other := client("c1")
	other.ID, other.ModifyIndex = "id-second", 0
	f.clients = []fakeClient{client("c1"), other}
	sameLines(t, linesOf(c.status(t, c.runner()).Clients), []string{"warn c1: 1 more entry of this name, not down; ready, eligible"})
}

const day = 24 * time.Hour

// The machines of node scaling, and those that somebody joined by hand.
func TestStatus_Scaled(t *testing.T) {
	c, f := newStatusCluster(t, threeServers)
	c.plan.NodeScaling = &config.NodeScalingConfig{Enabled: true}
	down, join, old, lost, none := scaledClient("down", 40*day), scaledClient("join", 0), scaledClient("old-join", 0), scaledClient("lost-join", 0), scaledClient("none", 0)
	down.Status = "down"
	delete(none.meta, "norca.cert_expires")
	for _, m := range []fakeClient{join, old, lost} {
		delete(m.meta, "norca.cert_expires")
		m.meta["norca.identity"] = "join"
	}
	f.clients = append(f.clients, client("hand"), scaledClient("fine", 6*day+time.Hour), scaledClient("ends", 4*day+time.Hour), scaledClient("ended", -time.Hour), down, join, old, lost, none)
	f.records["join"], f.records["old-join"] = time.Now().Add(-50*time.Hour), time.Now().Add(-8*day)
	res := c.status(t, c.runner())
	sameLines(t, linesOf(res.OtherNodes), []string{"warn down: node scaling, down, eligible", "ok ended: node scaling, ready, eligible", "ok ends: node scaling, ready, eligible", "ok fine: node scaling, ready, eligible",
		"ok hand: joined by hand, ready, eligible", "ok join: node scaling, ready, eligible", "ok lost-join: node scaling, ready, eligible", "ok none: node scaling, ready, eligible", "ok old-join: node scaling, ready, eligible"})
	sameLines(t, linesOf(res.Certificates)[1:2], []string{"unknown node CA: certs/node-ca-eu.pem: it does not exist on this machine"})
	sameLines(t, linesOf(res.Certificates)[6:], []string{
		"ok scaled machines: 2 with a certificate that ends after DATE",
		"error scaled machine ended: ended on DATE",
		"warn scaled machine ends: ends on DATE, in 4 days",
		"warn scaled machine none: the machine does not say when its certificate ends",
		"ok scaled machine join: norca-join renewed the certificate 2 days ago",
		"warn scaled machine lost-join: no join record, so norca-join cannot renew the certificate",
		"unknown scaled machine old-join: norca-join renewed the certificate 8 days ago. It lives 7 days, or as long as -join-validity of the operator says, which the plan does not have. A machine whose certificate ended is a client that is down",
	})
	if l := res.Certificates[8]; l.End == nil || l.ID != "id-ends" {
		t.Errorf("got %+v", l)
	}
	// One request each for the machines, those of norca-join and the ends, and one for
	// each machine that is near its end.
	if count(f.calls, "filter=") != 3 || count(f.calls, "/v1/node/") != 3 || count(f.calls, varsPath) != 1 {
		t.Errorf("calls %q", f.calls)
	}

	// Many machines at their end do not take a request each.
	f.clients, f.calls = f.clients[:1], nil
	for i := range 50 {
		f.clients = append(f.clients, scaledClient(fmt.Sprintf("x%02d", i), time.Hour))
	}
	certs := linesOf(c.status(t, c.runner()).Certificates)[6:]
	if len(certs) != 21 || certs[20] != "warn scaled machines: 30 more with a certificate that does not end after DATE" || count(f.calls, "/v1/node/") != 20 {
		t.Errorf("%d requests, got %q", count(f.calls, "/v1/node/"), certs)
	}
	f.answers[nodesPath] = "< HTTP/1.1 403 Forbidden\nPermission denied"
	certs = linesOf(c.status(t, c.runner()).Certificates)[6:]
	sameLines(t, certs, []string{"unknown scaled machines: the token has no right node:read"})
}

// Machines of node scaling come and go: the operator drains one before it leaves. That is no
// fault, but one that is down is, as the operator should take it out. An ended certificate
// shows there too, whatever its renewal does.
func TestStatus_ScaledInMotion(t *testing.T) {
	c, f := newStatusCluster(t, threeServers)
	c.plan.NodeScaling = &config.NodeScalingConfig{Enabled: true}
	ca, err := os.ReadFile(filepath.Join(c.plan.BaseDir(), "certs/norca-ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, c.plan.BaseDir(), map[string]string{"certs/node-ca-eu.pem": string(ca)})
	starts, drains, waits := scaledClient("starts", 40*day), scaledClient("drains", 40*day), scaledClient("waits", 40*day)
	starts.Status = "initializing"
	drains.Drain, drains.SchedulingEligibility = true, "ineligible"
	waits.SchedulingEligibility = "ineligible"
	f.clients = append(f.clients, starts, drains, waits)
	res := c.status(t, c.runner())
	sameLines(t, linesOf(res.OtherNodes), []string{"ok drains: node scaling, ready, draining", "ok starts: node scaling, initializing, eligible", "ok waits: node scaling, ready, ineligible"})
	if res.Level != LevelOK {
		t.Errorf("level %s", res.Level)
	}
	for _, status := range []string{"down", "disconnected", "strange"} {
		f.clients[2].Status = status
		sameLines(t, linesOf(c.status(t, c.runner()).OtherNodes)[:1], []string{"warn drains: node scaling, " + status + ", draining"})
	}
	// One that somebody joined by hand does not go by itself.
	hand := client("hand")
	hand.SchedulingEligibility = "ineligible"
	f.clients = append(f.clients[:1], hand)
	sameLines(t, linesOf(c.status(t, c.runner()).OtherNodes), []string{"warn hand: joined by hand, ready, ineligible"})
}

// A certificate of norca-join that ended: how long it lives is not in the plan, but its
// machine cannot reach the servers any more, and that needs attention.
func TestStatus_JoinEnded(t *testing.T) {
	c, f := newStatusCluster(t, threeServers)
	join := scaledClient("join", 0)
	delete(join.meta, "norca.cert_expires")
	join.meta["norca.identity"] = "join"
	f.clients = append(f.clients, join)
	f.records["join"] = time.Now().Add(-30 * day)
	res := c.status(t, c.runner())
	if l := res.Certificates[len(res.Certificates)-1]; res.Level != LevelUnknown || l.Kind != "join_record" || l.Level != LevelUnknown || l.Time == nil || !strings.HasPrefix(l.Detail, "norca-join renewed the certificate 30 days ago. ") {
		t.Errorf("level %s, got %+v", res.Level, l)
	}
	f.clients[1].Status = "down"
	res = c.status(t, c.runner())
	sameLines(t, linesOf(res.OtherNodes), []string{"warn join: node scaling, down, eligible"})
	if res.Level != LevelWarn {
		t.Errorf("level %s", res.Level)
	}
}

// Without a join record a token that may see everything tells for sure. Of another one the
// servers leave out what it may not list, without a word.
func TestStatus_NoJoinRecord(t *testing.T) {
	c, f := newStatusCluster(t, threeServers)
	c.plan.Security.ACL = &config.ACLConfig{Enabled: true}
	join := scaledClient("join", 0)
	join.meta["norca.identity"] = "join"
	f.clients = append(f.clients, join)
	for self, want := range map[string]string{
		`{"Type":"management"}`: "warn scaled machine join: no join record, so norca-join cannot renew the certificate",
		`{"Type":"client"}`:     "unknown scaled machine join: no join record, or the token has no right to list the Variables of the namespace norca-system",
	} {
		f.answers[selfPath] = self
		res, err := c.runner().Status(t.Context(), "the-token")
		if err != nil {
			t.Fatal(err)
		}
		sameLines(t, linesOf(res.Certificates)[5:], []string{want})
	}
}

// The node list is there, and a filter of it fails: whose machine it is, or when the
// certificates end, is not known then.
func TestStatus_ScaledFilterFails(t *testing.T) {
	for _, tt := range []struct{ part, others, certs string }{
		{"node_group", "error x: whether node scaling made it: HTTP 500: broken; ready, eligible", "error scaled machines: HTTP 500: broken"},
		{"cert_expires", "ok x: node scaling, ready, eligible", "error scaled machines: 1 of them: HTTP 500: broken"},
	} {
		c, f := newStatusCluster(t, threeServers)
		c.plan.NodeScaling = &config.NodeScalingConfig{Enabled: true}
		f.clients = append(f.clients, scaledClient("x", 40*day))
		for _, h := range c.hosts {
			answerFirst(h, func(cmd string) (string, error, bool) {
				return "< HTTP/1.1 500 Internal Server Error\nbroken", errors.New("exit status 1"), strings.Contains(cmd, nodesPath) && strings.Contains(cmd, tt.part)
			})
		}
		res := c.status(t, c.runner())
		sameLines(t, linesOf(res.OtherNodes), []string{tt.others})
		sameLines(t, linesOf(res.Certificates)[6:], []string{tt.certs})
	}
}

// The filter compares days. What ends within the limit is asked for its time, and what ends a
// day later is not.
func TestStatus_ScaledDay(t *testing.T) {
	c, f := newStatusCluster(t, threeServers)
	limit := scaledValidity / 12
	f.clients = append(f.clients, scaledClient("before", limit-time.Minute), scaledClient("after", limit+day))
	res := c.status(t, c.runner())
	sameLines(t, linesOf(res.Certificates)[5:], []string{"ok scaled machines: 1 with a certificate that ends after DATE", "warn scaled machine before: ends on DATE, in 4 days"})
	if count(f.calls, "/v1/node/") != 1 {
		t.Errorf("calls %q", f.calls)
	}
}

func TestScaledLimit(t *testing.T) {
	for validity, want := range map[string]time.Duration{"": 5 * day, "60d": 5 * day, "24h": 2 * time.Hour, "3650d": 30 * day} {
		s := &statusRun{Runner: &Runner{plan: &config.DeploymentPlan{NodeScaling: &config.NodeScalingConfig{Validity: validity}}}}
		if got := s.scaledLimit(); got != want {
			t.Errorf("%q: %s, want %s", validity, got, want)
		}
	}
}

// laterThan matches as the order of the days does.
func TestLaterThan(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	start := time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC)
	for range 3000 {
		limit := start.Add(time.Duration(rng.IntN(12000)) * day).Format(time.DateOnly)
		near := start.Add(time.Duration(rng.IntN(12000)) * day)
		if rng.IntN(2) == 0 {
			d, _ := time.Parse(time.DateOnly, limit)
			near = d.Add(time.Duration(rng.IntN(80)-40) * day)
		}
		at := near.Format(time.RFC3339)
		if got, want := regexp.MustCompile(laterThan(limit)).MatchString(at), at[:10] > limit; got != want {
			t.Fatalf("%s after %s: %t, want %t", at, limit, got, want)
		}
	}
}

// The certificates of this machine: their ends, those that are not there, and no key.
func TestStatus_LocalCertificates(t *testing.T) {
	c, _ := newStatusCluster(t, threeServers)
	dir := c.plan.BaseDir()
	c.plan.NodeScaling = &config.NodeScalingConfig{Enabled: true}
	c.plan.Libvirt = &config.LibvirtConfig{Migration: &config.LibvirtMigration{Enabled: true}}
	c.plan.Security.RegionLinks = &config.RegionLinksConfig{CA: config.LinkCAAutoGenerate, CADir: "links"}
	c.plan.Security.VerifyHTTPSClient = true
	c.plan.Security.PKI = &config.PKIConfig{GenerateWorkerPoolCert: true}
	root, err := pki.NewCA("prod", 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	write := func(path string, left time.Duration, leaf bool) {
		t.Helper()
		b, err := root.IssueNodeCA("x", "eu", left, nil)
		if leaf {
			b, err = root.IssueFor(pki.ClientIdentity("eu"), left)
		}
		if err != nil {
			t.Fatal(err)
		}
		writeFiles(t, dir, map[string]string{path: string(b.CertPEM)})
	}
	write("certs/norca-ca.pem", 1000*day, false)
	write("certs/node-ca-eu.pem", 180*day, false)
	write("certs/libvirt-ca-eu.pem", 400*day, false)
	writeFiles(t, dir, map[string]string{"links/link-root.pem": "garbage"})
	write("certs/cli.pem", 29*day+time.Hour, true)
	res := c.status(t, c.runner())
	got := linesOf(res.Certificates)
	sameLines(t, append(got[:4:4], got[8:]...), []string{"ok cluster CA: ends on DATE", "ok node CA: ends on DATE", "ok libvirt CA: ends on DATE", "error link root: links/link-root.pem has no certificate that can be read",
		"unknown client-pool.pem: certs/client-pool.pem: it does not exist on this machine", "warn cli.pem: ends on DATE, in 29 days"})
	for _, l := range res.Certificates[:3] {
		if l.End == nil || l.End.Before(time.Now()) {
			t.Errorf("got %+v", l)
		}
	}

	// A file that is there and cannot be read is not one that is not there.
	if err := errors.Join(os.Remove(filepath.Join(dir, "links/link-root.pem")), os.Mkdir(filepath.Join(dir, "links/link-root.pem"), 0o750)); err != nil {
		t.Fatal(err)
	}
	if l := linesOf(c.status(t, c.runner()).Certificates)[3]; !strings.HasPrefix(l, "warn link root: links/link-root.pem: ") {
		t.Errorf("got %q", l)
	}
	if err := os.Remove(filepath.Join(dir, "links/link-root.pem")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, map[string]string{"links/link-root.pem": "garbage"})

	// No key is opened: they are no files that can be read.
	for _, key := range []string{"certs/norca-ca-key.pem", "certs/node-ca-eu-key.pem", "certs/libvirt-ca-eu-key.pem", "links/link-root.key", "certs/cli-key.pem"} {
		p := filepath.Join(dir, key)
		if err := errors.Join(os.RemoveAll(p), os.MkdirAll(p, 0o750)); err != nil {
			t.Fatal(err)
		}
	}
	for host, h := range c.hosts {
		h.before = func(what string) {
			if strings.HasSuffix(what, "-key.pem") {
				t.Errorf("%s: %s is read", host, what)
			}
		}
	}
	sameLines(t, linesOf(c.status(t, c.runner()).Certificates), got)
}

// A CA is marked 180 days before its end, and one with a short life at its half.
func TestStatus_CALimit(t *testing.T) {
	now := time.Now()
	s := &statusRun{now: now}
	for _, tt := range []struct {
		life, left time.Duration
		want       string
	}{
		{3650 * day, 181 * day, LevelOK}, {3650 * day, 179 * day, LevelWarn}, {3650 * day, 0, LevelError}, {180 * day, 91 * day, LevelOK}, {180 * day, 89 * day, LevelWarn}, {365 * day, 181 * day, LevelOK},
	} {
		cert := issuedCert(now.Add(tt.left-tt.life), now.Add(tt.left))
		d := lineDraft{}
		s.sayEnd(&d, cert, caLimit(cert))
		if got := d.line(); got.Level != tt.want {
			t.Errorf("%s of %s: %s %s, want %s", tt.left, tt.life, got.Level, got.Detail, tt.want)
		}
	}
	d := lineDraft{}
	s.sayEnd(&d, issuedCert(now.Add(time.Hour), now.Add(1000*day)), certMinValidity)
	if got := d.line(); got.Level != LevelError || !strings.HasPrefix(got.Detail, "is not valid before ") {
		t.Errorf("got %+v", got)
	}
}

// Windows and OpenRC have their own service, paths and shell.
func TestStatus_OtherSystems(t *testing.T) {
	const windows = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
security: {tls_enabled: true}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1, platform: windows, arch: amd64}
  clients:
    - {host: 10.0.0.2, hostname: c1, platform: windows, arch: amd64}
`
	c, f := newStatusCluster(t, windows)
	c.hosts["10.0.0.2"].files[`C:\ProgramData\norca-deployer\restart-pending`] = []byte("x")
	res := c.status(t, c.runner())
	sameLines(t, linesOf(res.Nodes), []string{"ok s1: running, v0.2.0", "warn c1: an apply left the restart of the agent open; running, v0.2.0"})
	sameLines(t, linesOf(res.Certificates)[1:], []string{"ok node s1: ends on DATE", "ok node c1: ends on DATE; the running agent may still use an older one, as its restart is open"})
	sameLines(t, linesOf(res.Clients), []string{"ok c1: ready, eligible"})
	if count(f.calls, sealPath) != 1 {
		t.Errorf("calls %q", f.calls)
	}
	// The rights of the directory are looked at once, and not for each request.
	if n := count(c.hosts["10.0.0.1"].cmds, "function secure_dir("); n != 1 {
		t.Errorf("the directory was looked at %d times", n)
	}

	c, _ = newStatusCluster(t, strings.Replace(threeServers, "security: {tls_enabled: true}", "security: {}", 1))
	for _, h := range c.hosts {
		h.probe = alpineProbe
	}
	answerFirst(c.hosts["10.0.1.1"], func(cmd string) (string, error, bool) {
		return "", errors.New("exit status 3"), strings.HasPrefix(cmd, "rc-service norca status")
	})
	for _, h := range c.hosts {
		answerFirst(h, func(cmd string) (string, error, bool) {
			if strings.HasPrefix(cmd, "systemctl") {
				t.Errorf("an OpenRC node was sent %q", cmd)
			}
			return "", nil, false
		})
	}
	res = c.status(t, c.runner())
	sameLines(t, linesOf(res.Nodes)[2:], []string{"ok s3: running, v0.2.0", "error c1: the service does not run; v0.2.0"})
	if len(res.Certificates) != 0 {
		t.Errorf("without TLS there are no certificates: %+v", res.Certificates)
	}
}

// manyNodes adds nodes to a plan, which connect as dead does.
func (c *readCluster) manyNodes(t *testing.T, n int, dead func() (connector.Connector, error)) *Runner {
	t.Helper()
	for i := range n {
		c.plan.Inventory.Clients = append(c.plan.Inventory.Clients, config.NodeConfig{Host: fmt.Sprintf("10.0.2.%d", i), Hostname: fmt.Sprintf("x%d", i)})
	}
	r := c.runner()
	connect := r.connect
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		if strings.HasPrefix(n.Hostname, "x") {
			return dead()
		}
		return connect(n)
	}
	return r
}

// The nodes are asked side by side, 20 at a time.
func TestStatus_ManyNodes(t *testing.T) {
	setStatusLimit(t, time.Minute)
	c, _ := newStatusCluster(t, threeServers)
	var mu sync.Mutex
	now, most := 0, 0
	full := make(chan struct{})
	r := c.manyNodes(t, 60, func() (connector.Connector, error) {
		mu.Lock()
		if now++; now == 20 && most < 20 {
			close(full)
		}
		most = max(most, now)
		mu.Unlock()
		select {
		case <-full:
		case <-time.After(20 * time.Second):
		}
		time.Sleep(10 * time.Millisecond) // one more than 20 would come now
		mu.Lock()
		defer mu.Unlock()
		now--
		return nil, errors.New("refused")
	})
	res := c.status(t, r)
	if most != 20 {
		t.Errorf("%d nodes at a time", most)
	}
	if got := linesOf(res.Nodes)[63]; len(res.Nodes) != 64 || got != "error x59: not reached: connection error: refused" {
		t.Errorf("%d nodes, got %q", len(res.Nodes), got)
	}
}

// Nodes that say nothing cost the limit once for each 20 of them: 0.9 seconds here, and 18 one
// after the other.
func TestStatus_ManyDeadNodes(t *testing.T) {
	setStatusLimit(t, 300*time.Millisecond)
	c, _ := newStatusCluster(t, threeServers)
	end := make(chan struct{})
	t.Cleanup(func() { close(end) })
	r := c.manyNodes(t, 60, func() (connector.Connector, error) {
		<-end
		return nil, errors.New("late")
	})
	start := time.Now()
	res, err := r.Status(t.Context(), "")
	if took := time.Since(start); err != nil || took > 10*time.Second {
		t.Errorf("error %v after %s", err, took)
	}
	if got := linesOf(res.Nodes)[63]; len(res.Nodes) != 64 || got != "error x59: not reached: connection error: the node gave no answer within 300ms" {
		t.Errorf("%d nodes, got %q", len(res.Nodes), got)
	}
}

// A bastion that takes the connection and says nothing costs the limit, and not the longer
// wait of an apply. The nodes behind it are lines.
func TestStatus_DeadBastion(t *testing.T) {
	setStatusLimit(t, 300*time.Millisecond)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	_, port, _ := net.SplitHostPort(l.Addr().String())
	plan := loadPlan(t, `metadata: {name: prod, region: eu}
inventory:
  bastions: [{name: door, host: 127.0.0.1, ssh_port: `+port+`, ssh_user: jump, ssh_password: b, host_key_checking: "off"}]
  masters:
    - {host: 10.9.0.1, hostname: s1, connection: {bastion: door, ssh_user: root, ssh_password: b}}
    - {host: 10.9.0.2, hostname: s2, connection: {bastion: door, ssh_user: root, ssh_password: b}}
    - {host: 10.9.0.3, hostname: s3, connection: {bastion: door, ssh_user: root, ssh_password: b}}
`)
	start := time.Now()
	res, err := NewRunner(plan, nil).Status(t.Context(), "")
	if took := time.Since(start); err != nil || took > 3*time.Second {
		t.Fatalf("error %v after %s", err, took)
	}
	for _, n := range res.Nodes {
		if n.Level != LevelError || !strings.Contains(n.Detail, "bastion door") {
			t.Errorf("got %+v", n)
		}
	}
}

// Of the servers that see the leader one with Windows is asked last.
func TestStatus_WindowsServerLast(t *testing.T) {
	c, f := newStatusCluster(t, strings.Replace(threeServers, "hostname: s1}", "hostname: s1, platform: windows, arch: amd64}", 1))
	if res := c.status(t, c.runner()); res.Level != LevelOK {
		t.Errorf("got %+v", res)
	}
	if count(f.calls, "10.0.0.1 ") != 1 || count(f.calls, "10.0.0.2 "+nodesPath) != 1 {
		t.Errorf("calls %q", f.calls)
	}
}

// A node that stops to answer after its login.
func TestStatus_NodeHangs(t *testing.T) {
	setStatusLimit(t, 200*time.Millisecond)
	c, _ := newStatusCluster(t, threeServers)
	end := make(chan struct{})
	t.Cleanup(func() { close(end) })
	answerFirst(c.hosts["10.0.1.1"], func(cmd string) (string, error, bool) {
		if strings.HasPrefix(cmd, "systemctl is-active") {
			<-end
		}
		return "", nil, false
	})
	start := time.Now()
	res, err := c.runner().Status(t.Context(), "")
	if err != nil || time.Since(start) > 2*time.Second {
		t.Fatalf("error %v after %s", err, time.Since(start))
	}
	if got := linesOf(res.Nodes)[3]; !strings.HasPrefix(got, "error c1: reached, but it could not be read: ") || !strings.Contains(got, "no answer within 200ms") {
		t.Errorf("got %q", got)
	}
	sameLines(t, linesOf(res.Certificates)[4:], []string{"unknown node c1: the node could not be read"})
	if n := res.Nodes[3]; n.Reached == nil || !*n.Reached || n.Running != nil || n.RestartPending != nil {
		t.Errorf("got %+v", n)
	}
}

// The version of the plan counts only for a release that is downloaded. For a local file and
// for a package it is a free text, or the default of the loader.
func TestStatus_VersionOfPlan(t *testing.T) {
	for _, tt := range []struct{ source, version, text, wantPlan, wantLine string }{
		{config.ReleaseOfficial, "v0.1.0", "", "v0.1.0", "warn c1: the program is v0.2.0, the plan has v0.1.0; running"},
		{config.ReleaseCustomURL, "0.1.0", "", "v0.1.0", "warn c1: the program is v0.2.0, the plan has v0.1.0; running"},
		{config.ReleaseLocalPath, "v0.1.0", "", "", "ok c1: running, v0.2.0"},
		{config.ReleaseLocalPath, "lab", "", "", "ok c1: running, v0.2.0"},
		{config.ReleaseHostPackage, "v0.1.0", "", "", "ok c1: running, v0.2.0"},
		// The agent and the program still have to agree.
		{config.ReleaseLocalPath, "lab", "v0.3.0", "", "warn c1: the running agent is v0.2.0, not the installed program; running, v0.3.0"},
	} {
		c, f := newStatusCluster(t, threeServers)
		c.plan.Release.Source, c.plan.Release.Version = tt.source, tt.version
		if tt.text != "" {
			f.version = tt.text
		}
		res := c.status(t, c.runner())
		sameLines(t, linesOf(res.Nodes)[3:], []string{tt.wantLine})
		if got := res.Nodes[3].VersionPlan; got != tt.wantPlan {
			t.Errorf("%s %s: version of the plan %q, want %q", tt.source, tt.version, got, tt.wantPlan)
		}
	}
}

// What is broken on a node that runs: the next restart of its agent fails.
func TestStatus_BrokenNode(t *testing.T) {
	const cert, marker = "/etc/norca.d/tls/client.pem", "/var/lib/norca-deployer/restart-pending"
	fine := []string{"ok c1: running, v0.2.0", "ok node c1: ends on DATE"}
	for _, tt := range []struct {
		name  string
		cert  string
		fails string // the part of a command or of a path that has an error
		says  string // the answer to the question for the version
		want  []string
	}{
		{"all is well", "", "", "", fine},
		{"an empty certificate", " ", "", "", []string{fine[0], "error node c1: " + cert + " has no certificate that can be read"}},
		{"a damaged certificate", "-----BEGIN CERTIFICATE-----\nx", "", "", []string{fine[0], "error node c1: " + cert + " has no certificate that can be read"}},
		{"a certificate that cannot be read", "", cert, "", []string{fine[0], "warn node c1: sftp: permission denied"}},
		{"a program that is gone", "", "norca' version", "", []string{"warn c1: version of the program: permission denied; running", fine[1]}},
		{"a program that is gone, after the name", "", "", "exit status 127 (output: norca-name c1\nnorca-time 5\nsh: norca: not found)", []string{"warn c1: version of the program: exit status 127 (output: sh: norca: not found); running", fine[1]}},
		{"a program that says no version", "", "", "Segmentation fault\n", []string{"warn c1: version of the program: the program does not say it; running", fine[1]}},
		{"a marker that cannot be read", "", marker, "", []string{"warn c1: restart marker: sftp: permission denied; running, v0.2.0", fine[1]}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := newStatusCluster(t, threeServers)
			h := c.hosts["10.0.1.1"]
			if h.files[cert] == nil {
				t.Fatalf("no %s", cert)
			}
			if tt.cert != "" {
				h.files[cert] = []byte(tt.cert)
			}
			answerFirst(h, func(cmd string) (string, error, bool) {
				if strings.Contains(cmd, "norca' version") && strings.HasPrefix(tt.says, "exit status") {
					return "", errors.New(tt.says), true
				}
				if strings.Contains(cmd, "norca' version") && tt.says != "" {
					return tt.says, nil, true
				}
				return "", errors.New("permission denied"), tt.fails != "" && strings.Contains(cmd, tt.fails)
			})
			if strings.HasPrefix(tt.fails, "/") {
				h.unreadable = tt.fails
			}
			res := c.status(t, c.runner())
			got := append(linesOf(res.Nodes)[3:], linesOf(res.Certificates)[4:]...)
			sameLines(t, got, tt.want)
		})
	}
}

// A list of the installed nodes that is damaged, and a decommission that does not fit it: the
// next apply needs both.
func TestStatus_DamagedList(t *testing.T) {
	c, _ := newStatusCluster(t, threeServers)
	c.plan.Inventory.Decommission = []config.DecommissionNode{{Role: "master", Hostname: "c1"}}
	res := c.status(t, c.runner())
	if l := res.Nodes[len(res.Nodes)-1]; l.Level != LevelWarn || l.Kind != "installed_nodes" || l.Name != "decommission" || !strings.Contains(l.Detail, "c1: role master") {
		t.Errorf("got %+v", l)
	}
	writeFiles(t, c.plan.BaseDir(), map[string]string{".norca-deployer/nodes-eu.json": "damaged"})
	res = c.status(t, c.runner())
	sameLines(t, linesOf(res.Nodes)[:4], []string{"ok s1: running, v0.2.0", "ok s2: running, v0.2.0", "ok s3: running, v0.2.0", "ok c1: running, v0.2.0"})
	if l := res.Nodes[len(res.Nodes)-1]; len(res.Nodes) != 5 || l.Level != LevelWarn || l.Kind != "installed_nodes" || l.Name != "installed nodes" || !strings.Contains(l.Detail, "nodes-eu.json") {
		t.Errorf("got %+v", l)
	}
}

// Nodes that no apply was on, and those that the plan does not have any more.
func TestStatus_PlanAndInstalled(t *testing.T) {
	c, f := newStatusCluster(t, twoClientsPlan+"    - {host: 10.0.0.4, hostname: c3}\n")
	clients := c.plan.Inventory.Clients
	fresh := newPreviewHost(c.plan, "", debianProbe)
	fresh.fresh, fresh.answer = true, func(cmd string) (string, error, bool) {
		switch {
		case strings.HasPrefix(cmd, "systemctl is-active"), strings.HasSuffix(cmd, "norca' version"):
			return "", errors.New("exit status 127"), true
		}
		return "", nil, false
	}
	c.hosts["10.0.0.9"] = fresh
	c.plan.Inventory.Clients = []config.NodeConfig{clients[0], {Host: "10.0.0.9", Hostname: "c9", Connection: clients[0].Connection}}
	c.plan.Inventory.Decommission = []config.DecommissionNode{{Hostname: "c3"}}
	c.leaveByName(t)
	res := c.status(t, c.runner())
	sameLines(t, linesOf(res.Nodes)[1:], []string{"ok c1: running, v0.2.0", "warn c9: no apply has installed Norca here", "warn c2: an apply installed it, and it is not in the plan", "unknown c3: not read: the next apply decommissions it",
		"unknown lost: not read: the next apply decommissions it, if the cluster still has it"})
	sameLines(t, linesOf(res.Clients), []string{"ok c1: ready, eligible", "unknown c9: no apply has installed Norca here"})
	sameLines(t, linesOf(res.OtherNodes), []string{"ok c2: installed by an apply, ready, eligible", "ok c3: installed by an apply, ready, eligible"})
	sameLines(t, linesOf(res.Certificates)[3:], []string{"unknown node c9: no apply has installed Norca here"})
	if count(f.calls, "filter=") != 1 {
		t.Errorf("calls %q", f.calls)
	}
}

// The last backup, and what its schedule says.
func TestStatus_Backup(t *testing.T) {
	c, f := newStatusCluster(t, threeServers)
	c.plan.Backup = &config.BackupConfig{Enabled: true}
	now := time.Now()
	at := func(d time.Duration) string { return now.Add(-d).UTC().Format(time.RFC3339) }
	backup := func(id, status string, ago time.Duration, more string) string {
		return `{"ID":"` + id + `","Status":"` + status + `","StartedAt":"` + at(ago+time.Second) + `","CompletedAt":"` + at(ago) + `"` + more + `}`
	}
	// answer is an answer with a schedule that is on and was good two hours ago.
	answer := func(backups, schedule string) string {
		if !strings.Contains(schedule, "LastSuccess") {
			schedule += `,"LastSuccess":"` + at(2*time.Hour) + `"`
		}
		return `{"Backups":[` + backups + `],"Schedule":{"Enabled":true` + schedule + `}}`
	}
	good := backup("b", "complete", 61*time.Minute, "")
	const never = `,"LastSuccess":"0001-01-01T00:00:00Z"`
	for _, tt := range []struct{ answer, want string }{
		{answer(`{"ID":"d","Status":"deleting"},`+good, ""), "ok last backup: complete, 1 hour ago"},
		{answer(backup("b", "complete", 3*day, ""), `,"Overdue":true`), "warn last backup: the next one is overdue; complete, 3 days ago"},
		{answer(`{"ID":"b","Status":"partial","StatusDescription":"one file","StartedAt":"`+at(10*time.Second)+`"}`, ""),
			"warn last backup: partial, less than a minute ago: one file; the last good one of the schedule is from 2 hours ago"},
		// The servers count one that lacks a file as a good one. It is not told as another one.
		{answer(backup("b", "partial", 5*time.Minute, `,"StatusDescription":"one file"`), `,"LastSuccess":"`+at(5*time.Minute)+`","LastSuccessID":"b"`), "warn last backup: partial, 5 minutes ago: one file"},
		{answer(backup("b", "partial", 5*time.Minute, ""), `,"LastSuccess":"`+at(5*time.Minute)+`","LastSuccessID":"a"`),
			"warn last backup: partial, 5 minutes ago; the last good one of the schedule is from 5 minutes ago"},
		{answer(backup("b", "failed", 5*time.Minute, ""), never), "error last backup: failed, 5 minutes ago; no backup of the schedule was good until now"},
		{answer(backup("b", "complete", 5*time.Minute, ""), `,"MissingKeys":[{}],"SigningKeyMissing":true`),
			"warn last backup: it lacks keys that its state needs; the servers have no key to sign backups, and signed them before; complete, 5 minutes ago"},
		{answer("", never), "warn last backup: there is no backup yet"},

		// The plan has the backups on, and the servers do not make them.
		{`{"Backups":[` + backup("b", "complete", 300*day, "") + `],"Schedule":{"Enabled":false,"LastSuccess":"` + at(300*day) + `"}}`,
			"warn last backup: the servers have the backups of the schedule off, the plan has them on; complete, 300 days ago"},
		{`{"Backups":[],"Schedule":null}`, "warn last backup: the servers have the backups of the schedule off, the plan has them on; there is no backup yet"},
		// Somebody made one by hand, and the schedule never had a good one.
		{answer(good, never), "warn last backup: no backup of the schedule was good until now; complete, 1 hour ago"},
		{answer(good, `,"LastError":"disk full","LastAttempt":"`+at(3*time.Hour)+`"`), "warn last backup: the last one of the schedule was not good, 3 hours ago: disk full; complete, 1 hour ago"},
		// The one that failed is the last one: that is said once.
		{answer(backup("b", "failed", 0, `,"StatusDescription":"disk full"`), `,"LastError":"disk full","LastAttempt":"`+at(time.Second)+`"`),
			"error last backup: failed, less than a minute ago: disk full; the last good one of the schedule is from 2 hours ago"},
		// The clock of a server was ahead once.
		{answer(backup("ahead", "complete", -30*day, "")+","+backup("b", "failed", 5*time.Minute, ""), `,"DatedAheadID":"ahead"`),
			"error last backup: failed, 5 minutes ago; the last good one of the schedule is from 2 hours ago; one that is dated ahead is left out"},
		{answer(backup("ahead", "complete", -30*day, "")+","+backup("ahead2", "complete", -29*day, "")+","+good, `,"DatedAheadID":"ahead"`),
			"ok last backup: complete, 1 hour ago, 2 that are dated ahead are left out"},
		{answer(backup("ahead", "complete", -30*day, ""), never+`,"DatedAheadID":"ahead"`), "warn last backup: there is no backup yet; one that is dated ahead is left out"},
		// One that was made by hand then, which the servers do not name.
		{answer(backup("ahead", "complete", -30*day, "")+","+backup("b", "failed", 5*time.Minute, ""), ""),
			"error last backup: failed, 5 minutes ago; the last good one of the schedule is from 2 hours ago; one that is dated ahead is left out"},
		// The clock of this machine is behind: the servers call none of them dated ahead.
		{answer(backup("b", "complete", -60*day, ""), ""), "ok last backup: complete, less than a minute ago"},
	} {
		f.answers[backupsPath] = tt.answer
		sameLines(t, linesOf(c.status(t, c.runner()).Backup), []string{tt.want})
	}
}

// Every server stops to answer in the middle: what they said stays, and the rest says why it
// is unknown. Each of them costs the limit once.
func TestStatus_ServersStop(t *testing.T) {
	setStatusLimit(t, 200*time.Millisecond)
	c, _ := newStatusCluster(t, threeServers)
	end := make(chan struct{})
	t.Cleanup(func() { close(end) })
	for _, h := range c.hosts {
		answerFirst(h, func(cmd string) (string, error, bool) {
			if strings.Contains(cmd, healthPath) {
				<-end
			}
			return "", nil, false
		})
	}
	start := time.Now()
	res, err := c.runner().Status(t.Context(), "")
	if err != nil || time.Since(start) > 3*time.Second {
		t.Fatalf("error %v after %s", err, time.Since(start))
	}
	sameLines(t, linesOf(res.Servers)[:2], []string{"ok leader: s1", "ok peers: 3, as in the plan"})
	sameLines(t, linesOf(res.Nodes)[:1], []string{"ok s1: running, v0.2.0"})
	const why = "the node gave no answer within 200ms"
	sameLines(t, append(linesOf(res.Servers)[2:], linesOf(res.Clients)...), []string{"error autopilot: no server answers any more: " + why,
		"error s1: its agent stopped to answer: " + why, "error s2: its agent stopped to answer: " + why, "error s3: its agent stopped to answer: " + why,
		"error : no server answers any more: " + why})
}

// slowConn is a node that needs some time for each operation of a request.
type slowConn struct {
	connector.Connector

	asks, copies, calls time.Duration
}

func (c *slowConn) MkdirAll(dir string, mode os.FileMode) error {
	time.Sleep(c.asks)
	return c.Connector.MkdirAll(dir, mode)
}

func (c *slowConn) FileExists(path string) (bool, error) {
	if path == cliStateDir {
		time.Sleep(c.asks)
	}
	return c.Connector.FileExists(path)
}

func (c *slowConn) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	time.Sleep(c.copies)
	return c.Connector.CopyFile(src, dest, mode)
}

func (c *slowConn) ExecuteCommand(cmd string) (string, error) {
	if apiCallRe.MatchString(cmd) {
		time.Sleep(c.calls)
	}
	return c.Connector.ExecuteCommand(cmd)
}

// slowServers is a runner whose connections to these nodes are slow.
func (c *readCluster) slowServers(nodes map[string]slowConn) *Runner {
	r := c.runner()
	connect := r.connect
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) {
		conn, err := connect(n)
		if slow, ok := nodes[n.Hostname]; ok {
			slow.Connector = conn
			conn = &slow
		}
		return conn, err
	}
	return r
}

// The limit ends while the private file is on its way to a server, and the file arrives after
// that, while the run still asks the others. It does not stay there.
func TestStatus_FileArrivesLate(t *testing.T) {
	setStatusLimit(t, time.Second)
	c, _ := newStatusCluster(t, threeServers)
	res := c.status(t, c.slowServers(map[string]slowConn{ // it looks at the files
		"s1": {asks: 400 * time.Millisecond, copies: 700 * time.Millisecond},
		"s2": {calls: 150 * time.Millisecond},
	}))
	sameLines(t, linesOf(res.Servers)[3:4], []string{"error s1: its agent does not answer: the node gave no answer within 1s; leader, voter, not sealed"})
	h := c.hosts["10.0.0.1"]
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := count(h.cmds, "rm -f '"+cliStateDir+"/cli-"); n != 2 {
		t.Errorf("%d removals", n)
	}
}

// A request is some operations on the node: the files, and the call. They have one limit
// together, so a server that is slow with each of them is not asked for minutes.
func TestStatus_SlowServer(t *testing.T) {
	setStatusLimit(t, time.Second)
	c, _ := newStatusCluster(t, threeServers)
	const each = 600 * time.Millisecond
	res := c.status(t, c.slowServers(map[string]slowConn{"s1": {asks: each, copies: each, calls: each}}))
	sameLines(t, linesOf(res.Servers)[3:], []string{"error s1: its agent does not answer: the node gave no answer within 1s; leader, voter, not sealed", "ok s2: voter, not sealed", "ok s3: voter, not sealed"})
	sameLines(t, linesOf(res.Clients), []string{"ok c1: ready, eligible"})
}

// The server that is asked for the seal asks all the others for it, one after the other. So
// it is asked last, and when its answer takes too long, nothing else is lost.
func TestStatus_SlowSeal(t *testing.T) {
	setStatusLimit(t, 500*time.Millisecond)
	c, f := newStatusCluster(t, threeServers)
	c.plan.Backup = &config.BackupConfig{Enabled: true}
	c.plan.NodeScaling = &config.NodeScalingConfig{Enabled: true}
	f.answers[backupsPath] = `{"Backups":[{"ID":"b","Status":"complete","CompletedAt":"` + time.Now().UTC().Format(time.RFC3339) + `"}],"Schedule":{"Enabled":true,"LastSuccess":"` + time.Now().UTC().Format(time.RFC3339) + `"}}`
	f.clients = append(f.clients, scaledClient("ends", time.Hour))
	end := make(chan struct{})
	t.Cleanup(func() { close(end) })
	for host, h := range c.hosts {
		answerFirst(h, func(cmd string) (string, error, bool) {
			if strings.Contains(cmd, sealPath) {
				f.mu.Lock()
				f.calls = append(f.calls, host+" "+sealPath)
				f.mu.Unlock()
				<-end
			}
			return "", nil, false
		})
	}
	res, err := c.runner().Status(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	const why = "error s%d: seal: the node gave no answer within 500ms; "
	sameLines(t, linesOf(res.Servers)[2:], []string{"ok autopilot: healthy, 1 server can fail", fmt.Sprintf(why, 1) + "leader, voter", fmt.Sprintf(why, 2) + "voter", fmt.Sprintf(why, 3) + "voter"})
	sameLines(t, linesOf(res.Clients), []string{"ok c1: ready, eligible"})
	sameLines(t, linesOf(res.Backup), []string{"ok last backup: complete, less than a minute ago"})
	if got := linesOf(res.Certificates); got[len(got)-1] != "warn scaled machine ends: ends on DATE, in 0 days" {
		t.Errorf("got %q", got)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if count(f.calls, sealPath) != 1 || !strings.HasSuffix(f.calls[len(f.calls)-1], sealPath) {
		t.Errorf("calls %q", f.calls)
	}
	f.answers[leaderPath] = `""`
	f.mu.Unlock()
	res, err = c.runner().Status(t.Context(), "")
	f.mu.Lock()
	if err != nil {
		t.Fatal(err)
	}
	sameLines(t, linesOf(res.Servers)[3:4], []string{"error s1: sees no leader; seal: the node gave no answer within 500ms"})
}

// The end of the context while the servers are asked for the leader is no fault of theirs.
func TestStatus_InterruptedAtTheLeader(t *testing.T) {
	c, _ := newStatusCluster(t, threeServers)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for _, h := range c.hosts {
		answerFirst(h, func(cmd string) (string, error, bool) {
			if strings.Contains(cmd, leaderPath) {
				cancel()
			}
			return "", nil, false
		})
	}
	res, err := c.runner().Status(ctx, "")
	if !errors.Is(err, context.Canceled) || res == nil {
		t.Fatalf("error %v", err)
	}
	for _, l := range append(res.Servers, res.Clients...) {
		if l.Level != LevelUnknown || l.Detail != "interrupted" {
			t.Errorf("got %+v", l)
		}
	}
}

// The end of the context ends the reading, with what was read until then.
func TestStatus_Interrupted(t *testing.T) {
	c, _ := newStatusCluster(t, threeServers)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for _, h := range c.hosts {
		answerFirst(h, func(cmd string) (string, error, bool) {
			if strings.Contains(cmd, healthPath) {
				cancel()
			}
			return "", nil, false
		})
	}
	res, err := c.runner().Status(ctx, "")
	if !errors.Is(err, context.Canceled) || res == nil {
		t.Fatalf("error %v", err)
	}
	sameLines(t, linesOf(res.Servers)[:3], []string{"ok leader: s1", "ok peers: 3, as in the plan", "unknown autopilot: interrupted"})
	sameLines(t, linesOf(res.Clients), []string{"unknown : interrupted"})
	sameLines(t, linesOf(res.Nodes)[:1], []string{"ok s1: running, v0.2.0"})
	if res.Level != LevelUnknown {
		t.Errorf("level %s", res.Level)
	}
}

func TestStatusReads(t *testing.T) {
	for _, call := range []string{"GET /v1/status/leader?stale", "GET /v1/nodes?per_page=1", "GET /v1/node/abc", "GET /v1/operator/seal", "GET /v1/vars?prefix=x"} {
		if method, path, _ := strings.Cut(call, " "); !statusReads(method, path) {
			t.Errorf("%s is refused", call)
		}
	}
	for _, call := range []string{"PUT /v1/nodes", "POST /v1/operator/seal", "GET /v1/node/abc/purge", "GET /v1/node/", "GET /v1/var/x", "GET /v1/client/gc", "PUT /v1/operator/backups", "GET /v1/agent/self", "GET /v1/operator/keyring"} {
		if method, path, _ := strings.Cut(call, " "); statusReads(method, path) {
			t.Errorf("%s is sent", call)
		}
	}
}

// issuedCert is a certificate with these dates and nothing else.
func issuedCert(from, to time.Time) *x509.Certificate {
	return &x509.Certificate{NotBefore: from, NotAfter: to}
}
