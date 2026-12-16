// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

func tarball(t *testing.T, commit string, files map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	if commit != "" {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, Name: "pax_global_header",
			PAXRecords: map[string]string{"comment": commit}, Format: tar.FormatPAX}); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	return b.Bytes()
}

func TestFetch_CommitOfAnEventIsRequestedAndReported(t *testing.T) {
	var path string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_, _ = w.Write(tarball(t, "", map[string]string{"r/stack.hcl": stackHCL}))
	}))
	defer s.Close()
	res, err := FetchStackInMemory(context.Background(), &FetchOptions{Provider: "forgejo", URL: s.URL + "/o/r.git", Branch: "main", CommitSHA: sha})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(path, sha) || res.CommitSHA != sha {
		t.Fatalf("path %s commit %s", path, res.CommitSHA)
	}
	// The commit is what is fetched, the branch what it is recorded under.
	if res.Ref != "main" || string(res.Files["stack.hcl"]) != stackHCL {
		t.Fatalf("ref %q files %v", res.Ref, res.Files)
	}

	// A commit alone is of no branch that could be named.
	res, err = FetchStackInMemory(context.Background(), &FetchOptions{Provider: "forgejo", URL: s.URL + "/o/r.git", CommitSHA: sha})
	if err != nil {
		t.Fatal(err)
	}
	if res.Ref != "" || res.CommitSHA != sha {
		t.Fatalf("ref %q commit %s", res.Ref, res.CommitSHA)
	}
}

// The directory of a stack has its stack.hcl at its root.
func TestFetch_NeedsAStack(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(tarball(t, sha, map[string]string{"r/metadata.hcl": "pack {}", "r/stacks/a/stack.hcl": stackHCL, "r/stacks/a/values/prod.vars.hcl": "x = 1"}))
	}))
	defer s.Close()
	opts := &FetchOptions{Provider: "forgejo", URL: s.URL + "/o/r.git", Branch: "main"}
	if _, err := FetchStackInMemory(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "no stack.hcl") {
		t.Fatalf("got %v", err)
	}
	opts.Subpath = "stacks/a"
	res, err := FetchStackInMemory(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) != 2 || string(res.Files["stack.hcl"]) != stackHCL || string(res.Files["values/prod.vars.hcl"]) != "x = 1" {
		t.Fatalf("files %v", res.Files)
	}
}

func TestFetch_CommitOfTheArchive(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(tarball(t, sha, map[string]string{"r/stack.hcl": stackHCL}))
	}))
	defer s.Close()
	res, err := FetchStackInMemory(context.Background(), &FetchOptions{Provider: "forgejo", URL: s.URL + "/o/r.git", Branch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if res.CommitSHA != sha {
		t.Fatalf("commit %q", res.CommitSHA)
	}
}

func TestFetch_RedirectDropsCredentials(t *testing.T) {
	var got string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("PRIVATE-TOKEN") + r.Header.Get("Authorization")
		_, _ = w.Write(tarball(t, "", map[string]string{"r/stack.hcl": stackHCL}))
	}))
	defer other.Close()
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "SECRET" {
			t.Error("the first request needs the token")
		}
		http.Redirect(w, r, strings.Replace(other.URL, "127.0.0.1", "localhost", 1)+"/s3", http.StatusFound)
	}))
	defer gl.Close()
	if _, err := FetchStackInMemory(context.Background(), &FetchOptions{Provider: "gitlab", URL: gl.URL + "/g/p.git", Auth: &AuthCredentials{Token: "SECRET"}}); err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("credentials reached the other host: %q", got)
	}
}

func TestArchiveURL_TokenStaysOnTheHostOfTheRepository(t *testing.T) {
	u, _, _ := buildArchiveURLAndHeaders("github", &FetchOptions{URL: "https://ghe.corp.example/o/r.git"}, "main")
	if !strings.HasPrefix(u, "https://ghe.corp.example/api/v3/repos/o/r/") {
		t.Fatalf("got %s", u)
	}
	u, _, _ = buildArchiveURLAndHeaders("github", &FetchOptions{URL: "https://github.com/o/r.git"}, "main")
	if !strings.HasPrefix(u, "https://api.github.com/repos/o/r/") {
		t.Fatalf("got %s", u)
	}
	u, _, _ = buildArchiveURLAndHeaders("github", &FetchOptions{URL: "https://ghe.corp.example/o/r.git", APIURL: "https://api.corp.example/"}, "main")
	if !strings.HasPrefix(u, "https://api.corp.example/repos/o/r/") {
		t.Fatalf("got %s", u)
	}
	u, _, _ = buildArchiveURLAndHeaders("gitlab", &FetchOptions{URL: "https://git.example/x.git", ProjectPath: "finance/services/billing"}, "main")
	if !strings.Contains(u, "/projects/finance%2Fservices%2Fbilling/") {
		t.Fatalf("got %s", u)
	}
}

func TestDetectProvider_LooksAtTheHostOnly(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/o/r.git":                        "github",
		"git@github.com:o/r.git":                            "github",
		"https://git.corp.example/mirrors/github.com-t.git": "forgejo",
		"https://gitlab.corp.example/g/p.git":               "gitlab",
		"https://gitea.corp.example/o/r.git":                "gitea",
		"https://github.com.evil.example/o/r.git":           "forgejo",
	} {
		if got := detectProvider(in); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}

func TestSubpath(t *testing.T) {
	for in, want := range map[string]string{"": "", ".": "", "/": "", "/stacks/a/": "stacks/a", "stacks/./a": "stacks/a"} {
		got, err := cleanSubpath(in)
		if err != nil || got != want {
			t.Errorf("%q: got %q %v", in, got, err)
		}
	}
	for _, in := range []string{"..", "../x", "a/../../x"} {
		if _, err := cleanSubpath(in); err == nil {
			t.Errorf("%q must be refused", in)
		}
	}
}

func TestExtract_Limits(t *testing.T) {
	var space stackSpace
	if err := space.add(maxStackBytes + 1); err == nil {
		t.Fatal("too many bytes")
	}
	space = stackSpace{files: maxStackFiles}
	if err := space.add(1); err == nil {
		t.Fatal("too many files")
	}
	big := tarball(t, "", map[string]string{"r/big": strings.Repeat("x", maxStackBytes+1)})
	if _, _, _, err := extractTarGzStream(bytes.NewReader(big), fetchFilter{}); err == nil {
		t.Fatal("an oversized stack directory must be refused")
	}
	// Files outside the subpath take no memory and count for nothing.
	files, _, _, err := extractTarGzStream(bytes.NewReader(big), fetchFilter{subpath: "stacks"})
	if err != nil || len(files) != 0 {
		t.Fatalf("got %v %v", files, err)
	}
}

func TestRedact_URLCredentials(t *testing.T) {
	got := redact("Fetching https://oauth2:ghp_SECRET@github.com/o/r.git (main)")
	if strings.Contains(got, "ghp_SECRET") || !strings.Contains(got, "github.com/o/r.git") {
		t.Fatalf("got %s", got)
	}
}

// localRepo is a repository with a branch, a tag and an older commit.
func localRepo(t *testing.T) (dir, first, second string) {
	t.Helper()
	dir = t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	w, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	commit := func(version string) string {
		if err := os.MkdirAll(filepath.Join(dir, "stacks", "a"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "stacks", "a", "stack.hcl"), []byte(stackAt(version)), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Add("stacks/a/stack.hcl"); err != nil {
			t.Fatal(err)
		}
		h, err := w.Commit("v"+version, &git.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()}})
		if err != nil {
			t.Fatal(err)
		}
		return h.String()
	}
	first = commit("1.0.0")
	if _, err := repo.CreateTag("v1", plumbing.NewHash(first), nil); err != nil {
		t.Fatal(err)
	}
	second = commit("2.0.0")
	head, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	if head.Hash().String() != second {
		t.Fatal("head")
	}
	return dir, first, second
}

// stackAt is the stack.hcl of a commit of a test repository: the version
// of its module tells the commits apart.
func stackAt(version string) string {
	return strings.ReplaceAll(stackHCL, "0.1.0", version)
}

func TestFetch_GoGitFallback(t *testing.T) {
	dir, first, second := localRepo(t)
	url := "file://" + filepath.ToSlash(dir)
	branch := branchOf(t, dir)
	for name, tc := range map[string]struct {
		opts    FetchOptions
		version string
		commit  string
		ref     string
	}{
		"branch":         {FetchOptions{Branch: branch}, "2.0.0", second, branch},
		"tag":            {FetchOptions{Tag: "v1"}, "1.0.0", first, "v1"},
		"commit":         {FetchOptions{Branch: branch, CommitSHA: first}, "1.0.0", first, branch},
		"only a commit":  {FetchOptions{CommitSHA: first}, "1.0.0", first, ""},
		"ref":            {FetchOptions{Ref: "v1"}, "1.0.0", first, "v1"},
		"a zero commit":  {FetchOptions{Branch: branch, CommitSHA: "0000000000000000000000000000000000000000"}, "2.0.0", second, branch},
		"commit and tag": {FetchOptions{Tag: "v1", CommitSHA: first}, "1.0.0", first, "v1"},
	} {
		t.Run(name, func(t *testing.T) {
			opts := tc.opts
			opts.URL, opts.Subpath = url, "stacks/a"
			res, err := FetchStackInMemory(context.Background(), &opts)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(res.Files["stack.hcl"]); got != stackAt(tc.version) || res.CommitSHA != tc.commit {
				t.Fatalf("stack %q commit %s", got, res.CommitSHA)
			}
			// The ref is what the origin of the stack names: the branch,
			// the tag or the revision, never a guess.
			if res.Ref != tc.ref {
				t.Fatalf("ref %q, want %q", res.Ref, tc.ref)
			}
		})
	}
}

// A ref is a tag or a branch before it is a commit, and a commit only when
// it is a whole one: a tag named like the start of another commit's hash
// fetches the tagged commit, in the clone as in the poll (review G2).
func TestFetch_RefNamesATagOrBranchBeforeAHash(t *testing.T) {
	dir, first, second := localRepo(t)
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	prefix := second[:7]
	if _, err := repo.CreateTag(prefix, plumbing.NewHash(first), nil); err != nil {
		t.Fatal(err)
	}
	url := "file://" + filepath.ToSlash(dir)

	for name, tc := range map[string]struct {
		ref    string
		commit string
	}{
		"a tag named like a hash": {prefix, first},
		"a full tag name":         {"refs/tags/" + prefix, first},
		"a branch":                {branchOf(t, dir), second},
		"a full branch name":      {"refs/heads/" + branchOf(t, dir), second},
		"a whole commit":          {first, first},
		"an abbreviated commit":   {first[:7], ""},
		"a tag that is not there": {"v9", ""},
	} {
		t.Run(name, func(t *testing.T) {
			opts := &FetchOptions{URL: url, Subpath: "stacks/a", Ref: tc.ref}
			res, err := fetchWithGoGit(context.Background(), opts, fetchFilter{subpath: "stacks/a"})
			head, herr := HeadCommit(context.Background(), opts)
			if tc.commit == "" {
				if err == nil || herr == nil {
					t.Fatalf("clone %v, poll %v: the ref must not resolve", err, herr)
				}
				return
			}
			if err != nil || herr != nil {
				t.Fatalf("clone %v, poll %v", err, herr)
			}
			if res.commit != tc.commit || head != tc.commit {
				t.Fatalf("clone %s, poll %s, want %s", res.commit, head, tc.commit)
			}
		})
	}
}

// A binding that names no branch, ref or tag follows main on every path:
// the clone, the poll and the webhook filter (the archive asks for main
// too), also when the repository's default branch is another; without a
// main the error says to set branch (review G4).
func TestFetch_NothingNamedFollowsMain(t *testing.T) {
	dir, first, _ := localRepo(t)
	if branchOf(t, dir) == "main" {
		t.Fatal("the default branch of the test repository must not be main")
	}
	url := "file://" + filepath.ToSlash(dir)

	opts := &FetchOptions{URL: url, Subpath: "stacks/a"}
	if _, err := FetchStackInMemory(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "set branch") {
		t.Fatalf("clone without main: %v", err)
	}
	if _, err := HeadCommit(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "set branch") {
		t.Fatalf("poll without main: %v", err)
	}

	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference("refs/heads/main", plumbing.NewHash(first))); err != nil {
		t.Fatal(err)
	}
	res, err := FetchStackInMemory(context.Background(), opts)
	if err != nil || res.CommitSHA != first || res.Ref != "main" {
		t.Fatalf("clone: %+v %v", res, err)
	}
	if head, err := HeadCommit(context.Background(), opts); err != nil || head != first {
		t.Fatalf("poll: %s %v", head, err)
	}
	other, _ := ParseWebhookPayload("forgejo", "push", []byte(`{"ref":"refs/heads/`+branchOf(t, dir)+`","after":"a"}`))
	main, _ := ParseWebhookPayload("forgejo", "push", []byte(`{"ref":"refs/heads/main","after":"a"}`))
	if MatchEvent(other, nil, nil, nil, "") || !MatchEvent(main, nil, nil, nil, "") {
		t.Fatal("the webhook filter follows main")
	}
}

func branchOf(t *testing.T, dir string) string {
	t.Helper()
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	head, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	return head.Name().Short()
}

func TestFetch_ArchiveErrorIsKept(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer s.Close()
	_, err := FetchStackInMemory(context.Background(), &FetchOptions{Provider: "forgejo", URL: s.URL + "/o/r.git"})
	if err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("got %v", err)
	}
}

func hmacHex(payload []byte, secret string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(payload)
	return hex.EncodeToString(m.Sum(nil))
}

// daemonFixture is a daemon with a Git server and a fake cluster.
type daemonFixture struct {
	daemon  *Daemon
	url     string
	norca   *fakeNorca
	fetches *int32
	auth    *atomic.Value
	path    *atomic.Value
}

func newDaemonFixture(t *testing.T, cfg DaemonConfig, bindings ...config.GitOpsBinding) *daemonFixture {
	t.Helper()
	var fetches int32
	auth, path := &atomic.Value{}, &atomic.Value{}
	gitSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&fetches, 1)
		auth.Store(r.Header.Get("Authorization"))
		path.Store(r.URL.Path)
		_, _ = w.Write(tarball(t, "", map[string]string{"r/stack.hcl": stackHCL}))
	}))
	t.Cleanup(gitSrv.Close)

	// The bindings only plan: an archive has no signature, and a binding
	// that applies needs one (verify_test.go has those).
	if len(bindings) == 0 {
		bindings = []config.GitOpsBinding{{Name: "b", Namespace: "production", Policy: planOnly(),
			Forgejo: &config.RepoConfig{URL: gitSrv.URL + "/o/r.git", Branch: "main", AuthSecret: "git-token"},
			Webhook: &config.WebhookConfig{SecretKey: "secret", Events: []string{"push"}}}}
	} else {
		for i := range bindings {
			if bindings[i].Forgejo != nil {
				bindings[i].Forgejo.URL = gitSrv.URL + bindings[i].Forgejo.URL
			}
		}
	}
	f := &fakeNorca{}
	cfg.Bindings, cfg.Client = bindings, f
	if cfg.Debounce == 0 {
		cfg.Debounce = 30 * time.Millisecond
	}
	d := NewDaemon(cfg)
	t.Cleanup(d.reconciler.Close)
	// The head of every branch and tag of the Git server is sha: a push
	// runs the head, not the commit of its payload.
	d.reconciler.head = func(context.Context, *FetchOptions) (string, error) { return sha, nil }
	srv := httptest.NewServer(d.server.Handler)
	t.Cleanup(srv.Close)
	return &daemonFixture{daemon: d, url: srv.URL, norca: f, fetches: &fetches, auth: auth, path: path}
}

func planOnly() *config.GitOpsPolicy {
	return &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly}
}

func (f *daemonFixture) post(t *testing.T, query, event, secret, payload string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, f.url+"/v1/gitops/webhook"+query, strings.NewReader(payload))
	req.Header.Set("X-Forgejo-Event", event)
	req.Header.Set("X-Forgejo-Signature", hmacHex([]byte(payload), secret))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// matched posts a signed event and returns how many bindings it matched.
func (f *daemonFixture) matched(t *testing.T, event, secret, payload string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, f.url+"/v1/gitops/webhook", strings.NewReader(payload))
	req.Header.Set("X-Forgejo-Event", event)
	req.Header.Set("X-Forgejo-Signature", hmacHex([]byte(payload), secret))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var answer struct {
		Matched int `json:"matched_bindings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		t.Fatalf("status %d: %v", resp.StatusCode, err)
	}
	return answer.Matched
}

// A binding pinned by ref follows no branch: a push runs it only when it
// moves the ref itself (review G3).
func TestDaemon_APinnedBindingIgnoresBranchPushes(t *testing.T) {
	hook := &config.WebhookConfig{SecretKey: "secret", Events: []string{"push"}, FilterTags: []string{"v*"}}
	f := newDaemonFixture(t, DaemonConfig{},
		config.GitOpsBinding{Name: "tag", Namespace: "a", Policy: planOnly(), Forgejo: &config.RepoConfig{URL: "/o/r.git", Ref: "v1.4.0"}, Webhook: hook},
		config.GitOpsBinding{Name: "branch", Namespace: "b", Policy: planOnly(), Forgejo: &config.RepoConfig{URL: "/o/r.git", Ref: "release"}, Webhook: hook})
	for name, tc := range map[string]struct {
		ref  string
		want int
	}{
		"a push to main":                 {"refs/heads/main", 0},
		"a push to the branch of a ref":  {"refs/heads/release", 1},
		"another tag":                    {"refs/tags/v1.5.0", 0},
		"the tag the ref names is moved": {"refs/tags/v1.4.0", 1},
	} {
		t.Run(name, func(t *testing.T) {
			payload := `{"ref":"` + tc.ref + `","after":"` + sha + `","repository":{"clone_url":"https://git.example/o/r.git"}}`
			if got := f.matched(t, "push", "secret", payload); got != tc.want {
				t.Fatalf("matched %d bindings, want %d", got, tc.want)
			}
		})
	}
}

// A binding pinned to a tag runs on a push of that tag without filter_tags:
// the ref names the tag, only the kind of event counts (review of
// fix/review-2026-12-01, B6).
func TestDaemon_ABindingPinnedToATagRunsWithoutFilterTags(t *testing.T) {
	hook := &config.WebhookConfig{SecretKey: "secret", Events: []string{"push"}}
	f := newDaemonFixture(t, DaemonConfig{},
		config.GitOpsBinding{Name: "tag", Namespace: "a", Policy: planOnly(), Forgejo: &config.RepoConfig{URL: "/o/r.git", Ref: "refs/tags/v1.4.0"}, Webhook: hook})
	for name, tc := range map[string]struct {
		ref  string
		want int
	}{
		"the tag the ref names": {"refs/tags/v1.4.0", 1},
		"another tag":           {"refs/tags/v1.5.0", 0},
		"a push to main":        {"refs/heads/main", 0},
	} {
		t.Run(name, func(t *testing.T) {
			payload := `{"ref":"` + tc.ref + `","after":"` + sha + `","repository":{"clone_url":"https://git.example/o/r.git"}}`
			if got := f.matched(t, "push", "secret", payload); got != tc.want {
				t.Fatalf("matched %d bindings, want %d", got, tc.want)
			}
		})
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out")
}

// push is the payload of a push to main of the repository o/r.
func push(sha string) string {
	return `{"ref":"refs/heads/main","after":"` + sha + `","repository":{"clone_url":"https://git.example/o/r.git"}}`
}

func TestDaemon_DebounceRunsTheLatestPushOnce(t *testing.T) {
	f := newDaemonFixture(t, DaemonConfig{Debounce: 100 * time.Millisecond})
	for _, c := range []string{"a", "b", sha} {
		if status := f.post(t, "", "push", "secret", push(c)); status != 200 {
			t.Fatalf("status %d", status)
		}
	}
	waitFor(t, func() bool { return f.norca.count(planCall) == 1 })
	time.Sleep(200 * time.Millisecond)
	if n := atomic.LoadInt32(f.fetches); n != 1 || f.norca.count(planCall) != 1 {
		t.Fatalf("fetches %d, plans %d", n, f.norca.count(planCall))
	}

	// The binding reached the servers and the provider with its credentials
	// and its commit.
	if got := f.auth.Load(); got != "token git-token" {
		t.Fatalf("git auth %v", got)
	}
	if p := f.path.Load().(string); !strings.Contains(p, sha) {
		t.Fatalf("path %s", p)
	}
	// A push runs the plan-only binding unattended, and its archive has no
	// signature: the servers are asked first how they evaluate stacks.
	if calls := f.norca.called(); len(calls) != 3 || calls[0] != infoCall+"?namespace=production" || calls[1] != checkCall || calls[2] != planCall+"?namespace=production" {
		t.Fatalf("calls %v", calls)
	}
	// The servers are told where the stack came from: the address without
	// the credentials of the binding, the branch and the pushed commit.
	origin := f.norca.asked()[0].Origin
	if origin["commit"] != sha || origin["ref"] != "main" || !strings.HasSuffix(origin["repository"], "/o/r.git") || origin["signer"] != "" {
		t.Fatalf("origin %v", origin)
	}
	if strings.Contains(origin["repository"], "git-token") {
		t.Fatalf("origin %v", origin)
	}
	// A binding that only plans starts no operation.
	if n := f.norca.count(applyCall); n != 0 {
		t.Fatalf("%d applies", n)
	}
}

// The log of the daemon names the stack and the commit of a run, and its
// status says what the binding does.
func TestDaemon_LogAndStatusOfARun(t *testing.T) {
	logger := NewRingLogger(50)
	f := newDaemonFixture(t, DaemonConfig{Logger: logger, APIToken: "api"})
	if status := f.post(t, "", "push", "secret", push(sha)); status != 200 {
		t.Fatalf("status %d", status)
	}
	waitFor(t, func() bool {
		all := logger.All()
		return len(all) > 0 && all[len(all)-1].Phase == "SUCCESS"
	})

	var phases []string
	for _, e := range logger.All() {
		phases = append(phases, e.Phase)
		if e.BindingName != "b" || e.CommitSHA != sha {
			t.Errorf("entry %+v", e)
		}
		if (e.Phase == "PLAN" || e.Phase == "SUCCESS") && e.Stack != "demo" {
			t.Errorf("entry %+v", e)
		}
	}
	got := strings.Join(phases, " ")
	if !strings.HasPrefix(got, "TRIGGER FETCH PLAN") || !strings.HasSuffix(got, "PLAN SUCCESS") {
		t.Fatalf("phases %s", got)
	}
	last := logger.All()[len(logger.All())-1]
	if !strings.Contains(last.Details, "stack demo at commit 7f8b91a24d8c planned, nothing applied") {
		t.Fatalf("details %s", last.Details)
	}

	req, _ := http.NewRequest(http.MethodGet, f.url+"/v1/gitops/status", nil)
	req.Header.Set("Authorization", "Bearer api")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var status []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	if len(status) != 1 {
		t.Fatalf("status %v", status)
	}
	st := status[0]
	if st["name"] != "b" || st["namespace"] != "production" || st["mode"] != "plan-only" || st["prune"] != false ||
		st["status"] != "SUCCESS" || st["last_commit"] != sha || st["last_stack"] != "demo" {
		t.Fatalf("status %v", st)
	}
	if _, has := st["release_name"]; has {
		t.Fatalf("status %v", st)
	}
}

func TestDaemon_APushDuringARunRunsAfterIt(t *testing.T) {
	f := newDaemonFixture(t, DaemonConfig{})
	r := NewReconciler(nil, f.norca, 10*time.Millisecond)
	defer r.Close()
	d := &debouncer{running: true, pending: &WebhookEvent{}}
	r.debouncers["x"] = d
	r.fire("x", d)
	if !d.running || d.pending == nil {
		t.Fatal("the running reconciliation must keep the event")
	}
}

func TestDaemon_ForgedAndForeignRequests(t *testing.T) {
	f := newDaemonFixture(t, DaemonConfig{})
	if status := f.post(t, "", "push", "wrong", push(sha)); status != 401 {
		t.Fatalf("status %d", status)
	}
	// An unknown binding answers as a wrong signature does: names can't be
	// probed without the secret (review G6.11).
	if status := f.post(t, "?binding=other", "push", "secret", push(sha)); status != 401 {
		t.Fatalf("status %d", status)
	}
	// Another repository under the same webhook secret.
	foreign := `{"ref":"refs/heads/main","after":"` + sha + `","repository":{"clone_url":"https://git.example/other/repo.git"}}`
	if status := f.post(t, "", "push", "secret", foreign); status != 200 {
		t.Fatalf("status %d", status)
	}
	for _, event := range []string{"ping", "pull_request"} {
		f.post(t, "", event, "secret", `{"zen":"x"}`)
	}
	f.post(t, "", "push", "secret", `{"ref":"refs/heads/main","after":"0000000000000000000000000000000000000000"}`)
	time.Sleep(150 * time.Millisecond)
	if n := atomic.LoadInt32(f.fetches); n != 0 {
		t.Fatalf("%d fetches", n)
	}
}

// An event that names no repository runs no binding: with one secret for
// several bindings (a group webhook) it would run each against its own
// repository (review G5.2).
func TestDaemon_AnEventWithoutARepositoryRunsNothing(t *testing.T) {
	logger := NewRingLogger(10)
	f := newDaemonFixture(t, DaemonConfig{Logger: logger},
		config.GitOpsBinding{Name: "one", Namespace: "one", Policy: planOnly(), Forgejo: &config.RepoConfig{URL: "/o/r.git", Branch: "main"},
			Webhook: &config.WebhookConfig{SecretKey: "group"}},
		config.GitOpsBinding{Name: "two", Namespace: "two", Policy: planOnly(), Forgejo: &config.RepoConfig{URL: "/o/other.git", Branch: "main"},
			Webhook: &config.WebhookConfig{SecretKey: "group"}})
	if got := f.matched(t, "push", "group", `{"ref":"refs/heads/main","after":"`+sha+`"}`); got != 0 {
		t.Fatalf("matched %d bindings", got)
	}
	all := logger.All()
	if len(all) != 1 || !strings.Contains(all[0].Details, "names no repository") {
		t.Fatalf("log %+v", all)
	}
}

// Requests without a valid signature do not flood the log of the daemon:
// a run's FAILED entry stays, and the refused requests are logged at most
// once a minute with their count (review G6.3).
func TestDaemon_RefusedRequestsDoNotFloodTheLog(t *testing.T) {
	logger := NewRingLogger(200)
	f := newDaemonFixture(t, DaemonConfig{Logger: logger})
	logger.Log(LogEntry{BindingName: "b", Trigger: "webhook", Phase: "FAILED", Details: "the run failed"})
	for range 300 {
		if status := f.post(t, "", "push", "wrong", push(sha)); status != http.StatusUnauthorized {
			t.Fatalf("status %d", status)
		}
	}
	if got := logger.Tail(1, "b"); len(got) != 1 || got[0].Details != "the run failed" {
		t.Fatalf("the run's entry is lost: %+v", got)
	}
	refused := 0
	for _, e := range logger.All() {
		if strings.Contains(e.Details, "Webhook verification failed") {
			refused++
		}
	}
	if refused != 1 {
		t.Fatalf("%d entries of refused requests", refused)
	}
}

func TestDaemon_SameRepositoryWithAnotherHostDeploys(t *testing.T) {
	f := newDaemonFixture(t, DaemonConfig{})
	own := `{"ref":"refs/heads/main","after":"` + sha + `","repository":{"clone_url":"https://public.example/O/R.git"}}`
	f.post(t, "", "push", "secret", own)
	waitFor(t, func() bool { return f.norca.count(planCall) == 1 })
}

func TestDaemon_ASharedURLFindsTheBindingOfTheSecret(t *testing.T) {
	f := newDaemonFixture(t, DaemonConfig{},
		config.GitOpsBinding{Name: "one", Namespace: "one", Policy: planOnly(), Forgejo: &config.RepoConfig{URL: "/o/r.git", Branch: "main"},
			Webhook: &config.WebhookConfig{SecretKey: "s1"}},
		config.GitOpsBinding{Name: "two", Namespace: "two", Policy: planOnly(), Forgejo: &config.RepoConfig{URL: "/o/r.git", Branch: "main"},
			Webhook: &config.WebhookConfig{SecretKey: "s2"}})
	if status := f.post(t, "", "push", "s2", push(sha)); status != 200 {
		t.Fatalf("status %d", status)
	}
	waitFor(t, func() bool { return f.norca.count(planCall+"?namespace=two") == 1 })
	if f.norca.count(planCall+"?namespace=one") != 0 {
		t.Fatal("the other binding must not run")
	}
}

func TestDaemon_ProviderOfTheSignatureMustFitTheBinding(t *testing.T) {
	f := newDaemonFixture(t, DaemonConfig{})
	payload := push(sha)
	req, _ := http.NewRequest(http.MethodPost, f.url+"/webhook", strings.NewReader(payload))
	req.Header.Set("X-Gitlab-Token", "secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

// Forgejo signs with its own header and Gitea's: a gitea binding served by
// a Forgejo server takes its webhooks (review G5.5).
func TestDaemon_AGiteaBindingTakesAForgejoServersWebhook(t *testing.T) {
	f := newDaemonFixture(t, DaemonConfig{},
		config.GitOpsBinding{Name: "b", Namespace: "production", Provider: "gitea", Policy: planOnly(),
			Forgejo: &config.RepoConfig{URL: "/o/r.git", Branch: "main"}, Webhook: &config.WebhookConfig{SecretKey: "secret"}})
	payload := push(sha)
	req, _ := http.NewRequest(http.MethodPost, f.url+"/v1/gitops/webhook", strings.NewReader(payload))
	req.Header.Set("X-Forgejo-Event", "push")
	req.Header.Set("X-Gitea-Event", "push")
	req.Header.Set("X-Forgejo-Signature", hmacHex([]byte(payload), "secret"))
	req.Header.Set("X-Gitea-Signature", hmacHex([]byte(payload), "secret"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	waitFor(t, func() bool { return f.norca.count(planCall) == 1 })
}

func TestDaemon_LogsAndStatusNeedTheToken(t *testing.T) {
	f := newDaemonFixture(t, DaemonConfig{APIToken: "api"})
	get := func(path, token string) int {
		req, _ := http.NewRequest(http.MethodGet, f.url+path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, path := range []string{"/v1/gitops/logs", "/v1/gitops/status"} {
		if s := get(path, ""); s != 401 {
			t.Fatalf("%s without token: %d", path, s)
		}
		if s := get(path, "wrong"); s != 401 {
			t.Fatalf("%s wrong token: %d", path, s)
		}
		if s := get(path, "api"); s != 200 {
			t.Fatalf("%s: %d", path, s)
		}
	}
}

func TestDaemon_LogsWithoutATokenAreLoopbackOnly(t *testing.T) {
	d := NewDaemon(DaemonConfig{Client: &fakeNorca{}})
	defer d.reconciler.Close()
	called := false
	h := d.protected(func(http.ResponseWriter, *http.Request) { called = true })
	req := httptest.NewRequest(http.MethodGet, "/v1/gitops/logs", nil)
	req.RemoteAddr = "10.0.0.5:1234"
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != 403 || called {
		t.Fatalf("code %d", rec.Code)
	}
	req.RemoteAddr = "127.0.0.1:1234"
	req.Host = "127.0.0.1:9095"
	h(httptest.NewRecorder(), req)
	if !called {
		t.Fatal("loopback must pass")
	}
}

// Without a token a loopback peer is not enough: a web page in a browser on
// the machine (a cross-site POST, DNS rebinding) is refused; the CLI's
// requests pass.
func TestDaemon_NoTokenRefusesWebPages(t *testing.T) {
	d := NewDaemon(DaemonConfig{Client: &fakeNorca{}})
	defer d.reconciler.Close()
	for _, tc := range []struct {
		name   string
		host   string
		header [2]string
		pass   bool
	}{
		{"the CLI", "127.0.0.1:9096", [2]string{}, true},
		{"localhost", "localhost:9096", [2]string{}, true},
		{"IPv6", "[::1]:9096", [2]string{}, true},
		{"a cross-site POST", "127.0.0.1:9096", [2]string{"Origin", "https://evil.example"}, false},
		{"a page of localhost", "127.0.0.1:9096", [2]string{"Origin", "http://localhost:3000"}, false},
		{"fetch metadata", "127.0.0.1:9096", [2]string{"Sec-Fetch-Site", "cross-site"}, false},
		{"DNS rebinding", "evil.example:9096", [2]string{}, false},
	} {
		called := false
		h := d.protected(func(http.ResponseWriter, *http.Request) { called = true })
		req := httptest.NewRequest(http.MethodPost, "/v1/workbook/pause?reason=x", nil)
		req.RemoteAddr, req.Host = "127.0.0.1:5555", tc.host
		if tc.header[0] != "" {
			req.Header.Set(tc.header[0], tc.header[1])
		}
		rec := httptest.NewRecorder()
		h(rec, req)
		if called != tc.pass || (!tc.pass && rec.Code != http.StatusForbidden) {
			t.Errorf("%s: called %v, code %d", tc.name, called, rec.Code)
		}
	}
}

// The webhook bodies read at once are bounded: a request beyond the slots
// is turned away before its body is read.
func TestDaemon_WebhookReadersAreBounded(t *testing.T) {
	d := NewDaemon(DaemonConfig{Client: &fakeNorca{}, Bindings: []config.GitOpsBinding{{Name: "b"}}})
	defer d.reconciler.Close()
	for range WebhookReaders {
		d.readers <- struct{}{}
	}
	rec := httptest.NewRecorder()
	d.handleWebhook(rec, httptest.NewRequest(http.MethodPost, "/v1/gitops/webhook", strings.NewReader("{}")))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code %d", rec.Code)
	}
}

func TestReconciler_CloseTwice(t *testing.T) {
	r := NewReconciler(nil, nil, 0)
	r.Close()
	r.Close()
	r.Schedule("x", &WebhookEvent{})
}

func TestReconciler_TagEventFetchesTheTag(t *testing.T) {
	// The commit of the event is the head of the tag its run read.
	opts := &FetchOptions{Branch: "main"}
	applyEvent(opts, &WebhookEvent{Tag: "v1", CommitSHA: "abc"})
	if opts.Tag != "v1" || opts.Branch != "" || opts.Ref != "" || opts.CommitSHA != "abc" {
		t.Fatalf("got %+v", opts)
	}
	opts = &FetchOptions{Branch: "release/v2"}
	applyEvent(opts, &WebhookEvent{Branch: "release/v3", CommitSHA: "abc"})
	if opts.Branch != "release/v3" || opts.CommitSHA != "abc" {
		t.Fatalf("got %+v", opts)
	}
}

// An event never names what a binding pinned by ref fetches: the ref is
// resolved by its own rule (refNames), so a tag pushed with the name of the
// branch a ref names, or a branch named refs/tags/<tag>, deploys nothing of
// its own (doc/errors.md 2.1).
func TestReconciler_AnEventKeepsTheRefOfABinding(t *testing.T) {
	for name, tc := range map[string]struct {
		ref   string
		event WebhookEvent
	}{
		"a tag of the name of the branch": {"master", WebhookEvent{Tag: "master", CommitSHA: "abc"}},
		"a branch of the name of the tag": {"refs/tags/v1", WebhookEvent{Branch: "refs/tags/v1", CommitSHA: "abc"}},
		"the tag the ref names":           {"v1", WebhookEvent{Tag: "v1", CommitSHA: "abc"}},
	} {
		t.Run(name, func(t *testing.T) {
			opts := &FetchOptions{Ref: tc.ref}
			applyEvent(opts, &tc.event)
			if opts.Ref != tc.ref || opts.Tag != "" || opts.Branch != "" || opts.CommitSHA != "abc" {
				t.Fatalf("got %+v", opts)
			}
		})
	}
}

// The head a webhook run of a binding pinned by ref reads is the one of the
// ref, not of a tag of the same name that the event pushed.
func TestReconciler_TheHeadOfARefIsNotTheTagOfAnEvent(t *testing.T) {
	release, _ := newKey(t, "release")
	r := newSignedRepo(t, release, release)
	branch := branchOf(t, r.dir)
	repo, err := git.PlainOpen(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	// A tag with the name of the branch, at an older commit.
	if _, err := repo.CreateTag(branch, plumbing.NewHash(r.signed), nil); err != nil {
		t.Fatal(err)
	}
	opts := &FetchOptions{URL: "file://" + filepath.ToSlash(r.dir), Ref: branch}
	applyEvent(opts, &WebhookEvent{Tag: branch})
	head, err := HeadCommit(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if head != r.other {
		t.Fatalf("head %s, want the branch head %s (the tag is at %s)", head, r.other, r.signed)
	}
}

func TestMatchEvent(t *testing.T) {
	ping, _ := ParseWebhookPayload("github", "ping", []byte(`{"zen":"x"}`))
	if MatchEvent(ping, nil, nil, nil, "main") || MatchEvent(ping, []string{"push"}, []string{"main"}, nil, "main") {
		t.Error("a ping deploys nothing")
	}
	del, _ := ParseWebhookPayload("github", "push", []byte(`{"ref":"refs/heads/main","after":"0000000000000000000000000000000000000000"}`))
	if !del.Deleted || MatchEvent(del, []string{"push"}, []string{"main"}, nil, "main") {
		t.Error("a deleted branch deploys nothing")
	}
	rel, _ := ParseWebhookPayload("github", "release", []byte(`{"action":"published","release":{"tag_name":"v1"}}`))
	if rel.Tag != "v1" || !MatchEvent(rel, []string{"release"}, nil, []string{"v*"}, "main") {
		t.Errorf("a release must match: %+v", rel)
	}
	if MatchEvent(rel, nil, nil, []string{"v*"}, "main") {
		t.Error("a release needs the release event")
	}
	draft, _ := ParseWebhookPayload("github", "release", []byte(`{"action":"edited","release":{"tag_name":"v1"}}`))
	if MatchEvent(draft, []string{"release"}, nil, []string{"v*"}, "main") {
		t.Error("only a published release counts")
	}
	other, _ := ParseWebhookPayload("github", "push", []byte(`{"ref":"refs/heads/dev","after":"a"}`))
	if MatchEvent(other, nil, nil, nil, "") {
		t.Error("the default branch is main")
	}
	deep, _ := ParseWebhookPayload("github", "push", []byte(`{"ref":"refs/heads/release/a/b","after":"a"}`))
	if MatchEvent(deep, nil, []string{"release/*"}, nil, "") {
		t.Error("* stops at a /")
	}
}

func TestWebhookEventType(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.Header.Set("X-Gitlab-Event", "Tag Push Hook")
	if got := WebhookEventType("gitlab", r); got != "push" {
		t.Fatalf("got %s", got)
	}
	r.Header.Set("X-Gitlab-Event", "Release Hook")
	if got := WebhookEventType("gitlab", r); got != "release" {
		t.Fatalf("got %s", got)
	}
	r = httptest.NewRequest(http.MethodPost, "/", nil)
	r.Header.Set("X-Gitea-Event", "push")
	if got := WebhookEventType("forgejo", r); got != "push" {
		t.Fatalf("got %s", got)
	}
}

// An archive entry that cleans to the directory itself or leaves it is
// refused, not taken as a file of the tree.
func TestExtract_InvalidNames(t *testing.T) {
	for _, name := range []string{"repo-main/x/../..", "repo-main/.."} {
		archive := tarball(t, "", map[string]string{"repo-main/workbook.hcl": "workbook {}", name: "x"})
		if _, _, _, err := extractTarGzStream(bytes.NewReader(archive), fetchFilter{}); err == nil || !strings.Contains(err.Error(), "no file below the directory") {
			t.Errorf("%q: %v", name, err)
		}
	}
}

// The answers of one clone together carry at most the budget of its
// transport.
func TestLimitedTransport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), 600))
	}))
	t.Cleanup(srv.Close)
	c := &http.Client{Transport: &limitedTransport{base: http.DefaultTransport, left: 1000}}
	get := func() error {
		resp, err := c.Get(srv.URL)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, err = io.ReadAll(resp.Body)
		return err
	}
	if err := get(); err != nil {
		t.Fatalf("first answer: %v", err)
	}
	if err := get(); !errors.Is(err, errCloneTooLarge) {
		t.Fatalf("second answer: %v", err)
	}
}

// The debounce window keeps the trigger that weighs most: a push does not
// make a gitops sync a webhook run (which a Degraded binding does not
// take), and a heal does not replace a push that waits, which would apply
// the last good commit instead of the pushed one (doc/errors.md 2.9).
func TestReconciler_DebounceKeepsTheStrongerTrigger(t *testing.T) {
	r := NewReconciler(nil, nil, time.Hour)
	t.Cleanup(func() {
		for _, d := range r.debouncers {
			if d.timer != nil {
				d.timer.Stop()
			}
		}
	})
	pending := func(name string) (string, string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		d := r.debouncers[name]
		return d.trigger, d.pending.CommitSHA
	}

	r.ScheduleTrigger("a", TriggerManual, nil)
	r.ScheduleTrigger("a", triggerWebhook, &WebhookEvent{CommitSHA: "c2"})
	if trigger, commit := pending("a"); trigger != TriggerManual || commit != "c2" {
		t.Errorf("manual, then a push: %s at %q, want manual at the pushed commit", trigger, commit)
	}

	r.ScheduleTrigger("b", triggerWebhook, &WebhookEvent{CommitSHA: "c2"})
	r.ScheduleTrigger("b", triggerHeal, &WebhookEvent{Event: "heal", CommitSHA: "c1"})
	if trigger, commit := pending("b"); trigger != triggerWebhook || commit != "c2" {
		t.Errorf("a push, then a heal: %s at %q, want the push", trigger, commit)
	}

	r.ScheduleTrigger("c", triggerPoll, &WebhookEvent{CommitSHA: "c1"})
	r.ScheduleTrigger("c", triggerWebhook, &WebhookEvent{CommitSHA: "c2"})
	if trigger, commit := pending("c"); trigger != triggerWebhook || commit != "c2" {
		t.Errorf("a poll, then a push: %s at %q, want the push", trigger, commit)
	}

	// A poll of the last good branch does not replace a push to another
	// one that waits: that push would be lost, as the poll watches the
	// last good branch only. Of the same branch the newer commit wins.
	r.ScheduleTrigger("d", triggerWebhook, &WebhookEvent{Branch: "release-2", CommitSHA: "c2"})
	r.ScheduleTrigger("d", triggerPoll, &WebhookEvent{Event: "poll", Branch: "release-1", CommitSHA: "c3"})
	if trigger, commit := pending("d"); trigger != triggerWebhook || commit != "c2" {
		t.Errorf("a push to release-2, then a poll of release-1: %s at %q, want the push", trigger, commit)
	}

	r.ScheduleTrigger("e", triggerWebhook, &WebhookEvent{Branch: "main", CommitSHA: "c2"})
	r.ScheduleTrigger("e", triggerPoll, &WebhookEvent{Event: "poll", Branch: "main", CommitSHA: "c3"})
	if trigger, commit := pending("e"); trigger != triggerWebhook || commit != "c3" {
		t.Errorf("a push to main, then a poll of main: %s at %q, want the webhook run at the newer c3", trigger, commit)
	}

	// A binding of ref = "refs/heads/main": its poll names the ref as it is
	// written, the push the branch; one branch all the same.
	r.ScheduleTrigger("f", triggerWebhook, &WebhookEvent{Ref: "refs/heads/main", Branch: "main", CommitSHA: "c2"})
	r.ScheduleTrigger("f", triggerPoll, &WebhookEvent{Event: "poll", Branch: "refs/heads/main", CommitSHA: "c3"})
	if trigger, commit := pending("f"); trigger != triggerWebhook || commit != "c3" {
		t.Errorf("a push to main, then a poll of refs/heads/main: %s at %q, want the webhook run at the newer c3", trigger, commit)
	}
	r.ScheduleTrigger("g", triggerWebhook, &WebhookEvent{Ref: "refs/tags/v2", Tag: "v2", CommitSHA: "c2"})
	r.ScheduleTrigger("g", triggerPoll, &WebhookEvent{Event: "poll", Tag: "refs/tags/v2", CommitSHA: "c3"})
	if trigger, commit := pending("g"); trigger != triggerWebhook || commit != "c3" {
		t.Errorf("a push of v2, then a poll of refs/tags/v2: %s at %q, want the webhook run at the newer c3", trigger, commit)
	}
}
