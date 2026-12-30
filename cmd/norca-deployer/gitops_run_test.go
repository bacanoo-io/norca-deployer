// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

// boundRepo is a repository of gitStackRepo to which a test adds commits.
type boundRepo struct {
	url, first string
	repo       *git.Repository
}

func newBoundRepo(t *testing.T) *boundRepo {
	t.Helper()
	r := &boundRepo{}
	r.url, r.first = gitStackRepo(t)
	var err error
	if r.repo, err = git.PlainOpen(filepath.FromSlash(strings.TrimPrefix(r.url, "file://"))); err != nil {
		t.Fatal(err)
	}
	return r
}

// commit adds a commit with some files, and a tag to it when one is named.
func (r *boundRepo) commit(t *testing.T, tag string, files map[string]string) string {
	t.Helper()
	w, err := r.repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(filepath.FromSlash(strings.TrimPrefix(r.url, "file://")), name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Add(name); err != nil {
			t.Fatal(err)
		}
	}
	h, err := w.Commit("a commit", &git.CommitOptions{AllowEmptyCommits: true, Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	if tag != "" {
		if _, err := r.repo.CreateTag(tag, plumbing.NewHash(h.String()), nil); err != nil {
			t.Fatal(err)
		}
	}
	return h.String()
}

// plan writes a plan with the binding platform of the repository. repository and
// binding are more lines of the two blocks.
func (r *boundRepo) plan(t *testing.T, repository, binding string) string {
	t.Helper()
	plan := filepath.Join(t.TempDir(), "plan.yaml")
	content := "inventory:\n  masters:\n    - host: 10.0.0.1\nrigger:\n  gitops:\n    enabled: true\n    bindings:\n" +
		"      - name: platform\n        namespace: production\n        forgejo:\n          url: " + r.url + "\n" + repository + binding
	if err := os.WriteFile(plan, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return plan
}

// has gives the binding platform a status.
func (c *bindingCluster) has(t *testing.T, set func(*gitops.BindingStatus)) {
	t.Helper()
	st := &gitops.BindingStatus{Binding: "platform"}
	set(st)
	status, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{"Items": map[string]string{"status": string(status)}})
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.variables["gitops/platform/status"] = string(body)
}

// closedWindow is a change window that opens in three days.
func closedWindow() string {
	return time.Now().UTC().AddDate(0, 0, 3).Weekday().String()[:3] + " 00:00-24:00 UTC"
}

func windowPolicy(window string) string {
	return "        policy:\n          window: \"" + window + "\"\n"
}

// rejected gives a status a commit whose deployment a person rejected, or a
// newer version replaced.
func rejected(st *gitops.BindingStatus, commit, reason string) {
	st.ApprovalCommit = commit
	st.Rejected(reason)
}

// gitops run does not run a binding that is paused, at a rejected version or
// outside its change window: it says why, with the exit code of a blocked run,
// and needs no secret of the binding for it, unless a new commit may run. --force
// runs it, and the warning names each reason. A run that only plans is not stopped.
// The status stays as it is.
func TestGitOpsRun_AHeldBinding(t *testing.T) {
	repo := newBoundRepo(t)
	const notHere = "          auth_secret: \"!file:not-on-this-machine\"\n"
	for name, tc := range map[string]struct {
		set    func(*gitops.BindingStatus)
		policy string
		secret string // the secret of the repository that is not there
		says   string
	}{
		"paused": {set: func(st *gitops.BindingStatus) { st.Pause("incident") }, secret: notHere,
			says: "it is paused: incident; gitops resume ends the pause"},
		"destroyed": {set: (*gitops.BindingStatus).Destroyed, secret: notHere,
			says: "it is paused: destroyed by gitops destroy: gitops resume lets it install again; gitops resume ends the pause"},
		"rolled back": {set: func(st *gitops.BindingStatus) { st.RolledBack("a1a1a1", repo.first) },
			says: "it is paused: rolled back to a1a1a1 by gitops rollback: paused until a commit other than " + repo.first + "; a new commit or gitops resume ends the pause"},
		"rejected": {set: func(st *gitops.BindingStatus) { rejected(st, repo.first, "Rejected") },
			says: "a deployment of the commit " + repo.first[:12] + " was rejected; a new commit runs"},
		"rolled back, outside the window": {set: func(st *gitops.BindingStatus) { st.RolledBack("a1a1a1", repo.first) }, policy: windowPolicy(closedWindow()),
			says: "it is outside its change window " + closedWindow() + ", which opens at " + time.Now().UTC().AddDate(0, 0, 3).Format("2006-01-02") + "T00:00:00Z" +
				"; and it is paused: rolled back to a1a1a1 by gitops rollback: paused until a commit other than " + repo.first + "; a new commit or gitops resume ends the pause"},
		"outside the window": {set: func(*gitops.BindingStatus) {}, policy: windowPolicy(closedWindow()), secret: notHere,
			says: "it is outside its change window " + closedWindow() + ", which opens at " + time.Now().UTC().AddDate(0, 0, 3).Format("2006-01-02") + "T00:00:00Z"},
	} {
		t.Run(name, func(t *testing.T) {
			c, server := newBindingCluster(t)
			c.has(t, tc.set)
			before := maps.Clone(c.variables)

			code, stdout, stderr := execute(t, "gitops", "run", "-c", repo.plan(t, tc.secret, tc.policy), "--server", server)
			if code != exitBlocked || stderr != "[ERROR] gitops binding platform: blocked: "+tc.says+", and --force runs the binding anyway\n" || strings.Contains(stdout, "[OK]") {
				t.Fatalf("code %d\nstdout %s\nstderr %s\nwant %s", code, stdout, stderr, tc.says)
			}
			if got := c.plans(); len(got) != 0 {
				t.Fatalf("ran %v", got)
			}

			plan := repo.plan(t, "", tc.policy)
			code, stdout, stderr = execute(t, "gitops", "run", "-c", plan, "--server", server, "--force")
			if code != exitOK || !strings.Contains(stdout, "[OK] ") || stderr != "[WARN] --force runs the binding platform, but "+tc.says+"\n" {
				t.Fatalf("--force: code %d\nstdout %s\nstderr %s", code, stdout, stderr)
			}
			code, stdout, stderr = execute(t, "gitops", "run", "-c", plan, "--server", server, "--mode", "plan-only")
			if code != exitOK || stderr != "" {
				t.Fatalf("--mode plan-only: code %d\nstdout %s\nstderr %s", code, stdout, stderr)
			}
			if got := c.plans(); !slices.Equal(got, []string{repo.first, repo.first}) {
				t.Fatalf("ran %v", got)
			}
			if !maps.Equal(before, c.variables) {
				t.Fatalf("the status changed: %v", c.variables)
			}
		})
	}
}

// --force goes on past a pause and the change window only: a frozen commit and a
// binding with the mode plan-only are still planned.
func TestGitOpsRun_ForceOnlyPlansWhatOnlyPlans(t *testing.T) {
	frozen := newBoundRepo(t)
	frozen.commit(t, "", map[string]string{gitops.FreezeFile: "the end of the year\n"})
	for name, tc := range map[string]struct {
		repo         *boundRepo
		policy, says string
	}{
		"a freeze file":      {frozen, "", "the end of the year"},
		"the mode plan-only": {newBoundRepo(t), "        policy:\n          mode: plan-only\n          poll_interval: 'off'\n", "mode: plan-only"},
	} {
		t.Run(name, func(t *testing.T) {
			c, server := newBindingCluster(t)
			c.changes = true
			c.has(t, func(st *gitops.BindingStatus) { st.Pause("incident") })
			code, stdout, stderr := execute(t, "gitops", "run", "-c", tc.repo.plan(t, "", tc.policy), "--server", server, "--force")
			if code != exitOK || !strings.Contains(stdout, tc.says) || !strings.Contains(stdout, " planned, nothing applied, in ") || len(c.plans()) != 1 {
				t.Fatalf("code %d, plans %v\nstdout %s\nstderr %s", code, c.plans(), stdout, stderr)
			}
		})
	}
}

// After a rollback a new commit runs. The commit that the rollback took away
// does not, however the flags name it, also when the branch has a new commit.
func TestGitOpsRun_AfterARollback(t *testing.T) {
	for name, branch := range map[string]string{"no branch in the plan": "", "a branch in the plan": "          branch: main\n"} {
		t.Run(name, func(t *testing.T) { runAfterARollback(t, branch) })
	}
}

func runAfterARollback(t *testing.T, branch string) {
	t.Helper()
	repo := newBoundRepo(t)
	good := repo.commit(t, "v3", nil)
	bad := repo.commit(t, "v2", nil)
	c, server := newBindingCluster(t)
	c.has(t, func(st *gitops.BindingStatus) { st.RolledBack(repo.first, bad) })
	plan := repo.plan(t, branch, "")
	run := func(args ...string) int {
		t.Helper()
		code, stdout, stderr := execute(t, append([]string{"gitops", "run", "-c", plan, "--server", server}, args...)...)
		if code != exitOK && (code != exitBlocked || !strings.Contains(stderr, "it is paused: rolled back to "+repo.first)) {
			t.Fatalf("%v: code %d\nstdout %s\nstderr %s", args, code, stdout, stderr)
		}
		return code
	}
	badly := [][]string{{"--tag", "v2"}, {"--commit", bad}, {"--commit", bad[:10]}, {"--ref", "refs/tags/v2"}, {"--ref", "v2"}, {"--ref", bad},
		{"--ref", "v2", "--tag", "v3"}, {"--ref", "v2", "--branch", "main"}, {"--tag", "v2", "--branch", "main"}, {"--commit", bad, "--ref", "v3"}}
	for _, args := range append([][]string{nil}, badly...) {
		if run(args...) == exitOK {
			t.Errorf("%v runs the commit that was rolled back", args)
		}
	}
	for _, args := range [][]string{{"--ref", "v3"}, {"--ref", "v3", "--tag", "v2"}, {"--tag", "v3"}} {
		if run(args...) != exitOK {
			t.Errorf("%v does not run another commit", args)
		}
	}
	next := repo.commit(t, "", nil)
	if run() != exitOK || run("--commit", repo.first) != exitOK {
		t.Error("another commit does not run")
	}
	for _, args := range badly {
		if run(args...) == exitOK {
			t.Errorf("%v runs the commit that was rolled back, after a new one", args)
		}
	}
	if got, want := c.plans(), []string{good, good, good, next, repo.first}; !slices.Equal(got, want) {
		t.Errorf("ran %v, want %v", got, want)
	}
}

// A rejected version does not run, however the flags name it. Each other one
// does, and a version that another one replaced.
func TestGitOpsRun_ARejectedVersion(t *testing.T) {
	repo := newBoundRepo(t)
	bad := repo.commit(t, "v2", nil)
	next := repo.commit(t, "", nil)
	branch := plumbing.NewHashReference("refs/heads/bad", plumbing.NewHash(bad))
	if err := repo.repo.Storer.SetReference(branch); err != nil {
		t.Fatal(err)
	}
	plan := repo.plan(t, "", "")
	for name, tc := range map[string]struct {
		reason string
		flags  []string
		ran    string // "" when nothing ran
	}{
		"the head of the branch": {"Rejected", nil, next},
		"--commit of another":    {"Rejected", []string{"--commit", repo.first}, repo.first},
		"--tag":                  {"Rejected", []string{"--tag", "v2"}, ""},
		"--branch":               {"Rejected", []string{"--branch", "bad"}, ""},
		"--ref":                  {"Rejected", []string{"--ref", "refs/tags/v2"}, ""},
		"--commit":               {"Rejected", []string{"--commit", bad}, ""},
		"--commit, its start":    {"Rejected", []string{"--commit", bad[:10]}, ""},
		"--tag and --force":      {"Rejected", []string{"--tag", "v2", "--force"}, bad},
		"--tag, only a plan":     {"Rejected", []string{"--tag", "v2", "--mode", "plan-only"}, bad},
		"--tag of a replaced":    {"Superseded", []string{"--tag", "v2"}, bad},
	} {
		t.Run(name, func(t *testing.T) {
			c, server := newBindingCluster(t)
			c.has(t, func(st *gitops.BindingStatus) { rejected(st, bad, tc.reason) })
			code, stdout, stderr := execute(t, append([]string{"gitops", "run", "-c", plan, "--server", server}, tc.flags...)...)
			wantCode, want := exitOK, []string{tc.ran}
			if tc.ran == "" {
				wantCode, want = exitBlocked, nil
				if !strings.Contains(stderr, "a deployment of the commit "+bad[:12]+" was rejected; a new commit runs, and --force runs the binding anyway\n") {
					t.Errorf("stderr %s", stderr)
				}
			}
			if code != wantCode || !slices.Equal(c.plans(), want) {
				t.Fatalf("code %d, ran %v, want %v\nstdout %s\nstderr %s", code, c.plans(), want, stdout, stderr)
			}
		})
	}
}

// After the rollback of a rejected version the pause of the rollback holds it. A
// new commit runs, and gitops resume lets the version run again, as the text of
// the pause says.
func TestGitOpsRun_ARejectedVersionAfterARollback(t *testing.T) {
	repo := newBoundRepo(t)
	bad := repo.commit(t, "", nil)
	c, server := newBindingCluster(t)
	c.has(t, func(st *gitops.BindingStatus) {
		st.LastAppliedCommit, st.PreviousAppliedCommit = bad, repo.first
		rejected(st, bad, "Rejected")
	})
	plan := repo.plan(t, "", "")
	run := func(want int, says string, args ...string) {
		t.Helper()
		if code, stdout, stderr := execute(t, append(args, "-c", plan, "--server", server)...); code != want || !strings.Contains(stdout+stderr, says) {
			t.Fatalf("%v: code %d, want %d\nstdout %s\nstderr %s\nwant %s", args, code, want, stdout, stderr, says)
		}
	}
	run(exitOK, "rolled back to "+repo.first+" and paused until a new commit\n", "gitops", "rollback", "platform")
	run(exitBlocked, "it is paused: rolled back to "+repo.first, "gitops", "run")
	run(exitOK, "[OK] ", "gitops", "run", "--commit", repo.first)
	run(exitOK, "resumed", "gitops", "resume", "platform")
	run(exitOK, "[OK] ", "gitops", "run")
	if want := []string{repo.first, repo.first, bad}; !slices.Equal(c.plans(), want) {
		t.Fatalf("ran %v, want %v", c.plans(), want)
	}
}

// Inside its window a binding runs as one without a window.
func TestGitOpsRun_InsideTheWindow(t *testing.T) {
	repo := newBoundRepo(t)
	c, server := newBindingCluster(t)
	code, stdout, stderr := execute(t, "gitops", "run", "-c", repo.plan(t, "", windowPolicy("* 00:00-24:00 UTC")), "--server", server)
	if code != exitOK || stderr != "" || len(c.plans()) != 1 {
		t.Fatalf("code %d\nstdout %s\nstderr %s", code, stdout, stderr)
	}
}

// gitops run takes the tag that a push chose for the binding, and not the branch
// of the plan. A flag that names a branch, tag, ref or commit counts before it.
func TestGitOpsRun_TheTagThatTheBindingFollows(t *testing.T) {
	repo := newBoundRepo(t)
	v2, v3 := repo.commit(t, "v2", nil), repo.commit(t, "v3", nil)
	head := repo.commit(t, "", nil)
	const webhook = "        webhook:\n          secret_key: not-a-secret-of-anybody\n          filter_tags: ['v*']\n"
	plan := repo.plan(t, "", webhook)
	for name, tc := range map[string]struct {
		flags []string
		want  string
	}{
		"no flag":              {nil, v2},
		"a run that only plan": {[]string{"--mode", "plan-only"}, v2},
		"--branch":             {[]string{"--branch", "main"}, head},
		"--tag":                {[]string{"--tag", "v3"}, v3},
		"--ref":                {[]string{"--ref", "refs/tags/v3"}, v3},
		"--commit":             {[]string{"--commit", repo.first}, repo.first},
	} {
		t.Run(name, func(t *testing.T) {
			c, server := newBindingCluster(t)
			c.has(t, func(st *gitops.BindingStatus) { st.FollowedRef = "refs/tags/v2" })
			code, stdout, stderr := execute(t, append([]string{"gitops", "run", "-c", plan, "--server", server}, tc.flags...)...)
			if code != exitOK || stderr != "" || !slices.Equal(c.plans(), []string{tc.want}) {
				t.Fatalf("code %d, ran %v, want %s\nstdout %s\nstderr %s", code, c.plans(), tc.want, stdout, stderr)
			}
			if says := strings.Contains(stdout, "Follows:      tag v2, which a push chose\n"); says != (tc.want == v2) {
				t.Errorf("names the tag %t\n%s", says, stdout)
			}
		})
	}
}

// Without the right to read the status the command warns and runs the binding,
// but not outside the window, which the plan has. After any other error nobody
// knows whether the binding is paused, and it does not run.
func TestGitOpsRun_AStatusThatIsNotRead(t *testing.T) {
	repo := newBoundRepo(t)
	const webhook = "        webhook:\n          secret_key: not-a-secret-of-anybody\n          filter_tags: ['v*']\n"
	const noRight = "[WARN] The status of the binding platform was not read: the token has no right to read the Variable " +
		"gitops/platform/status in the namespace production. The run goes on, but it does not know "
	const itsTag = "which tag or branch the last push chose, and takes the one of the plan.\n"
	const held = "whether the binding is paused or its version was rejected"
	for name, tc := range map[string]struct {
		status  int
		binding string
		flags   []string
		code    int
		says    string
	}{
		"no right":                     {http.StatusForbidden, "", nil, exitOK, noRight + held + ".\n"},
		"no right, a filter":           {http.StatusForbidden, webhook, nil, exitOK, noRight + held + ", nor " + itsTag},
		"no right, a filter, a plan":   {http.StatusForbidden, webhook, []string{"--mode", "plan-only"}, exitOK, noRight + itsTag},
		"no right, a closed window":    {http.StatusForbidden, windowPolicy(closedWindow()), nil, exitBlocked, "it is outside its change window"},
		"a broken server":              {http.StatusInternalServerError, "", nil, exitError, "reading the status of the binding platform: HTTP 500"},
		"a broken server, --force":     {http.StatusInternalServerError, "", []string{"--force"}, exitError, "HTTP 500"},
		"a broken server, a plan":      {http.StatusInternalServerError, "", []string{"--mode", "plan-only"}, exitOK, ""},
		"a broken server, a tag, plan": {http.StatusInternalServerError, webhook, []string{"--mode", "plan-only"}, exitError, "HTTP 500"},
	} {
		t.Run(name, func(t *testing.T) {
			c, server := newBindingCluster(t)
			c.refuses = tc.status
			code, stdout, stderr := execute(t, append([]string{"gitops", "run", "-c", repo.plan(t, "", tc.binding), "--server", server}, tc.flags...)...)
			if code != tc.code || !strings.Contains(stderr, tc.says) || (tc.says == "" && stderr != "") {
				t.Fatalf("code %d, want %d\nstdout %s\nstderr %s\nwant %s", code, tc.code, stdout, stderr, tc.says)
			}
			if ran := len(c.plans()) == 1; ran != (tc.code == exitOK) {
				t.Fatalf("ran %t", ran)
			}
		})
	}
}

// The status is that of the binding in the plan, wherever the flags send the
// stack. A run of a repository that the flags name has no status.
func TestGitOpsRun_WhoseStatusIsRead(t *testing.T) {
	repo := newBoundRepo(t)
	for name, tc := range map[string]struct {
		args []string
		want []string
	}{
		"another namespace": {[]string{"-c", repo.plan(t, "", ""), "--namespace", "test"}, []string{"/v1/var/gitops/platform/status?namespace=production"}},
		"--url":             {[]string{"--url", repo.url, "--provider", "forgejo", "--force"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			c, server := newBindingCluster(t)
			code, stdout, stderr := execute(t, append([]string{"gitops", "run", "--server", server}, tc.args...)...)
			if code != exitOK || stderr != "" || !slices.Equal(c.reads, tc.want) {
				t.Fatalf("code %d, read %v, want %v\nstdout %s\nstderr %s", code, c.reads, tc.want, stdout, stderr)
			}
		})
	}
}

// The secrets of the other bindings of the plan are not needed.
func TestGitOpsRun_NeedsOnlyItsOwnSecrets(t *testing.T) {
	repo := newBoundRepo(t)
	const other = "      - name: other\n        namespace: production\n        forgejo:\n          url: https://git.example/o/r.git\n          auth_secret: \"!file:not-on-this-machine\"\n"
	plan := repo.plan(t, "", other)
	c, server := newBindingCluster(t)
	if code, _, stderr := execute(t, "gitops", "run", "-c", plan, "--server", server); code != exitOK || len(c.plans()) != 1 {
		t.Fatalf("code %d stderr %s", code, stderr)
	}
	if code, _, stderr := execute(t, "gitops", "run", "-c", plan, "--server", server, "--binding", "other"); code != exitError || !strings.Contains(stderr, "not-on-this-machine") {
		t.Fatalf("the other one: code %d stderr %s", code, stderr)
	}
}

// A run that only plans reads the status for the tag to fetch, and not for the
// pause.
func TestGitOpsRun_APausedTagIsPlanned(t *testing.T) {
	repo := newBoundRepo(t)
	v2 := repo.commit(t, "v2", nil)
	repo.commit(t, "", nil)
	const webhook = "        webhook:\n          secret_key: not-a-secret-of-anybody\n          filter_tags: ['v*']\n"
	c, server := newBindingCluster(t)
	c.has(t, func(st *gitops.BindingStatus) { st.FollowedRef = "refs/tags/v2"; st.Pause("incident") })
	code, stdout, stderr := execute(t, "gitops", "run", "-c", repo.plan(t, "", webhook), "--server", server, "--mode", "plan-only")
	if code != exitOK || stderr != "" || !slices.Equal(c.plans(), []string{v2}) {
		t.Fatalf("code %d, ran %v, want %s\nstdout %s\nstderr %s", code, c.plans(), v2, stdout, stderr)
	}
}

// The flags of the fetch change the options of a binding, and only what they
// name.
func TestRunFlags_FetchFlags(t *testing.T) {
	file := func(text string) string {
		path := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	t.Setenv("TEST_GIT_TOKEN", "of-the-environment")
	binding := func() *gitops.FetchOptions {
		return &gitops.FetchOptions{URL: "https://git.example/o/r.git", Branch: "main", Ref: "r1", Subpath: "stacks/a", APIURL: "https://git.example/api",
			Auth: &gitops.AuthCredentials{Token: "t", SSHPrivateKey: "k", KnownHosts: "h"}, TLS: &gitops.TLSConfig{CACertPEM: "ca"}, VerifyKeys: []string{"v"}}
	}
	for name, tc := range map[string]struct {
		flags runFlags
		want  func(*gitops.FetchOptions)
	}{
		"none":                          {runFlags{}, func(*gitops.FetchOptions) {}},
		"--branch":                      {runFlags{branch: "dev"}, func(o *gitops.FetchOptions) { o.Branch, o.Ref = "dev", "" }},
		"--tag":                         {runFlags{tag: "v1"}, func(o *gitops.FetchOptions) { o.Tag, o.Branch, o.Ref = "v1", "", "" }},
		"--ref":                         {runFlags{ref: "r2"}, func(o *gitops.FetchOptions) { o.Ref, o.Branch = "r2", "" }},
		"--ref with --branch and --tag": {runFlags{ref: "r2", branch: "dev", tag: "v1"}, func(o *gitops.FetchOptions) { o.Ref, o.Branch = "r2", "" }},
		"--tag with --branch":           {runFlags{branch: "dev", tag: "v1"}, func(o *gitops.FetchOptions) { o.Tag, o.Branch, o.Ref = "v1", "", "" }},
		"--ref with --commit":           {runFlags{ref: "r2", commit: "c"}, func(o *gitops.FetchOptions) { o.Ref, o.Branch, o.CommitSHA = "r2", "", "c" }},
		"--commit":                      {runFlags{commit: "c"}, func(o *gitops.FetchOptions) { o.CommitSHA = "c" }},
		"places":                        {runFlags{subpath: "b", apiURL: "https://api"}, func(o *gitops.FetchOptions) { o.Subpath, o.APIURL = "b", "https://api" }},
		"--token":                       {runFlags{token: "x", tokenEnv: "TEST_GIT_TOKEN"}, func(o *gitops.FetchOptions) { o.Auth.Token = "x" }},
		"the env":                       {runFlags{tokenEnv: "TEST_GIT_TOKEN"}, func(o *gitops.FetchOptions) { o.Auth.Token = "of-the-environment" }},
		"a password":                    {runFlags{username: "u", password: "p"}, func(o *gitops.FetchOptions) { o.Auth.Username, o.Auth.Password = "u", "p" }},
		"files": {runFlags{sshKeyFile: file("key"), knownHosts: file("hosts"), caCert: file("")}, func(o *gitops.FetchOptions) {
			o.Auth.SSHPrivateKey, o.Auth.KnownHosts, o.TLS.CACertPEM = "key", "hosts", ""
		}},
		"TLS":               {runFlags{insecure: true}, func(o *gitops.FetchOptions) { o.TLS.InsecureSkipVerify = true }},
		"--verify-key-file": {runFlags{verifyKeys: []string{file("a"), file("b")}}, func(o *gitops.FetchOptions) { o.VerifyKeys = []string{"a", "b"} }},
		"--no-verify":       {runFlags{noVerify: true}, func(o *gitops.FetchOptions) { o.VerifyKeys = nil }},
	} {
		t.Run(name, func(t *testing.T) {
			got, want := binding(), binding()
			change, err := tc.flags.fetchFlags()
			if err != nil {
				t.Fatal(err)
			}
			change(got)
			tc.want(want)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got %+v %+v %+v\nwant %+v %+v %+v", *got, *got.Auth, *got.TLS, *want, *want.Auth, *want.TLS)
			}
		})
	}
	for name, flags := range map[string]runFlags{"a key file": {sshKeyFile: "nowhere"}, "a verify key": {verifyKeys: []string{"nowhere"}}, "a CA": {caCert: "nowhere"}} {
		if _, err := flags.fetchFlags(); err == nil {
			t.Errorf("%s that is not there is no error", name)
		}
	}
}

// A workbook binding of the plan waits as a stack binding does.
func TestGitOpsRun_AHeldWorkbookBinding(t *testing.T) {
	repo := newBoundRepo(t)
	next := repo.commit(t, "", nil)
	plan := filepath.Join(t.TempDir(), "plan.yaml")
	content := "inventory:\n  masters:\n    - host: 10.0.0.1\nrigger:\n  gitops:\n    enabled: true\n    bindings:\n" +
		"      - name: platform\n        workbook: {}\n        forgejo:\n          url: " + repo.url + "\n"
	if err := os.WriteFile(plan, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		set  func(*gitops.BindingStatus)
		code int
		says string
	}{
		"paused":   {func(st *gitops.BindingStatus) { st.Pause("incident") }, exitBlocked, "it is paused: incident"},
		"rejected": {func(st *gitops.BindingStatus) { rejected(st, next, "Rejected") }, exitBlocked, "a deployment of the commit " + next[:12] + " was rejected"},
		// The run starts, and asks for the region, which the servers do not have.
		"an older version was rejected": {func(st *gitops.BindingStatus) { rejected(st, repo.first, "Rejected") }, exitError, "the region of the servers was not read"},
	} {
		t.Run(name, func(t *testing.T) {
			c, server := newBindingCluster(t)
			c.has(t, tc.set)
			code, stdout, stderr := execute(t, "gitops", "run", "-c", plan, "--server", server)
			if code != tc.code || !strings.Contains(stderr, tc.says) || !slices.Equal(c.reads, []string{"/v1/var/gitops/platform/status?namespace=default"}) {
				t.Fatalf("code %d, read %v\nstdout %s\nstderr %s", code, c.reads, stdout, stderr)
			}
		})
	}
}

// A binding whose followed tag the filters no longer let in does not run by
// itself: gitops run says why, and --force runs the tag. A flag that names the
// version, and a run that only plans, are not stopped.
func TestGitOpsRun_ATagThatNoLongerCounts(t *testing.T) {
	repo := newBoundRepo(t)
	v2 := repo.commit(t, "v2", nil)
	head := repo.commit(t, "", nil)
	plan := repo.plan(t, "", "        webhook:\n          secret_key: s\n          filter_tags: ['rel-*']\n")
	const says = "it follows the tag v2, which its webhook filters no longer let in; a push that its webhook filters let in, or gitops sync, ends that"
	for name, tc := range map[string]struct {
		flags []string
		code  int
		ran   []string
		warns string
	}{
		"no flag":          {nil, exitBlocked, nil, "[ERROR] gitops binding platform: blocked: " + says + ", and --force runs the binding anyway\n"},
		"--force":          {[]string{"--force"}, exitOK, []string{v2}, "[WARN] --force runs the binding platform, but " + says + "\n"},
		"--branch":         {[]string{"--branch", "main"}, exitOK, []string{head}, ""},
		"--tag":            {[]string{"--tag", "v2"}, exitOK, []string{v2}, ""},
		"--mode plan-only": {[]string{"--mode", "plan-only"}, exitOK, []string{v2}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			c, server := newBindingCluster(t)
			c.has(t, func(st *gitops.BindingStatus) { st.FollowedRef = "refs/tags/v2" })
			code, stdout, stderr := execute(t, append([]string{"gitops", "run", "-c", plan, "--server", server}, tc.flags...)...)
			if code != tc.code || stderr != tc.warns || !slices.Equal(c.plans(), tc.ran) {
				t.Fatalf("code %d, ran %v\nstdout %s\nstderr %s", code, c.plans(), stdout, stderr)
			}
		})
	}
}

// The error of a followed tag that somebody deleted says so, and what ends it. A run
// at a revision that a person names does not speak of it.
func TestGitOpsRun_AFollowedTagThatIsGone(t *testing.T) {
	repo := newBoundRepo(t)
	plan := repo.plan(t, "", "        webhook:\n          secret_key: s\n          filter_tags: ['v*']\n")
	const gone = "; the tag v9, which a push chose, is gone from the repository: gitops sync goes back to the branch of the plan\n"
	for name, tc := range map[string]struct {
		flags []string
		set   func(*gitops.BindingStatus)
		says  bool
	}{
		"at the run":              {nil, func(*gitops.BindingStatus) {}, true},
		"at the look at the head": {nil, func(st *gitops.BindingStatus) { rejected(st, repo.first, "Rejected") }, true},
		"--tag":                   {[]string{"--tag", "v9"}, func(*gitops.BindingStatus) {}, false},
	} {
		t.Run(name, func(t *testing.T) {
			c, server := newBindingCluster(t)
			c.has(t, func(st *gitops.BindingStatus) { st.FollowedRef = "refs/tags/v9"; tc.set(st) })
			code, stdout, stderr := execute(t, append([]string{"gitops", "run", "-c", plan, "--server", server}, tc.flags...)...)
			if code == exitOK || strings.HasSuffix(stderr, gone) != tc.says {
				t.Fatalf("code %d\nstdout %s\nstderr %s", code, stdout, stderr)
			}
		})
	}
}

// gitops status names the tag or branch that a push chose, and what a binding waits
// for before the daemon has written it into the status.
func TestGitOpsStatus_WhatTheBindingFollows(t *testing.T) {
	repo := newBoundRepo(t)
	plan := repo.plan(t, "", "        webhook:\n          secret_key: s\n          filter_tags: ['v*']\n          filter_branches: ['release-*']\n")
	const waits = "it follows the tag old-1, which its webhook filters no longer let in; a push that its webhook filters let in, or gitops sync, ends that"
	for name, tc := range map[string]struct {
		ref, pollError string
		want           []string
	}{
		"nothing":                        {"", "", nil},
		"a tag":                          {"refs/tags/v2", "", []string{"Follows:  tag v2, which a push chose"}},
		"a branch":                       {"refs/heads/release-1", "", []string{"Follows:  branch release-1, which a push chose"}},
		"a branch that no longer counts": {"refs/heads/old-1", "", nil},
		"a tag that no longer counts":    {"refs/tags/old-1", "", []string{"Follows:  tag old-1, which a push chose", "Waits:    " + waits}},
		"the daemon says it": {"refs/tags/old-1", "nothing runs by itself: " + waits,
			[]string{"Follows:  tag old-1, which a push chose", "Poll:     nothing runs by itself: " + waits}},
	} {
		t.Run(name, func(t *testing.T) {
			c, server := newBindingCluster(t)
			c.has(t, func(st *gitops.BindingStatus) { st.FollowedRef, st.LastPollError = tc.ref, tc.pollError })
			code, stdout, stderr := execute(t, "gitops", "status", "-c", plan, "--server", server)
			var got []string
			for line := range strings.SplitSeq(stdout, "\n") {
				if line = strings.TrimSpace(line); strings.HasPrefix(line, "Follows:") || strings.HasPrefix(line, "Waits:") || strings.HasPrefix(line, "Poll:") {
					got = append(got, line)
				}
			}
			if code != exitOK || !slices.Equal(got, tc.want) {
				t.Fatalf("code %d, got %q, want %q\nstdout %s\nstderr %s", code, got, tc.want, stdout, stderr)
			}
		})
	}
}

// gitops resume starts no run, so it says what runs the binding next: the plan may
// turn the polls off.
func TestGitOpsResume_SaysWhenTheNextRunComes(t *testing.T) {
	repo := newBoundRepo(t)
	const (
		off     = "        policy:\n          poll_interval: 'off'\n"
		webhook = "        webhook:\n          secret_key: s\n"
	)
	refuse := func(reason string) func(*gitops.BindingStatus) {
		return func(st *gitops.BindingStatus) { rejected(st, repo.first, reason) }
	}
	follow := func(ref string) func(*gitops.BindingStatus) {
		return func(st *gitops.BindingStatus) {
			st.FollowedRef = ref
			rejected(st, repo.first, "Rejected")
		}
	}
	filter := webhook + "          filter_tags: ['v*']\n"
	refused := "a deployment of the commit " + repo.first[:12] + " was rejected, so it runs only when there is another one"
	const again = "; gitops sync or gitops run --force runs this one again"
	for name, tc := range map[string]struct {
		policy, want string
		set          func(*gitops.BindingStatus)
	}{
		"polls":                 {policy: webhook, want: "its next poll runs it"},
		"no polls":              {policy: webhook + off, want: "its next push runs it, because its polls are off"},
		"neither poll nor push": {policy: off, want: "nothing runs it by itself, because its polls are off and it has no webhook"},
		"rejected":              {policy: webhook, set: refuse("Rejected"), want: refused + again},
		"rejected, no polls":    {policy: webhook + off, set: refuse("Rejected"), want: refused + again},
		"rejected, neither poll nor push": {policy: off, set: refuse("Rejected"),
			want: "nothing runs it by itself, because its polls are off and it has no webhook" + again},
		"replaced":           {policy: webhook, set: refuse("Superseded"), want: strings.Replace(refused, "rejected", "replaced by a newer version", 1) + again},
		"rejected, of a tag": {policy: filter, set: follow("refs/tags/v2"), want: refused + "; gitops run --force runs this one again"},
		"rejected, then another value": {policy: webhook, set: func(st *gitops.BindingStatus) {
			st.ApprovalSpec = "of-other-values"
			rejected(st, repo.first, "Rejected")
		}, want: "its next poll runs it"},
		"a tag that the filters do not let in": {policy: filter, set: follow("refs/tags/old-1"),
			want: "nothing runs it by itself: it follows the tag old-1, which its webhook filters no longer let in; a push that its webhook filters let in, or gitops sync, ends that"},
	} {
		t.Run(name, func(t *testing.T) {
			c, server := newBindingCluster(t)
			c.has(t, func(st *gitops.BindingStatus) {
				st.Pause("incident")
				if tc.set != nil {
					tc.set(st)
				}
			})
			code, stdout, stderr := execute(t, "gitops", "resume", "platform", "-c", repo.plan(t, "", tc.policy), "--server", server)
			if want := "binding platform resumed: " + tc.want + " (gitops sync runs its branch or ref now)\n"; code != exitOK || stdout != want {
				t.Fatalf("code %d\nstdout %s\nstderr %s\nwant %s", code, stdout, stderr, want)
			}
		})
	}
}

// The workbook of the plan and a binding with the name workbook are paused and resumed each alone.
func TestGitOpsPause_TheWorkbookOfThePlan(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("metadata: {name: x, region: eu}\ninventory: {masters: [{host: 10.0.0.1, hostname: s1}]}\n"+text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	const book = "workbook: {path: book, region: us}\n"
	const binding = "gitops:\n  enabled: true\n  bindings:\n    - {name: workbook, forgejo: {url: \"https://git.example/a.git\"}, policy: {mode: plan-only}}\n"
	both := write("both.yaml", book+binding)
	const ofBook, ofBinding = "gitops/_workbook/status", "gitops/workbook/status"
	c, server := newBindingCluster(t)
	for _, tt := range []struct {
		args, says    string
		book, binding bool // whether it is paused after that
	}{
		{"pause|--workbook|--reason|incident", "the workbook of the plan is paused: an apply leaves it out until gitops resume --workbook\n", true, false},
		{"pause|workbook", "binding workbook paused\n", true, true},
		{"resume|--workbook", "the workbook of the plan is resumed: the next apply runs it\n", false, true},
		{"pause|--workbook", "the workbook of the plan is paused: ", true, true},
		{"resume|workbook", "binding workbook resumed: ", true, false},
	} {
		code, stdout, stderr := execute(t, append([]string{"gitops", "-c", both, "--server", server}, strings.Split(tt.args, "|")...)...)
		if code != exitOK || !strings.HasPrefix(stdout, tt.says) {
			t.Fatalf("%s: %d\n%s%s", tt.args, code, stdout, stderr)
		}
		for name, want := range map[string]bool{ofBook: tt.book, ofBinding: tt.binding} {
			if raw := c.variables[name]; strings.Contains(raw, `\"paused\":true`) != want {
				t.Errorf("%s: %s: %s", tt.args, name, raw)
			}
		}
	}
	if want := "/v1/var/" + ofBook + "?namespace=default&region=us"; !slices.Contains(c.reads, want) {
		t.Errorf("read %q, want %s", c.reads, want)
	}

	reads := len(c.reads)
	noBinding, noBook := write("book.yaml", book), write("binding.yaml", binding)
	for _, tt := range []struct {
		args string
		code int
		says string
	}{
		{"-c|" + both, exitUsage, "give the name of a binding, or --workbook"},
		{"-c|" + both + "|workbook|--workbook", exitUsage, "give no binding and no --object with it"},
		{"-c|" + both + "|--workbook|--object|ops/a", exitUsage, "give no binding and no --object with it"},
		{"-c|" + both + "|a|b", exitUsage, "accepts 1 arg"},
		{"-c|" + noBook + "|--workbook", exitError, "has no workbook: --workbook is for a plan with a workbook block"},
		{"-c|" + noBinding + "|workbook", exitError, "For the workbook of the plan, use --workbook in place of the name"},
		{"-c|" + noBinding + "|other", exitError, `binding "other" is not in ` + noBinding + "\n"},
	} {
		for _, command := range []string{"pause", "resume"} {
			code, _, stderr := execute(t, append([]string{"gitops", command, "--server", server}, strings.Split(tt.args, "|")...)...)
			if code != tt.code || !strings.Contains(stderr, tt.says) {
				t.Errorf("%s %s: %d, %s", command, tt.args, code, stderr)
			}
		}
	}
	if len(c.reads) != reads {
		t.Errorf("a wrong call asks the cluster: %q", c.reads[reads:])
	}
}

// readyAnswer is a release whose Ready condition has the status and the reason.
func readyAnswer(status, reason string) string {
	return `{"Namespace":"production","Name":"cache","Status":{"phase":"deployed","conditions":[{"type":"Ready","status":"` + status + `","reason":"` + reason + `"}]}}`
}

// A person rejected the last version, and no daemon has looked since: gitops run asks
// the servers. When they do not say it, the run warns and goes on. The status is not
// written.
func TestGitOpsRun_ARejectionThatTheStatusDoesNotHave(t *testing.T) {
	repo := newBoundRepo(t)
	const warns = "[WARN] GitOps binding platform: the deployments that wait for approval were not looked at: "
	for name, tc := range map[string]struct {
		release, stderr string
		commit          string
		runs            bool
		flags           []string
	}{
		"rejected":             {release: readyAnswer("False", "Rejected"), stderr: "was rejected; a new commit runs", commit: repo.first},
		"rejected, --force":    {release: readyAnswer("False", "Rejected"), stderr: "[WARN] --force runs the binding platform", commit: repo.first, runs: true, flags: []string{"--force"}},
		"rejected, a new one":  {release: readyAnswer("False", "Rejected"), commit: "b2b2b2", runs: true},
		"replaced":             {release: readyAnswer("False", "Superseded"), commit: repo.first, runs: true},
		"it waits":             {release: readyAnswer("Unknown", "AwaitingApproval"), commit: repo.first, runs: true},
		"approved":             {release: readyAnswer("True", "Deployed"), commit: repo.first, runs: true},
		"the servers say none": {stderr: warns, commit: repo.first, runs: true},
	} {
		t.Run(name, func(t *testing.T) {
			c, server := newBindingCluster(t)
			c.release = tc.release
			c.has(t, func(st *gitops.BindingStatus) {
				st.Phase, st.ApprovalCommit = gitops.PhaseAwaitingApproval, tc.commit
				st.AwaitingApproval = []gitops.GatedRelease{{Stack: "demo", Namespace: "production", Release: "cache"}}
			})
			before := maps.Clone(c.variables)
			code, stdout, stderr := execute(t, append([]string{"gitops", "run", "-c", repo.plan(t, "", ""), "--server", server}, tc.flags...)...)
			if (code == exitOK) != tc.runs || (len(c.plans()) == 1) != tc.runs || !strings.Contains(stderr, tc.stderr) || (tc.stderr == "") != (stderr == "") {
				t.Fatalf("code %d, ran %v\nstdout %s\nstderr %s", code, c.plans(), stdout, stderr)
			}
			if !maps.Equal(before, c.variables) {
				t.Fatalf("the status changed: %v", c.variables)
			}
		})
	}
}
