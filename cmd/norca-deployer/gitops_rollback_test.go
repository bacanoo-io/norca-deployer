// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// gitStackRepo is a git repository of one commit with the stack demo; it
// returns its file:// URL and the commit.
func gitStackRepo(t *testing.T) (url, commit string) {
	t.Helper()
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false, git.WithDefaultBranch("refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "stack.hcl"), []byte("rigger {\n  name      = \"demo\"\n  namespace = \"production\"\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Add("stack.hcl"); err != nil {
		t.Fatal(err)
	}
	h, err := w.Commit("demo", &git.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	return "file://" + filepath.ToSlash(dir), h.String()
}

// A rollback that only planned (a plan-only binding) says so, fails, and
// leaves the status alone: it said "rolled back and paused" and paused
// the binding (doc/errors.md 2.16).
func TestGitOpsRollback_APlanIsNoRollback(t *testing.T) {
	c, server := newCluster(t)
	url, commit := gitStackRepo(t)
	plan := filepath.Join(t.TempDir(), "plan.yaml")
	content := "inventory:\n  masters:\n    - host: 10.0.0.1\nrigger:\n  gitops:\n    enabled: true\n    bindings:\n" +
		"      - name: platform\n        namespace: production\n        forgejo:\n          url: " + url + "\n" +
		"        policy:\n          mode: plan-only\n          poll_interval: 'off'\n"
	if err := os.WriteFile(plan, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := execute(t, "gitops", "rollback", "platform", "-c", plan, "--server", server, "--commit", commit)
	if code == exitOK || strings.Contains(stdout, "rolled back") || !strings.Contains(stderr, "only planned") {
		t.Fatalf("code %d\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, call := range c.calls {
		if strings.HasPrefix(call, "PUT /v1/var/") {
			t.Fatalf("the status was written: %v", c.calls)
		}
	}
}

// gitops status says why it shows no status of the bindings when it has
// no client for the cluster (an unreadable CA file): it showed none
// without a word (doc/errors.md 2.16).
func TestGitOpsStatus_SaysWhyNoStatusIsShown(t *testing.T) {
	url, _ := gitStackRepo(t)
	plan := filepath.Join(t.TempDir(), "plan.yaml")
	content := "inventory:\n  masters:\n    - host: 10.0.0.1\nrigger:\n  gitops:\n    enabled: true\n    bindings:\n" +
		"      - name: platform\n        namespace: production\n        forgejo:\n          url: " + url + "\n"
	if err := os.WriteFile(plan, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := execute(t, "gitops", "status", "-c", plan, "--norca-ca-cert", filepath.Join(t.TempDir(), "missing.pem"))
	if code != exitOK || !strings.Contains(stdout, "Binding:   platform") || !strings.Contains(stderr, "missing.pem") {
		t.Fatalf("code %d\nstdout %s\nstderr %s", code, stdout, stderr)
	}
}

// bindingCluster is a Norca API that keeps the Variables with the status of
// the bindings, and in which every stack is in sync.
type bindingCluster struct {
	mu        sync.Mutex
	variables map[string]string // path to body
	planned   []string          // the commits of the plans, in their order
}

func newBindingCluster(t *testing.T) (*bindingCluster, string) {
	t.Helper()
	c := &bindingCluster{variables: map[string]string{}}
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	return c, srv.URL
}

func (c *bindingCluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	defer c.mu.Unlock()
	name, variable := strings.CutPrefix(r.URL.Path, "/v1/var/")
	switch {
	case variable && r.Method == http.MethodPut:
		c.variables[name] = string(body)
		_, _ = w.Write(body)
	case variable && c.variables[name] != "":
		_, _ = w.Write([]byte(c.variables[name]))
	case r.URL.Path == "/v1/rigger/info":
		_, _ = w.Write([]byte(`{"Version":"0.4.0","Evaluation":{"Mode":"process","MaxMemory":1073741824,"MemoryEnforced":true,"MaxTime":300000000000}}`))
	case r.URL.Path == "/v1/rigger/stack/plan":
		var req struct{ Origin map[string]string }
		_ = json.Unmarshal(body, &req)
		c.planned = append(c.planned, req.Origin["commit"])
		_, _ = w.Write([]byte(`{"Plan":{"stack":"demo","region":"global","releases":[` +
			`{"release":{"namespace":"production","name":"cache"},"action":"unchanged","module":{"name":"redis","version":"0.4.1"}}],"outputs":[]}}`))
	default:
		http.Error(w, "not of the test cluster", http.StatusNotFound)
	}
}

func (c *bindingCluster) plans() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.planned)
}

// After a rollback of a binding that a tag of filter_tags had deployed, the
// daemon leaves the older version in place: the poll holds at the commit of
// that tag, and not at the head of the branch, which the binding does not
// follow. A new tag runs again.
func TestGitOpsRollback_HoldsTheTagTheBindingFollows(t *testing.T) {
	c, server := newBindingCluster(t)
	url, v1 := gitStackRepo(t)
	repo, err := git.PlainOpen(filepath.FromSlash(strings.TrimPrefix(url, "file://")))
	if err != nil {
		t.Fatal(err)
	}
	w, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	commit := func(message string) string {
		h, err := w.Commit(message, &git.CommitOptions{AllowEmptyCommits: true, Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()}})
		if err != nil {
			t.Fatal(err)
		}
		return h.String()
	}
	tag := func(name, commit string) {
		if _, err := repo.CreateTag(name, plumbing.NewHash(commit), nil); err != nil {
			t.Fatal(err)
		}
	}
	tag("v1", v1)
	v2 := commit("v2")
	tag("v2", v2)
	commit("a commit that nobody released")

	plan := filepath.Join(t.TempDir(), "plan.yaml")
	content := "inventory:\n  masters:\n    - host: 10.0.0.1\nrigger:\n  gitops:\n    enabled: true\n    bindings:\n" +
		"      - name: platform\n        namespace: production\n        forgejo:\n          url: " + url + "\n" +
		"        webhook:\n          secret_key: not-a-secret-of-anybody\n          filter_tags: ['v*']\n"
	if err := os.WriteFile(plan, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	// The daemon, over the same status.
	client, err := (&clusterFlags{server: server}).client()
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := config.LoadFromFile(plan)
	if err != nil {
		t.Fatal(err)
	}
	daemon := gitops.NewReconciler(nil, client, time.Millisecond)
	t.Cleanup(daemon.Close)
	daemon.SetStore(&gitops.VariableStore{Client: client})
	daemon.RegisterBinding(loaded.AllGitOpsBindings()[0])
	push := func(tag string) {
		t.Helper()
		if err := daemon.ReconcileBinding(t.Context(), "platform", "webhook", &gitops.WebhookEvent{Event: "push", Tag: tag}); err != nil {
			t.Fatal(err)
		}
	}
	push("v1")
	push("v2")

	code, stdout, stderr := execute(t, "gitops", "rollback", "platform", "-c", plan, "--server", server, "--commit", v1)
	if code != exitOK || !strings.Contains(stdout, "rolled back to "+v1) {
		t.Fatalf("code %d\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	st, err := daemon.Status(t.Context(), "platform")
	if err != nil {
		t.Fatal(err)
	}
	if !st.Paused || st.PausedHead != v2 {
		t.Fatalf("paused %v until a commit other than %s, want %s, the one of the tag v2", st.Paused, st.PausedHead, v2)
	}

	daemon.PollOnce(t.Context(), "platform")
	if st, _ = daemon.Status(t.Context(), "platform"); !st.Paused || st.LastGoodCommit != v1 || st.LastSeenCommit != v2 {
		t.Fatalf("after the poll: %+v", st)
	}

	v3 := commit("v3")
	tag("v3", v3)
	push("v3")
	if got := c.plans(); !slices.Equal(got, []string{v1, v2, v1, v3}) {
		t.Fatalf("ran %v, want %v", got, []string{v1, v2, v1, v3})
	}
	if st, _ = daemon.Status(t.Context(), "platform"); st.Paused || st.LastGoodCommit != v3 {
		t.Fatalf("after the new tag: %+v", st)
	}
}
