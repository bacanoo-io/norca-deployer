// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/object"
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
