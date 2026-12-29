// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// treeServer answers the stacks API: the plan of each namespace from plans,
// and records the token of each plan and the registry syncs.
type treeServer struct {
	mu     sync.Mutex
	plans  map[string]string
	tokens map[string]string
	synced []string
	// releases is the answer of the list of releases, members that of the
	// servers.
	releases string
	members  string
	// refuseReleases answers the list of releases with 403, as to a token
	// that may not list every namespace.
	refuseReleases bool
}

func (s *treeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch {
	case strings.HasPrefix(r.URL.Path, "/v1/rigger/registry/") && strings.HasSuffix(r.URL.Path, "/sync"):
		s.synced = append(s.synced, strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/rigger/registry/"), "/sync"))
		_, _ = w.Write([]byte(`{}`))
	case r.URL.Path == "/v1/agent/self":
		_, _ = fmt.Fprint(w, `{"config":{"Region":"global"},"norca_version":"0.3.0"}`)
	case r.URL.Path == "/v1/agent/members":
		_, _ = fmt.Fprint(w, s.members)
	case r.URL.Path == "/v1/releases" && s.refuseReleases:
		http.Error(w, "Permission denied", http.StatusForbidden)
	case r.URL.Path == "/v1/releases":
		_, _ = fmt.Fprint(w, s.releases)
	case r.URL.Path == "/v1/rigger/stack/plan":
		ns := r.URL.Query().Get("namespace")
		s.tokens[ns] = r.Header.Get("X-Nomad-Token")
		_, _ = fmt.Fprint(w, s.plans[ns])
	default:
		http.Error(w, "not in the fake", http.StatusNotFound)
	}
}

// membersOf is the answer of the servers of the region global, one per
// version.
func membersOf(versions ...string) string {
	var list []string
	for i, v := range versions {
		list = append(list, fmt.Sprintf(`{"Name":"s%d","Status":"alive","Tags":{"role":"nomad","region":"global","norca_vsn":%q}}`, i, v))
	}
	return `{"Members":[` + strings.Join(list, ",") + `]}`
}

// stackPlanOf is the answer of a plan of one release.
func stackPlanOf(stack, ns, action, changes string) string {
	return fmt.Sprintf(`{"Plan":{"stack":%q,"region":"global","releases":[{"release":{"namespace":%q,"name":"r"},"action":%q,"module":{"name":"r"},"changes":[%s]}]}}`,
		stack, ns, action, changes)
}

// The exit codes and the JSON of tree plan and apply, the token of each
// stack from the startup configuration, and the registry sync before the
// plans.
func TestTreePlanCommand(t *testing.T) {
	t.Setenv("T_DEFAULT", "token-default")
	t.Setenv("T_APPS", "token-apps")

	srv := &treeServer{releases: "[]", members: membersOf("0.3.0", "0.3.1"), tokens: map[string]string{}, plans: map[string]string{
		"default": stackPlanOf("workbook-shared", "default", "unchanged", ""),
		"apps":    stackPlanOf("workbook-ns-apps", "apps", "upgrade", `{"kind":"job","name":"old","action":"delete"}`),
	}}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	dir := t.TempDir()
	for name, content := range map[string]string{
		"workbook/workbook.hcl":                         "workbook {\n  name    = \"acme\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n",
		"workbook/shared/namespaces/apps.namespace.hcl": "namespace \"apps\" {}\n",
		"workbook/namespaces/apps/jobs/api.norca.hcl":   "job \"api\" {}\n",
		"norca-workbook.hcl": "region \"global\" {\n  address   = \"" + ts.URL + "\"\n  token_env = \"T_DEFAULT\"\n\n" +
			"  scoped_token \"apps\" {\n    token_env = \"T_APPS\"\n    stacks    = [\"workbook-ns-apps\"]\n  }\n}\n\nsync_registries = [\"global\"]\n",
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	base := []string{"--config", filepath.Join(dir, "norca-workbook.hcl"), "-d", filepath.Join(dir, "workbook")}
	args := func(more ...string) []string { return append(append([]string{}, more...), base...) }

	// JSON: the plan of each stack, and why the run is blocked.
	code, stdout, stderr := execute(t, args("workbook", "plan", "--format", "json")...)
	if code != exitOK {
		t.Fatalf("plan --format json = %d, stderr %q", code, stderr)
	}

	var doc planJSON
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, stdout)
	}

	if doc.Schema != planSchema || doc.Tree != "acme" || len(doc.Stacks) != 2 || doc.Stacks[1].Blocked == "" || !strings.Contains(doc.Blocked, "needs --prune") {
		t.Fatalf("the JSON plan %+v", doc)
	}

	srv.mu.Lock()
	if srv.tokens["default"] != "token-default" || srv.tokens["apps"] != "token-apps" || len(srv.synced) != 1 || srv.synced[0] != "global" {
		t.Errorf("tokens %v, synced %v", srv.tokens, srv.synced)
	}
	srv.mu.Unlock()

	// A blocked run: 3 for plan --detailed-exitcode and for apply, which
	// applies nothing.
	if code, _, stderr := execute(t, args("workbook", "plan", "--detailed-exitcode")...); code != exitBlocked || strings.Contains(stderr, "[ERROR]") {
		t.Fatalf("a blocked plan = %d, stderr %q", code, stderr)
	}

	code, _, stderr = execute(t, args("workbook", "apply", "--yes")...)
	if code != exitBlocked || !strings.Contains(stderr, "the delete of the job old") || !strings.Contains(stderr, "needs --prune") {
		t.Fatalf("a blocked apply = %d, stderr %q", code, stderr)
	}

	// --kind blocks a stack that changes another kind.
	srv.mu.Lock()
	srv.plans["apps"] = stackPlanOf("workbook-ns-apps", "apps", "upgrade", `{"kind":"job","name":"api","action":"update"}`)
	srv.mu.Unlock()

	if code, _, _ := execute(t, args("workbook", "plan", "--detailed-exitcode")...); code != exitChanges {
		t.Fatalf("changes pending = %d, want %d", code, exitChanges)
	}

	if code, stdout, _ := execute(t, args("workbook", "plan", "--detailed-exitcode", "--kind", "variable")...); code != exitBlocked || !strings.Contains(stdout, "a kind this run may not change") {
		t.Fatalf("--kind variable = %d, stdout %q", code, stdout)
	}

	if code, _, stderr := execute(t, args("workbook", "plan", "--kind", "jobs")...); code != exitUsage || !strings.Contains(stderr, `"jobs" is no kind`) {
		t.Fatalf("--kind jobs = %d, stderr %q", code, stderr)
	}

	// Servers on different major.minor versions: plan warns, apply is
	// blocked unless --allow-mixed-versions.
	srv.mu.Lock()
	srv.members = membersOf("0.3.0", "0.4.0")
	srv.mu.Unlock()

	if code, _, stderr := execute(t, args("workbook", "plan")...); code != exitOK || !strings.Contains(stderr, "an upgrade runs") {
		t.Fatalf("plan with mixed versions = %d, stderr %q", code, stderr)
	}

	if code, _, stderr := execute(t, args("workbook", "apply", "--yes")...); code != exitBlocked || !strings.Contains(stderr, "--allow-mixed-versions") {
		t.Fatalf("apply with mixed versions = %d, stderr %q", code, stderr)
	}

	srv.mu.Lock()
	srv.members = membersOf("0.3.0")
	srv.mu.Unlock()

	// Nothing to change: 0.
	srv.mu.Lock()
	srv.plans["apps"] = stackPlanOf("workbook-ns-apps", "apps", "unchanged", "")
	srv.mu.Unlock()

	if code, stdout, _ := execute(t, args("workbook", "plan", "--detailed-exitcode")...); code != exitOK || !strings.Contains(stdout, "nothing to do") {
		t.Fatalf("in sync = %d, stdout %q", code, stdout)
	}

	// A saved plan: it still holds while the servers plan the same, and is
	// stale (3) once they plan something else.
	srv.mu.Lock()
	srv.plans["apps"] = stackPlanOf("workbook-ns-apps", "apps", "upgrade", `{"kind":"job","name":"api","action":"update"}`)
	srv.mu.Unlock()

	saved := filepath.Join(dir, "plan.json")
	if code, _, stderr := execute(t, args("workbook", "plan", "--out", saved)...); code != exitOK || !strings.Contains(stderr, "saved the plan") {
		t.Fatalf("plan --out = %d, stderr %q", code, stderr)
	}

	if code, stdout, stderr := execute(t, args("workbook", "apply", saved, "--replan")...); code != exitOK || !strings.Contains(stdout, "still holds") {
		t.Fatalf("apply --replan of a fresh plan = %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	// The apply of a saved plan plans as the plan was made: a --full it
	// was not made with is refused, and one made with --full is applied
	// with it, without --full on the command line.
	if code, _, stderr := execute(t, args("workbook", "apply", saved, "--full", "--replan")...); code != exitUsage || !strings.Contains(stderr, "was made without --full") {
		t.Fatalf("apply --full of a plan made without = %d, stderr %q", code, stderr)
	}

	savedFull := filepath.Join(dir, "plan-full.json")
	if code, _, stderr := execute(t, args("workbook", "plan", "--full", "--out", savedFull)...); code != exitOK || !strings.Contains(stderr, "saved the plan") {
		t.Fatalf("plan --full --out = %d, stderr %q", code, stderr)
	}

	if code, stdout, stderr := execute(t, args("workbook", "apply", savedFull, "--replan")...); code != exitOK || !strings.Contains(stdout, "still holds") {
		t.Fatalf("apply --replan of a plan made with --full = %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	srv.mu.Lock()
	srv.plans["apps"] = stackPlanOf("workbook-ns-apps", "apps", "upgrade", `{"kind":"job","name":"api","action":"update"},{"kind":"variable","name":"cfg","action":"create"}`)
	srv.mu.Unlock()

	code, stdout, _ = execute(t, args("workbook", "apply", saved, "--replan")...)
	if code != exitBlocked || !strings.Contains(stdout, "create of variable cfg in apps/r was not in the plan") {
		t.Fatalf("apply --replan of a stale plan = %d, stdout %q", code, stdout)
	}

	if code, _, stderr := execute(t, args("workbook", "apply", saved)...); code != exitBlocked || !strings.Contains(stderr, "stale plan") {
		t.Fatalf("apply of a stale plan = %d, stderr %q", code, stderr)
	}

	// --replan applies nothing: without the saved plan (left out, or an
	// unquoted empty variable) it is a usage error, never a plain apply
	// (doc/errors.md 8.1).
	if code, stdout, stderr := execute(t, args("workbook", "apply", "--replan", "--yes")...); code != exitUsage || !strings.Contains(stderr, "--replan needs PLAN_FILE") || strings.Contains(stdout, "Applying") {
		t.Fatalf("apply --replan without a plan file = %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	// The age of a saved plan is always checked: --max-plan-age must be
	// positive.
	for _, age := range []string{"0", "-1h"} {
		if code, _, stderr := execute(t, args("workbook", "apply", saved, "--max-plan-age", age)...); code != exitUsage || !strings.Contains(stderr, "--max-plan-age") {
			t.Fatalf("apply --max-plan-age %s = %d, stderr %q", age, code, stderr)
		}
	}
}

// The apply of a saved plan needs the prune flags that the plan was made with.
// Without them a release that the plan removes would stay, and the command would
// end with 0 and say that there is nothing to do.
func TestWorkbookApply_PruneFlagsOfTheSavedPlan(t *testing.T) {
	t.Setenv("T_DEFAULT", "token-default")

	srv := &treeServer{releases: "[]", members: membersOf("0.3.0"), tokens: map[string]string{}, plans: map[string]string{
		"default": stackPlanOf("workbook-shared", "default", "remove", `{"kind":"acl-policy","name":"old","action":"delete"}`),
	}}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	dir := t.TempDir()
	for name, content := range map[string]string{
		"workbook/workbook.hcl":                         "workbook {\n  name    = \"acme\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n",
		"workbook/shared/namespaces/apps.namespace.hcl": "namespace \"apps\" {}\n",
		"norca-workbook.hcl":                            "region \"global\" {\n  address   = \"" + ts.URL + "\"\n  token_env = \"T_DEFAULT\"\n}\n",
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	saved := filepath.Join(dir, "plan.json")
	run := func(t *testing.T, more ...string) (int, string, string) {
		t.Helper()
		return execute(t, append(more, "--config", filepath.Join(dir, "norca-workbook.hcl"), "-d", filepath.Join(dir, "workbook"))...)
	}

	for name, tc := range map[string]struct {
		made, given []string
		says        string // "" is a plan that holds
	}{
		"the same flags":        {made: []string{"--prune", "--prune-jobs"}, given: []string{"--prune-jobs", "--prune"}},
		"no flags":              {},
		"no flags, said so":     {given: []string{"--prune=false"}},
		"none of them":          {made: []string{"--prune"}, says: "was made with --prune, and this command line has no prune flag"},
		"none of all":           {made: []string{"--prune", "--prune-jobs", "--prune-data"}, says: "was made with --prune --prune-jobs --prune-data, and this command line has no prune flag"},
		"without --prune":       {made: []string{"--prune", "--prune-jobs"}, given: []string{"--prune-jobs"}, says: "was made with --prune --prune-jobs, and this command line has --prune-jobs"},
		"without --prune-jobs":  {made: []string{"--prune", "--prune-jobs"}, given: []string{"--prune"}, says: "was made with --prune --prune-jobs, and this command line has --prune"},
		"without --prune-data":  {made: []string{"--prune", "--prune-data"}, given: []string{"--prune"}, says: "was made with --prune --prune-data, and this command line has --prune"},
		"one that it had not":   {made: []string{"--prune"}, given: []string{"--prune", "--prune-data"}, says: "was made with --prune, and this command line has --prune --prune-data"},
		"a plan without a flag": {given: []string{"--prune"}, says: "was made with no prune flag, and this command line has --prune"},
	} {
		t.Run(name, func(t *testing.T) {
			if code, _, stderr := run(t, append([]string{"workbook", "plan", "--out", saved}, tc.made...)...); code != exitOK {
				t.Fatalf("plan --out = %d, stderr %q", code, stderr)
			}

			for _, replan := range []bool{true, false} {
				command := append([]string{"workbook", "apply", saved}, tc.given...)
				if replan {
					command = append(command, "--replan")
				}

				code, stdout, stderr := run(t, command...)

				switch {
				case tc.says != "":
					if code != exitUsage || !strings.Contains(stderr, "the plan "+saved+" "+tc.says) || stdout != "" {
						t.Errorf("%q = %d, stdout %q, stderr %q", command, code, stdout, stderr)
					}
				case replan:
					if code != exitOK || !strings.Contains(stdout, "still holds") {
						t.Errorf("%q = %d, stdout %q, stderr %q", command, code, stdout, stderr)
					}
				case !strings.Contains(stderr, "applying the saved plan"):
					t.Errorf("%q = %d, stdout %q, stderr %q", command, code, stdout, stderr)
				}
			}
		})
	}
}

// A search for the releases of removed namespace directories that fails
// is a warning of a plan, but stops a run with --prune: their removal is
// what it was asked for, and it would end with 0 and leave them running
// (doc/errors.md 8.7).
func TestTreePruneStopsWhenTheOrphansAreNotRead(t *testing.T) {
	t.Setenv("T_DEFAULT", "token-default")

	srv := &treeServer{refuseReleases: true, members: membersOf("0.3.0"), tokens: map[string]string{}, plans: map[string]string{
		"default": stackPlanOf("workbook-shared", "default", "unchanged", ""),
	}}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	dir := t.TempDir()
	for name, content := range map[string]string{
		"workbook/workbook.hcl": "workbook {\n  name    = \"acme\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n",
		"norca-workbook.hcl":    "region \"global\" {\n  address   = \"" + ts.URL + "\"\n  token_env = \"T_DEFAULT\"\n}\n\nlimits {\n  prune = true\n}\n",
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	base := []string{"--config", filepath.Join(dir, "norca-workbook.hcl"), "-d", filepath.Join(dir, "workbook")}

	code, _, stderr := execute(t, append([]string{"workbook", "plan"}, base...)...)
	if code != exitOK || !strings.Contains(stderr, "[WARN] the releases of removed namespace directories were not looked for") {
		t.Fatalf("plan = %d, stderr %q", code, stderr)
	}

	code, _, stderr = execute(t, append([]string{"workbook", "apply", "--prune", "--yes"}, base...)...)
	if code == exitOK || !strings.Contains(stderr, "were not looked for") || !strings.Contains(stderr, "Permission denied") {
		t.Fatalf("apply --prune = %d, stderr %q", code, stderr)
	}
}
