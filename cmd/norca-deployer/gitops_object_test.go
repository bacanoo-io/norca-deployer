// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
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
	for _, want := range []string{"apps/shop", "Status:  Degraded", "Seen:", "01234567", "Error:    plan failed", "Failures: 2 in a row"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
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
