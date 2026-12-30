// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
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
	refuses   int               // the HTTP status of each read of a Variable, when set
	reads     []string          // the reads of Variables, with their query
	changes   bool              // the stacks are not in sync
	writes    int               // the index of the last write of a Variable
	onRead    func()            // runs once, after the next read of a Variable
	release   string            // the answer for the release cache, "" for an error
}

// answer is a Variable with its index, as the servers give it.
func (c *bindingCluster) answer(name string) []byte {
	var variable map[string]any
	_ = json.Unmarshal([]byte(c.variables[name]), &variable)
	variable["ModifyIndex"] = c.index()
	body, _ := json.Marshal(variable)
	return body
}

// index is the index of a Variable that is there. One index for all is enough.
func (c *bindingCluster) index() int { return c.writes + 10 }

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
	if variable && r.Method == http.MethodGet {
		c.reads = append(c.reads, r.URL.RequestURI())
		if c.onRead != nil {
			defer c.onRead()
			c.onRead = nil
		}
	}
	index := 0
	if c.variables[name] != "" {
		index = c.index()
	}
	switch {
	case variable && r.Method == http.MethodGet && c.refuses != 0:
		http.Error(w, "refused", c.refuses)
	case variable && r.Method == http.MethodPut && r.URL.Query().Get("cas") != strconv.Itoa(index):
		http.Error(w, "written meanwhile", http.StatusConflict)
	case variable && r.Method == http.MethodPut:
		c.writes++
		c.variables[name] = string(body)
		_, _ = w.Write(body)
	case variable && c.variables[name] != "":
		_, _ = w.Write(c.answer(name))
	case r.URL.Path == "/v1/release/cache" && c.release == "":
		http.Error(w, "no leader", http.StatusInternalServerError)
	case r.URL.Path == "/v1/release/cache":
		_, _ = w.Write([]byte(c.release))
	case r.URL.Path == "/v1/rigger/info":
		_, _ = w.Write([]byte(`{"Version":"0.4.0","Evaluation":{"Mode":"process","MaxMemory":1073741824,"MemoryEnforced":true,"MaxTime":300000000000}}`))
	case r.URL.Path == "/v1/rigger/stack/plan":
		var req struct{ Origin map[string]string }
		_ = json.Unmarshal(body, &req)
		c.planned = append(c.planned, req.Origin["commit"])
		action := "unchanged"
		if c.changes {
			action = "install"
		}
		_, _ = w.Write([]byte(`{"Plan":{"stack":"demo","region":"global","releases":[` +
			`{"release":{"namespace":"production","name":"cache"},"action":"` + action + `","module":{"name":"redis","version":"0.4.1"}}],"outputs":[]}}`))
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

// A rollback of a binding that somebody paused says that it stays paused, and a
// new commit does not run before gitops resume.
func TestGitOpsRollback_APausedBindingStaysPaused(t *testing.T) {
	c, server := newBindingCluster(t)
	url, first := gitStackRepo(t)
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
	commit("second")

	plan := filepath.Join(t.TempDir(), "plan.yaml")
	content := "inventory:\n  masters:\n    - host: 10.0.0.1\nrigger:\n  gitops:\n    enabled: true\n    bindings:\n" +
		"      - name: platform\n        namespace: production\n        forgejo:\n          url: " + url + "\n"
	if err := os.WriteFile(plan, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(says string, args ...string) {
		t.Helper()
		if code, stdout, stderr := execute(t, append(args, "-c", plan, "--server", server)...); code != exitOK || !strings.Contains(stdout, says) {
			t.Fatalf("%q: code %d\nstdout %s\nstderr %s", args, code, stdout, stderr)
		}
	}
	run("paused", "gitops", "pause", "platform", "--reason", "incident")
	run("rolled back to "+first+"; it stays paused until gitops resume\n", "gitops", "rollback", "platform", "--commit", first)

	client, err := (&clusterFlags{server: server}).client()
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := config.LoadFromFile(plan)
	if err != nil {
		t.Fatal(err)
	}
	b := loaded.AllGitOpsBindings()[0]
	store := &gitops.VariableStore{Client: client}
	third := commit("third")
	runs := func() (bool, *gitops.BindingStatus) {
		t.Helper()
		st, err := store.Load(t.Context(), &b)
		if err != nil {
			t.Fatal(err)
		}
		return st.NeedsRun(third, b.MaxFailures(), time.Now()), st
	}
	if ok, st := runs(); ok || !st.Paused || st.PauseReason != "incident" {
		t.Fatalf("after the rollback: a new commit runs %t, status %+v", ok, st)
	}
	run("resumed", "gitops", "resume", "platform")
	if ok, st := runs(); !ok {
		t.Fatalf("after gitops resume: a new commit does not run, status %+v", st)
	}

	// Without a pause before it, a new commit runs.
	run("rolled back to "+first+" and paused until a new commit\n", "gitops", "rollback", "platform", "--commit", first)
	if ok, st := runs(); ok || st.PausedHead != third {
		t.Fatalf("after the second rollback: the head runs %t, status %+v", ok, st)
	}
	if got := c.plans(); !slices.Equal(got, []string{first, first}) {
		t.Fatalf("ran %v", got)
	}
}

// pgpKey is a new PGP key that signs commits and tags.
type pgpKey struct{ entity *openpgp.Entity }

func newPGPKey(t *testing.T, name string) pgpKey {
	t.Helper()
	e, err := openpgp.NewEntity(name, "", name+"@example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	return pgpKey{e}
}

func (k pgpKey) Sign(_ context.Context, message io.Reader) ([]byte, error) {
	var buf bytes.Buffer
	err := openpgp.ArmoredDetachSign(&buf, k.entity, message, nil)
	return buf.Bytes(), err
}

// public is the armored public key.
func (k pgpKey) public(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := armor.Encode(&buf, openpgp.PublicKeyType, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := k.entity.Serialize(w); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// A project that signs its tags and not its commits rolls back to a release
// that ran before: the tag that filter_tags let in vouches for its commit.
// No other tag does. gitops run --commit takes the same commits.
func TestGitOpsRollback_TheTagSignsTheCommit(t *testing.T) {
	_, server := newBindingCluster(t)
	release, stranger := newPGPKey(t, "release"), newPGPKey(t, "stranger")
	url, first := gitStackRepo(t)
	repo, err := git.PlainOpen(filepath.FromSlash(strings.TrimPrefix(url, "file://")))
	if err != nil {
		t.Fatal(err)
	}
	w, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	who := &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()}
	commit := func(message string) string {
		h, err := w.Commit(message, &git.CommitOptions{AllowEmptyCommits: true, Author: who})
		if err != nil {
			t.Fatal(err)
		}
		return h.String()
	}
	tag := func(name, commit string, signer git.Signer) {
		if _, err := repo.CreateTag(name, plumbing.NewHash(commit), &git.CreateTagOptions{Tagger: who, Message: name, Signer: signer}); err != nil {
			t.Fatal(err)
		}
	}
	tag("v1", first, release)
	byStranger, otherName, noTag := commit("a"), commit("b"), commit("c")
	tag("v2", byStranger, stranger)
	tag("nightly", otherName, release)
	tag("v3", commit("d"), release)

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "release.asc"), release.public(t), 0o600); err != nil {
		t.Fatal(err)
	}
	plan := filepath.Join(dir, "plan.yaml")
	content := "inventory:\n  masters:\n    - host: 10.0.0.1\nrigger:\n  gitops:\n    enabled: true\n    bindings:\n" +
		"      - name: platform\n        namespace: production\n        forgejo:\n          url: " + url + "\n" +
		"        webhook:\n          secret_key: not-a-secret-of-anybody\n          filter_tags: ['v*']\n" +
		"        verify:\n          public_keys: ['!file:" + filepath.ToSlash(filepath.Join(dir, "release.asc")) + "']\n"
	if err := os.WriteFile(plan, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, commit string
		ok           bool
	}{
		{"a tag of filter_tags", first, true},
		{"a tag of another key", byStranger, false},
		{"a tag that filter_tags does not let in", otherName, false},
		{"no tag", noTag, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := execute(t, "gitops", "run", "-c", plan, "--server", server, "--commit", tc.commit, "--force")
			if (code == exitOK) != tc.ok || strings.Contains(stdout, "tag v1 signed by release") != tc.ok || strings.Contains(stderr, "signature verification failed") == tc.ok {
				t.Errorf("gitops run --commit: code %d\nstdout %s\nstderr %s", code, stdout, stderr)
			}
			code, stdout, stderr = execute(t, "gitops", "rollback", "platform", "-c", plan, "--server", server, "--commit", tc.commit)
			if tc.ok {
				if code != exitOK || !strings.Contains(stdout, "tag v1 signed by release") || !strings.Contains(stdout, "rolled back to "+tc.commit) {
					t.Fatalf("code %d\nstdout %s\nstderr %s", code, stdout, stderr)
				}
				return
			}
			if code == exitOK || !strings.Contains(stderr, "signature verification failed") {
				t.Fatalf("code %d\nstdout %s\nstderr %s", code, stdout, stderr)
			}
		})
	}
}

// A command that changes the status of a binding keeps what the daemon wrote
// between the read and the write of the command: here the tag of a push.
func TestStatusCommands_KeepAWriteOfTheDaemon(t *testing.T) {
	repo := newBoundRepo(t)
	plan := repo.plan(t, "", "")
	for name, args := range map[string]func(server string) []string{
		"gitops pause": func(server string) []string {
			return []string{"gitops", "pause", "platform", "-c", plan, "--server", server}
		},
		"gitops resume": func(server string) []string {
			return []string{"gitops", "resume", "platform", "-c", plan, "--server", server}
		},
		"workbook pause": func(server string) []string {
			cfg := filepath.Join(t.TempDir(), "norca-workbook.hcl")
			if err := os.WriteFile(cfg, []byte("region \"eu-1\" {\n  address = \""+server+"\"\n}\n\n"+
				"watch {\n  binding \"platform\" {\n    region = \"eu-1\"\n\n"+
				"    forgejo {\n      url    = \""+repo.url+"\"\n      branch = \"main\"\n    }\n  }\n}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			return []string{"workbook", "pause", "--config", cfg}
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, server := newBindingCluster(t)
			c.onRead = func() {
				status := `{"binding":"platform","followedRef":"refs/tags/v1"}`
				body, _ := json.Marshal(map[string]any{"Items": map[string]string{"status": status}})
				c.variables["gitops/platform/status"] = string(body)
				c.writes++
			}
			if code, stdout, stderr := execute(t, args(server)...); code != exitOK {
				t.Fatalf("code %d\nstdout %s\nstderr %s", code, stdout, stderr)
			}
			var variable struct{ Items map[string]string }
			var st gitops.BindingStatus
			_ = json.Unmarshal([]byte(c.variables["gitops/platform/status"]), &variable)
			if err := json.Unmarshal([]byte(variable.Items["status"]), &st); err != nil {
				t.Fatal(err)
			}
			if st.FollowedRef != "refs/tags/v1" || st.Paused != strings.Contains(name, "pause") {
				t.Fatalf("status %+v", st)
			}
		})
	}
}
