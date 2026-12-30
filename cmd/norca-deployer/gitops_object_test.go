// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"encoding/json"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

// objectCluster serves one Binding object as the object API of Norca does:
// the field names of the Go structs, a write with cas answers 409 unless
// it is the ModifyIndex read.
type objectCluster struct {
	mu        sync.Mutex
	obj       map[string]any
	index     uint64
	conflicts int // writes to refuse with 409 regardless of the cas
	puts      []map[string]any
	queries   []string
	tokens    []string // the X-Nomad-Token of each request
	missing   bool
}

func newObjectCluster(t *testing.T, spec, status map[string]any) (*objectCluster, string) {
	t.Helper()
	c := &objectCluster{index: 7, obj: map[string]any{
		"Group": "gitops.norca.io", "Kind": "Binding", "Namespace": "apps", "Name": "shop",
		"Generation": 3, "Spec": spec, "Status": status,
	}}
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	return c, srv.URL
}

func (c *objectCluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !strings.HasPrefix(r.URL.Path, "/v1/object/gitops.norca.io/Binding/") {
		http.NotFound(w, r)
		return
	}
	c.queries = append(c.queries, r.Method+" "+r.URL.RequestURI())
	c.tokens = append(c.tokens, r.Header.Get("X-Nomad-Token"))
	switch r.Method {
	case http.MethodGet:
		if c.missing {
			http.Error(w, "object not found", http.StatusNotFound)
			return
		}
		out := map[string]any{"ModifyIndex": c.index}
		maps.Copy(out, c.obj)
		_ = json.NewEncoder(w).Encode(out)
	case http.MethodPut:
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		c.puts = append(c.puts, body)
		if c.conflicts > 0 {
			c.conflicts--
			c.index++
			http.Error(w, "object modified concurrently", http.StatusConflict)
			return
		}
		if r.URL.Query().Get("cas") != itoa(c.index) {
			http.Error(w, "object modified concurrently", http.StatusConflict)
			return
		}
		c.index++
		c.obj["Spec"] = body["Spec"]
		_ = json.NewEncoder(w).Encode(c.obj)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func itoa(n uint64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func (c *objectCluster) lastSpec(t *testing.T) map[string]any {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.puts) == 0 {
		t.Fatal("nothing was written")
	}
	spec, _ := c.puts[len(c.puts)-1]["Spec"].(map[string]any)
	return spec
}

func requireRFC3339(t *testing.T, v any) {
	t.Helper()
	s, _ := v.(string)
	got, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatalf("%v is not an RFC 3339 time: %v", v, err)
	}
	if got.Location() != time.UTC {
		t.Fatalf("%v is not UTC", v)
	}
}

func TestGitOpsStatus_ObjectPrintsTheStatusAsGitOpsStatusDoes(t *testing.T) {
	_, server := newObjectCluster(t,
		map[string]any{"repository": map[string]any{"url": "https://git.example/o/r.git"}},
		map[string]any{"binding": "apps.shop", "phase": "Degraded", "lastSeenCommit": "0123456789abcdef", "lastError": "plan failed", "consecutiveFailures": 2})

	code, stdout, stderr := execute(t, "gitops", "status", "--object", "apps/shop", "--server", server)
	if code != exitOK {
		t.Fatalf("code %d stdout %s stderr %s", code, stdout, stderr)
	}
	for _, want := range []string{"apps/shop", "Status:  Degraded", "Seen:", "01234567", "Error:    plan failed", "Failures: 2 in a row, not retried until a new commit or gitops resume"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
}

// A Binding whose deployments wait for approval shows the phase and the
// deployment that waits, in the text of gitops status and in the JSON of
// workbook status --format json; a rejected commit says that it is not
// applied again by itself.
func TestGitOpsStatus_ObjectAwaitingApproval(t *testing.T) {
	waiting := []any{map[string]any{"stack": "shop", "namespace": "apps", "release": "web", "revision": 4,
		"deployments": []any{map[string]any{"job": "web", "id": "0b5e9f3c-1d2e"}}}}
	_, server := newObjectCluster(t,
		map[string]any{"repository": map[string]any{"url": "https://git.example/o/r.git"}},
		map[string]any{"binding": "apps.shop", "phase": "AwaitingApproval", "lastAppliedCommit": "0123456789abcdef",
			"approvalCommit": "0123456789abcdef", "awaitingApproval": waiting})

	code, stdout, stderr := execute(t, "gitops", "status", "--object", "apps/shop", "--server", server)
	if code != exitOK {
		t.Fatalf("code %d stdout %s stderr %s", code, stdout, stderr)
	}
	for _, want := range []string{"Status:  AwaitingApproval", "Approval: apps/web (deployment 0b5e9f3c-1d2e of the job web) waits (commit 0123456789ab)"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}

	code, stdout, stderr = execute(t, "workbook", "status", "--object", "apps/shop", "--server", server, "--format", "json")
	if code != exitOK {
		t.Fatalf("code %d stdout %s stderr %s", code, stdout, stderr)
	}
	var got struct {
		Phase            string
		ApprovalCommit   string `json:"approvalCommit"`
		AwaitingApproval []struct {
			Release     string
			Deployments []struct{ Job, ID string }
		} `json:"awaitingApproval"`
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("the output is no JSON object: %v\n%s", err, stdout)
	}
	if got.Phase != "AwaitingApproval" || got.ApprovalCommit != "0123456789abcdef" || len(got.AwaitingApproval) != 1 ||
		got.AwaitingApproval[0].Release != "web" || len(got.AwaitingApproval[0].Deployments) != 1 || got.AwaitingApproval[0].Deployments[0].ID != "0b5e9f3c-1d2e" {
		t.Fatalf("JSON %+v\n%s", got, stdout)
	}

	_, server = newObjectCluster(t,
		map[string]any{"repository": map[string]any{"url": "https://git.example/o/r.git"}},
		map[string]any{"binding": "apps.shop", "phase": "OutOfSync", "rejectedCommit": "0123456789abcdef", "rejectedReason": "Rejected"})
	if _, stdout, _ = execute(t, "gitops", "status", "--object", "apps/shop", "--server", server); !strings.Contains(stdout,
		"Rejected: 0123456789ab: the binding waits for a new commit or gitops sync, which runs the branch or ref of the binding") {
		t.Fatalf("rejected:\n%s", stdout)
	}

	_, server = newObjectCluster(t,
		map[string]any{"repository": map[string]any{"url": "https://git.example/o/r.git"}},
		map[string]any{"binding": "apps.shop", "phase": "OutOfSync", "rejectedCommit": "0123456789abcdef", "rejectedReason": "Superseded"})
	if _, stdout, _ = execute(t, "gitops", "status", "--object", "apps/shop", "--server", server); !strings.Contains(stdout,
		"Replaced: 0123456789ab: replaced by a newer version; the binding waits for a new commit or gitops sync, which runs the branch or ref of the binding") {
		t.Fatalf("superseded:\n%s", stdout)
	}
}

func TestGitOpsPause_ObjectSetsPausedAndTheReason(t *testing.T) {
	c, server := newObjectCluster(t, map[string]any{"repository": map[string]any{"url": "u"}, "sync_request": "old"}, nil)

	code, stdout, stderr := execute(t, "gitops", "pause", "--object", "apps/shop", "--reason", "maintenance", "--server", server)
	if code != exitOK {
		t.Fatalf("code %d stdout %s stderr %s", code, stdout, stderr)
	}
	spec := c.lastSpec(t)
	if spec["paused"] != true || spec["pause_reason"] != "maintenance" {
		t.Fatalf("spec %v", spec)
	}
	if spec["sync_request"] != "old" || spec["repository"] == nil {
		t.Fatalf("the rest of the spec changed: %v", spec)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if want := "PUT /v1/object/gitops.norca.io/Binding/shop?cas=7&namespace=apps"; c.queries[len(c.queries)-1] != want {
		t.Fatalf("write %q, want %q", c.queries[len(c.queries)-1], want)
	}
	if c.puts[0]["Name"] != "shop" || c.puts[0]["Namespace"] != "apps" {
		t.Fatalf("the object was not written back whole: %v", c.puts[0])
	}
}

func TestGitOpsResume_ObjectClearsThePauseAndMakesANewRequest(t *testing.T) {
	c, server := newObjectCluster(t, map[string]any{"paused": true, "pause_reason": "maintenance", "resume_request": "2020-01-01T00:00:00Z"}, nil)

	code, stdout, stderr := execute(t, "gitops", "resume", "--object", "apps/shop", "--server", server)
	if code != exitOK {
		t.Fatalf("code %d stdout %s stderr %s", code, stdout, stderr)
	}
	spec := c.lastSpec(t)
	if spec["paused"] != false || spec["pause_reason"] != "" {
		t.Fatalf("spec %v", spec)
	}
	requireRFC3339(t, spec["resume_request"])
	if spec["resume_request"] == "2020-01-01T00:00:00Z" {
		t.Fatal("resume_request is not new")
	}
}

func TestGitOpsSync_ObjectMakesANewRequest(t *testing.T) {
	c, server := newObjectCluster(t, map[string]any{"sync_request": "2020-01-01T00:00:00Z"}, nil)

	code, stdout, stderr := execute(t, "gitops", "sync", "--object", "apps/shop", "--server", server)
	if code != exitOK {
		t.Fatalf("code %d stdout %s stderr %s", code, stdout, stderr)
	}
	spec := c.lastSpec(t)
	requireRFC3339(t, spec["sync_request"])
	if spec["sync_request"] == "2020-01-01T00:00:00Z" {
		t.Fatal("sync_request is not new")
	}
	if _, ok := spec["paused"]; ok {
		t.Fatalf("sync touched the pause: %v", spec)
	}
}

func TestGitOpsObject_ConflictIsRetriedOnceThenReported(t *testing.T) {
	c, server := newObjectCluster(t, map[string]any{}, nil)

	c.conflicts = 1
	code, stdout, stderr := execute(t, "gitops", "pause", "--object", "apps/shop", "--server", server)
	if code != exitOK {
		t.Fatalf("one conflict: code %d stdout %s stderr %s", code, stdout, stderr)
	}
	c.mu.Lock()
	puts := len(c.puts)
	c.mu.Unlock()
	if puts != 2 {
		t.Fatalf("%d writes, want 2", puts)
	}

	c.mu.Lock()
	c.conflicts, c.puts = 2, nil
	c.mu.Unlock()
	code, _, stderr = execute(t, "gitops", "sync", "--object", "apps/shop", "--server", server)
	if code == exitOK || !strings.Contains(stderr, "modified concurrently") {
		t.Fatalf("two conflicts: code %d stderr %s", code, stderr)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.puts) != 2 {
		t.Fatalf("%d writes, want 2 (one retry)", len(c.puts))
	}
}

func TestGitOpsObject_MissingObjectAndBadReference(t *testing.T) {
	c, server := newObjectCluster(t, map[string]any{}, nil)
	c.missing = true

	code, _, stderr := execute(t, "gitops", "sync", "--object", "apps/shop", "--server", server)
	if code == exitOK || !strings.Contains(stderr, "apps/shop does not exist") {
		t.Fatalf("missing: code %d stderr %s", code, stderr)
	}
	for _, bad := range []string{"shop", "/shop", "apps/", "a/b/c"} {
		code, _, stderr := execute(t, "gitops", "status", "--object", bad, "--server", server)
		if code != exitUsage || !strings.Contains(stderr, "<namespace>/<name>") {
			t.Fatalf("%q: code %d stderr %s", bad, code, stderr)
		}
	}
	// A binding name beside --object is a mistake, not ignored.
	if code, _, _ := execute(t, "gitops", "pause", "platform", "--object", "apps/shop", "--server", server); code != exitUsage {
		t.Fatalf("name and --object: code %d", code)
	}
}

func TestGitOpsRollback_ObjectIsRefused(t *testing.T) {
	c, server := newObjectCluster(t, map[string]any{}, nil)

	code, _, stderr := execute(t, "gitops", "rollback", "--object", "apps/shop", "--server", server)
	if code != exitUsage || !strings.Contains(stderr, "an operator binding is rolled back by a revert commit") {
		t.Fatalf("code %d stderr %s", code, stderr)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.queries) != 0 {
		t.Fatalf("the cluster was reached: %v", c.queries)
	}
}

func TestWorkbookCommands_ObjectReachTheBindingObject(t *testing.T) {
	c, server := newObjectCluster(t, map[string]any{"workbook": map[string]any{}},
		map[string]any{"binding": "norca-system.wb", "phase": "Synced", "lastAppliedCommit": "abcdef0123456789"})
	c.obj["Namespace"], c.obj["Name"] = "norca-system", "wb"

	code, stdout, stderr := execute(t, "workbook", "status", "--object", "norca-system/wb", "--server", server)
	if code != exitOK || !strings.Contains(stdout, "Status:  Synced") || !strings.Contains(stdout, "abcdef01") {
		t.Fatalf("status: code %d stdout %s stderr %s", code, stdout, stderr)
	}
	if code, stdout, stderr := execute(t, "workbook", "pause", "--object", "norca-system/wb", "--reason", "freeze", "--server", server); code != exitOK {
		t.Fatalf("pause: code %d stdout %s stderr %s", code, stdout, stderr)
	}
	if spec := c.lastSpec(t); spec["paused"] != true || spec["pause_reason"] != "freeze" || spec["workbook"] == nil {
		t.Fatalf("pause: spec %v", spec)
	}
	if code, stdout, stderr := execute(t, "workbook", "resume", "--object", "norca-system/wb", "--server", server); code != exitOK {
		t.Fatalf("resume: code %d stdout %s stderr %s", code, stdout, stderr)
	}
	spec := c.lastSpec(t)
	if spec["paused"] != false || spec["pause_reason"] != "" {
		t.Fatalf("resume: spec %v", spec)
	}
	requireRFC3339(t, spec["resume_request"])
	if code, stdout, stderr := execute(t, "workbook", "sync", "--object", "norca-system/wb", "--server", server); code != exitOK {
		t.Fatalf("sync: code %d stdout %s stderr %s", code, stdout, stderr)
	}
	requireRFC3339(t, c.lastSpec(t)["sync_request"])
}

// workbook status --object --format json prints the status of the object as
// JSON: the keys of the status of a binding, the binding's name (also when
// the operator has written no status yet), the object, and the pause of the
// spec, which the text shows too.
func TestWorkbookStatus_ObjectAsJSON(t *testing.T) {
	c, server := newObjectCluster(t, map[string]any{"workbook": map[string]any{}, "paused": true, "pause_reason": "freeze"},
		map[string]any{"phase": "Degraded", "lastAppliedCommit": "abcdef0123456789", "consecutiveFailures": 2,
			"stacks": []any{map[string]any{"stack": "workbook-ns-apps", "namespace": "apps", "outcome": "held", "reason": "kind"}}})
	c.obj["Namespace"], c.obj["Name"] = "norca-system", "wb"

	code, stdout, stderr := execute(t, "workbook", "status", "--object", "norca-system/wb", "--server", server, "--format", "json")
	if code != exitOK {
		t.Fatalf("code %d stdout %s stderr %s", code, stdout, stderr)
	}

	var got map[string]any
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("the output is no JSON object: %v\n%s", err, stdout)
	}

	want := map[string]any{"object": "norca-system/wb", "binding": "norca-system.wb", "phase": "Degraded",
		"lastAppliedCommit": "abcdef0123456789", "consecutiveFailures": float64(2), "spec_paused": true, "spec_pause_reason": "freeze"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}

	stacks, _ := got["stacks"].([]any)
	if len(stacks) != 1 {
		t.Fatalf("stacks %v", got["stacks"])
	}

	if s, _ := stacks[0].(map[string]any); s["stack"] != "workbook-ns-apps" || s["outcome"] != "held" {
		t.Errorf("stack %v", stacks[0])
	}
}

// The flags of workbook sync, pause and resume that reach the cluster for
// --object are refused where they would do nothing: without --object (sync
// asks the running watcher; pause and resume take the region of the watch
// block), and with --addr (the running watcher changes its status).
func TestWorkbookCommands_ObjectFlagsWithoutObject(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"workbook", "sync", "--region", "go"}, "--region needs --object"},
		{[]string{"workbook", "sync", "--config", "region.hcl"}, "--config needs --object"},
		{[]string{"workbook", "sync", "--server", "http://127.0.0.1:1"}, "--server needs --object"},
		{[]string{"workbook", "sync", "--proxy", "corp"}, "--proxy needs --object"},
		{[]string{"workbook", "pause", "--region", "go"}, "--region needs --object"},
		{[]string{"workbook", "resume", "--region", "go"}, "--region needs --object"},
		{[]string{"workbook", "pause", "--addr", "127.0.0.1:1", "--server", "http://127.0.0.1:1"}, "--server has no effect with --addr"},
		{[]string{"workbook", "resume", "--addr", "127.0.0.1:1", "--config", "region.hcl"}, "--config has no effect with --addr"},
	} {
		code, _, stderr := execute(t, tc.args...)
		if code != exitUsage || !strings.Contains(stderr, tc.want) {
			t.Errorf("%v: code %d stderr %s; want a usage error %q", tc.args, code, stderr, tc.want)
		}
	}
}

// connectProxy is an HTTP proxy that tunnels CONNECT requests, as a corporate
// proxy does; it counts its tunnels.
type connectProxy struct {
	tunnels atomic.Int32
}

func startConnectProxy(t *testing.T) (*connectProxy, string) {
	t.Helper()

	p := &connectProxy{}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(conn)
		}
	}()

	return p, "http://" + ln.Addr().String()
}

func (p *connectProxy) serve(conn net.Conn) {
	defer conn.Close()

	br := bufio.NewReader(conn)
	req, err := http.ReadRequest(br)
	if err != nil || req.Method != http.MethodConnect {
		_, _ = io.WriteString(conn, "HTTP/1.1 405 Method Not Allowed\r\n\r\n")
		return
	}

	upstream, err := net.Dial("tcp", req.Host)
	if err != nil {
		_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer upstream.Close()

	p.tunnels.Add(1)
	_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")

	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(upstream, br)
		close(done)
	}()
	_, _ = io.Copy(conn, upstream)
	_ = conn.Close()
	<-done
}

// The workbook commands with --object reach the cluster as the other
// workbook commands do: the region block of the startup configuration (its
// address, its token, its placement through a proxy), not the cluster flags
// of the gitops commands. A laptop reaches the API through the bastion so.
func TestWorkbookCommands_ObjectThroughTheRegionsPlacement(t *testing.T) {
	c, server := newObjectCluster(t, map[string]any{"workbook": map[string]any{}},
		map[string]any{"binding": "norca-system.wb", "phase": "InSync", "lastAppliedCommit": "abcdef0123456789"})
	c.obj["Namespace"], c.obj["Name"] = "norca-system", "wb"
	proxy, proxyURL := startConnectProxy(t)

	t.Setenv("NORCA_ADDR", "http://127.0.0.1:1")
	t.Setenv("NORCA_TOKEN", "wrong-token")
	t.Setenv("WB_OBJECT_TOKEN", "region-token")

	cfg := filepath.Join(t.TempDir(), "region.hcl")
	body := `proxy "corp" {
  type = "http"
  url  = "` + proxyURL + `"
}

region "eu-1" {
  address   = "` + server + `"
  token_env = "WB_OBJECT_TOKEN"

  # The fake API listens on 127.0.0.1, which auto would take for the agent
  # of this machine: the proxy is named.
  placement {
    type  = "proxy"
    proxy = "corp"
  }
}
`
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{
		{"workbook", "status", "--object", "norca-system/wb", "--config", cfg},
		{"workbook", "pause", "--object", "norca-system/wb", "--config", cfg, "--reason", "freeze"},
		{"workbook", "resume", "--object", "norca-system/wb", "--config", cfg},
		{"workbook", "sync", "--object", "norca-system/wb", "--config", cfg},
	} {
		before := proxy.tunnels.Load()

		code, stdout, stderr := execute(t, args...)
		if code != exitOK {
			t.Fatalf("%v: code %d stdout %s stderr %s", args[1], code, stdout, stderr)
		}

		if proxy.tunnels.Load() == before {
			t.Errorf("%v did not go through the proxy of the region's placement", args[1])
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.tokens) == 0 {
		t.Fatal("the object API got no request")
	}

	for i, token := range c.tokens {
		if token != "region-token" {
			t.Errorf("%s went with the token %q, want the region's", c.queries[i], token)
		}
	}

	if spec, _ := c.obj["Spec"].(map[string]any); spec["sync_request"] == nil {
		t.Errorf("the spec after the commands: %v", spec)
	}
}

// A running watch says of a rejected commit what a sync of it runs.
func TestWorkbookStatus_OfAWatchWithARejectedCommit(t *testing.T) {
	watch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(gitops.TreeWatchStatus{Binding: "acme", Status: &gitops.BindingStatus{Binding: "acme",
			Phase: gitops.PhaseOutOfSync, RejectedCommit: "0123456789abcdef", RejectedReason: "Rejected"}})
	}))
	defer watch.Close()

	code, stdout, stderr := execute(t, "workbook", "status", "--addr", watch.URL)
	if code != exitOK || !strings.Contains(stdout,
		"was rejected; the watch waits for a new commit or workbook sync, which runs its branch or ref\n") {
		t.Fatalf("status: code %d stdout %s stderr %s", code, stdout, stderr)
	}
}

// The status of a Binding and of a running watch name the tag that a push chose, in
// the text and in the JSON.
func TestStatus_TheFollowedTag(t *testing.T) {
	const poll = "nothing runs by itself: it follows the tag v2, which its webhook filters no longer let in"
	_, server := newObjectCluster(t, map[string]any{"repository": map[string]any{"url": "u"}},
		map[string]any{"binding": "apps.shop", "phase": "InSync", "followedRef": "refs/tags/v2", "followedRepo": "https://git.example/o/r.git"})
	watch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(gitops.TreeWatchStatus{Binding: "acme", Status: &gitops.BindingStatus{Binding: "acme",
			Phase: gitops.PhaseInSync, FollowedRef: "refs/tags/v2", LastPollError: poll}})
	}))
	defer watch.Close()
	for _, tc := range []struct{ args, want []string }{
		{[]string{"gitops", "status", "--object", "apps/shop", "--server", server}, []string{"Follows:  tag v2, which a push chose\n"}},
		{[]string{"workbook", "status", "--object", "apps/shop", "--server", server, "--format", "json"}, []string{`"followedRef": "refs/tags/v2"`}},
		{[]string{"workbook", "status", "--addr", watch.URL}, []string{"Follows: tag v2, which a push chose\n", "Last poll: " + poll + "\n"}},
	} {
		code, stdout, stderr := execute(t, tc.args...)
		for _, want := range tc.want {
			if code != exitOK || !strings.Contains(stdout, want) {
				t.Errorf("%v: code %d, want %q\nstdout %s\nstderr %s", tc.args, code, want, stdout, stderr)
			}
		}
	}
}

// The resume of a Binding says what runs it next, as gitops resume does.
func TestGitOpsResume_ObjectSaysWhenTheNextRunComes(t *testing.T) {
	tags := map[string]any{"repository": map[string]any{"url": "https://git.example/o/r.git"}, "webhook": map[string]any{"secret": "x", "filter_tags": []any{"v*"}}}
	refused := func(followed string) map[string]any {
		return map[string]any{"rejectedCommit": "0123456789abcdef", "rejectedReason": "Rejected", "rejectedSpec": "a1", "followedRef": followed}
	}
	const only = "a deployment of the commit 0123456789ab was rejected, so it runs only when there is another one"
	for name, tc := range map[string]struct {
		spec, status map[string]any
		want         string
	}{
		"polls":    {map[string]any{"webhook": map[string]any{"secret": "x"}}, nil, "its next poll runs it"},
		"no polls": {map[string]any{"webhook": map[string]any{"secret": "x"}, "policy": map[string]any{"poll_interval": "off"}}, nil, "its next push runs it, because its polls are off"},
		"rejected": {tags, refused(""), only + "; gitops sync --object runs this one again"},
		"rejected, a published stack": {map[string]any{"published": map[string]any{"source": "norca/web"}}, refused(""),
			"a deployment of the version 0123456789ab was rejected, so it runs only when there is another one; gitops sync --object runs this one again"},
		"rejected, of a tag": {tags, refused("refs/tags/v2"), only},
		"a tag that the filters do not let in": {tags, map[string]any{"followedRef": "refs/tags/old-1"},
			"nothing runs it by itself: it follows the tag old-1, which its webhook filters no longer let in; a push that its webhook filters let in, or gitops sync, ends that"},
	} {
		t.Run(name, func(t *testing.T) {
			_, server := newObjectCluster(t, tc.spec, tc.status)
			code, stdout, stderr := execute(t, "gitops", "resume", "--object", "apps/shop", "--server", server)
			if want := "Binding object apps/shop resumed: " + tc.want + "\n"; code != exitOK || stdout != want {
				t.Fatalf("code %d\nstdout %s\nstderr %s\nwant %s", code, stdout, stderr, want)
			}
		})
	}
}

// The resume of a workbook watch says it too, by the status that the watcher answers.
func TestWorkbookResume_OfAWatchWithARejectedCommit(t *testing.T) {
	var st gitops.BindingStatus
	watch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(st) }))
	defer watch.Close()
	for _, tc := range []struct{ rejected, want string }{
		{"", "its next poll runs it, or its next push if its polls are off"},
		{"0123456789abcdef", "a deployment of the commit 0123456789ab was rejected, so it runs only when there is another one"},
	} {
		st = gitops.BindingStatus{Binding: "acme", RejectedCommit: tc.rejected, RejectedReason: "Rejected"}
		code, stdout, stderr := execute(t, "workbook", "resume", "--addr", watch.URL)
		if want := "workbook watch acme resumed: " + tc.want + " (workbook sync runs its branch or ref now)\n"; code != exitOK || stdout != want {
			t.Errorf("code %d\nstdout %s\nstderr %s\nwant %s", code, stdout, stderr, want)
		}
	}
}
