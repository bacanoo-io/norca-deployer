// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/credstore"
	"github.com/bacanoo-io/norca/rigger/fetch"
	"github.com/bacanoo-io/norca/rigger/source"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const localRefusal = "a local repository is not allowed here; the operator reads local repositories only with -allow-file-urls"

// mirrorOf is the directory the fetcher of the cache keeps the mirror of
// repository in.
func mirrorOf(cache, repository string) string {
	sum := sha256.Sum256([]byte(repository))
	return filepath.Join(cache, "git", hex.EncodeToString(sum[:12])+".git")
}

// A stack whose source is a repository on the packing machine is refused
// without AllowLocal, the operator's sources without -allow-file-urls:
// the copy of another binding's private repository in the shared cache,
// whose path is known, and any other repository there. With AllowLocal it
// is packed.
func TestPacker_LocalSources(t *testing.T) {
	registry := t.TempDir()
	writeTree(t, registry, map[string]string{
		"modules/api/metadata.hcl":  "module {\n  name    = \"api\"\n  version = \"1.0.0\"\n}\n",
		"modules/api/variables.hcl": "variable \"replicas\" {\n  default = 1\n}\n",
	})
	commitAll(t, registry, "api/v1.0.0")

	// The mirror of another binding's private registry, as the cache keeps
	// it.
	cache := t.TempDir()
	mirror := mirrorOf(cache, "https://git.example.com/private/registry")
	if _, err := git.PlainClone(mirror, true, &git.CloneOptions{URL: registry, Tags: git.AllTags}); err != nil {
		t.Fatal(err)
	}

	for name, repository := range map[string]string{
		"the mirror of the cache": fileURL(mirror),
		"a path":                  filepath.ToSlash(registry),
		"a file URL":              fileURL(registry),
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeTree(t, dir, siteStack(repository))

			refused := Sources{Cache: cache}
			if _, err := NewPacker(refused).SyncLock(t.Context(), os.DirFS(dir), "."); err == nil || !strings.Contains(err.Error(), localRefusal) {
				t.Fatalf("the sync: %v, want %q", err, localRefusal)
			}

			allowed := Sources{Cache: cache, AllowLocal: true}
			lockWith(t, NewPacker(allowed), dir)
			files := stackFiles(t, dir)

			if _, _, err := NewPacker(refused).Pack(t.Context(), files); err == nil || !strings.Contains(err.Error(), localRefusal) {
				t.Fatalf("the pack: %v, want %q", err, localRefusal)
			}
			if _, _, err := NewPacker(allowed).Pack(t.Context(), files); err != nil {
				t.Fatalf("with AllowLocal: %v", err)
			}
		})
	}
}

// A directory source (dir://) is a local one too.
func TestGuardedFetcher_Directory(t *testing.T) {
	g := &guardedFetcher{inner: fetch.New(t.TempDir())}
	req := source.Request{Source: "dir:///srv/modules/x", Kind: source.KindDirectory, Repository: "/srv/modules/x", Path: "."}
	if _, err := g.Fetch(t.Context(), req); err == nil || !strings.Contains(err.Error(), localRefusal) {
		t.Fatalf("Fetch: %v", err)
	}
	if _, err := g.Versions(t.Context(), req); err == nil || !strings.Contains(err.Error(), localRefusal) {
		t.Fatalf("Versions: %v", err)
	}
}

// overlaps counts the fetches of each repository that run at once.
type overlaps struct {
	mu      sync.Mutex
	running map[string]int
	most    int
}

// overlapFetcher is a fetcher whose fetches overlaps counts.
type overlapFetcher struct {
	source.Fetcher
	o *overlaps
}

func (f *overlapFetcher) enter(req source.Request) func() {
	f.o.mu.Lock()
	f.o.running[req.Repository]++
	f.o.most = max(f.o.most, f.o.running[req.Repository])
	f.o.mu.Unlock()

	// Long enough for the others to start.
	time.Sleep(20 * time.Millisecond)

	return func() {
		f.o.mu.Lock()
		f.o.running[req.Repository]--
		f.o.mu.Unlock()
	}
}

func (f *overlapFetcher) Versions(ctx context.Context, req source.Request) ([]source.Available, error) {
	defer f.enter(req)()
	return f.Fetcher.Versions(ctx, req)
}

func (f *overlapFetcher) Fetch(ctx context.Context, req source.Request) (source.Fetched, error) {
	defer f.enter(req)()
	return f.Fetcher.Fetch(ctx, req)
}

// The packers of a process that share a cache fetch one repository one at
// a time: the runs of two bindings never write its mirror at once. Each
// packs the same package.
func TestPacker_SharedCacheFetchesARepositoryOnceAtATime(t *testing.T) {
	g, dir := registryStack(t, false, "", "")
	cache := t.TempDir()
	lockWith(t, NewPacker(Sources{Cache: cache}), dir)
	files := stackFiles(t, dir)

	// Packers of the shared cache, each with its fetcher, as the runs of
	// two bindings have.
	o := &overlaps{running: map[string]int{}}
	const packers = 6

	var wg sync.WaitGroup
	archives := make([][]byte, packers)
	errs := make([]error, packers)
	for i := range packers {
		wg.Go(func() {
			p := &Packer{sources: Sources{Cache: cache}, fetcher: &overlapFetcher{Fetcher: fetch.New(cache), o: o}}
			archives[i], _, errs[i] = p.Pack(t.Context(), files)
		})
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("pack %d: %v", i, err)
		}
		if !bytes.Equal(archives[i], archives[0]) {
			t.Fatalf("pack %d packed another package", i)
		}
	}
	if o.most != 1 {
		t.Fatalf("%d fetches of %s ran at once", o.most, g.url)
	}

	// Real fetches of the shared cache at once, under -race: each packs.
	for i := range packers {
		wg.Go(func() {
			archives[i], _, errs[i] = NewPacker(Sources{Cache: cache}).Pack(t.Context(), files)
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil || !bytes.Equal(archives[i], archives[0]) {
			t.Fatalf("pack %d: %v (same package %t)", i, err, bytes.Equal(archives[i], archives[0]))
		}
	}
}

// Sources without Login, those of a daemon by default, take neither the
// credentials rigger login keeps nor the ssh agent: a run a webhook starts
// reads with the binding's credentials and those of the environment only.
func TestSources_WithoutLogin(t *testing.T) {
	g, dir := registryStack(t, false, "deployer", "s3cr3t")
	credentials := filepath.Join(t.TempDir(), "credentials.json")
	t.Setenv(credstore.FileEnv, credentials)
	t.Setenv("RIGGER_GIT_PASSWORD", "")
	if err := credstore.New(credentials, os.Getenv).Login(g.srv.URL, "deployer", "s3cr3t"); err != nil {
		t.Fatal(err)
	}

	daemon := Sources{AllowLocal: true, Environment: true}
	if _, err := NewPacker(daemon).SyncLock(t.Context(), os.DirFS(dir), "."); err == nil {
		t.Fatal("sources without Login took the credentials of rigger login")
	}
	if c, err := daemon.credentials("git@git.example.com:o/r.git"); err != nil || c != nil {
		t.Fatalf("ssh without Login: %+v %v, want no credentials (no ssh agent)", c, err)
	}

	// The environment still serves.
	t.Setenv("RIGGER_GIT_HOST", g.srv.URL)
	t.Setenv("RIGGER_GIT_USERNAME", "deployer")
	t.Setenv("RIGGER_GIT_PASSWORD", "s3cr3t")
	lockWith(t, NewPacker(daemon), dir)

	// With Login, rigger login's.
	t.Setenv("RIGGER_GIT_PASSWORD", "")
	daemon.Login = true
	if _, _, err := NewPacker(daemon).Pack(t.Context(), stackFiles(t, dir)); err != nil {
		t.Fatalf("with Login: %v", err)
	}
}

// A binding whose stack takes local modules outside its subpath
// (../../modules/db, whose module takes ../lib in turn) fetches those
// directories at the commit of the stack, and sends the package norca
// rigger stack apply packs from the checkout of the repository: the same
// bytes. Directories the stack does not take are not fetched.
func TestGitOpsSync_ModulesOutsideTheSubpath(t *testing.T) {
	registry, _ := signedRegistry(t)

	repo := t.TempDir()
	site := siteStack(registry)
	writeTree(t, repo, map[string]string{
		"stacks/site/stack.hcl":         strings.Replace(site["stack.hcl"], `"./modules/db"`, `"../../modules/db"`, 1),
		"modules/db/metadata.hcl":       site["modules/db/metadata.hcl"],
		"modules/db/modules.hcl":        "module \"lib\" {\n  source = \"../lib\"\n}\n",
		"modules/lib/metadata.hcl":      "module {\n  name    = \"lib\"\n  version = \"0.1.0\"\n}\n",
		"modules/other/metadata.hcl":    "module {\n  name    = \"other\"\n  version = \"0.1.0\"\n}\n",
		"modules/other/files/notes.txt": "not of the stack\n",
	})

	e, err := rigger.New(rigger.WithLogger(slog.New(slog.DiscardHandler)), rigger.WithFetcher(fetch.New(t.TempDir())))
	if err != nil {
		t.Fatal(err)
	}
	_, lock, diags := e.SyncStack(t.Context(), os.DirFS(repo), "stacks/site", false)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	writeTree(t, repo, map[string]string{"stacks/site/rigger.lock.hcl": string(lock)})
	commitAll(t, repo, "")

	// norca rigger stack apply packs from the root of the checkout.
	want, diags := e.Package(t.Context(), os.DirFS(repo), "stacks/site")
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	f := &fakeNorca{}
	var events []string
	r := &Runner{Client: f, Sources: Sources{AllowLocal: true}, Report: func(e Event) { events = append(events, e.Details) }}
	b := &config.GitOpsBinding{Name: "b", Namespace: "production", Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly},
		Forgejo: &config.RepoConfig{URL: fileURL(repo), Branch: branchOf(t, repo), Subpath: "stacks/site"}}
	if _, err := r.Run(t.Context(), b, FetchOptionsFor(b), nil); err != nil {
		t.Fatal(err)
	}

	reqs := f.asked()
	if len(reqs) != 1 {
		t.Fatalf("requests %v", f.called())
	}
	if !bytes.Equal(reqs[0].Files, want.Archive) {
		t.Fatalf("the package sent is not the one norca rigger packs (%d bytes, want %d)", len(reqs[0].Files), len(want.Archive))
	}

	names, _, _, err := readStackArchive(reqs[0].Files)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"modules/db/modules.hcl", "modules/lib/metadata.hcl"} {
		if !slices.ContainsFunc(names, func(n string) bool { return strings.HasSuffix(n, name) }) {
			t.Errorf("the package has no %s: %v", name, names)
		}
	}
	if joined := strings.Join(events, "\n"); strings.Contains(joined, "modules/other") || !strings.Contains(joined, "modules/lib") {
		t.Errorf("the fetches of the run:\n%s\nwant modules/db and modules/lib, not modules/other", joined)
	}
}

// A region stack takes the fleet two directories up as a local part, whose
// module of a registry its own lock file pins. The binding of the region
// fetches the fleet with it and sends the package norca rigger stack apply
// packs from the checkout: the same bytes, with the lock file of the fleet
// and its module.
func TestGitOpsSync_FleetPartLocksItsModules(t *testing.T) {
	registry, _ := signedRegistry(t)

	repo := t.TempDir()
	writeTree(t, repo, map[string]string{
		"stacks/regions/eu/stack.hcl": "rigger {\n  name      = \"eu\"\n  namespace = \"production\"\n}\n\n" +
			"part \"fleet\" {\n  source = \"../../fleet\"\n}\n",
		"stacks/fleet/stack.hcl": "rigger {\n  name = \"fleet\"\n\n  registry \"acme\" {\n    source = \"" + registry + "\"\n  }\n}\n\n" +
			"module \"api\" {\n  source  = \"acme/api\"\n  version = \"~> 1.0\"\n}\n",
	})

	e, err := rigger.New(rigger.WithLogger(slog.New(slog.DiscardHandler)), rigger.WithFetcher(fetch.New(t.TempDir())))
	if err != nil {
		t.Fatal(err)
	}
	// rigger stack sync in the directory of the fleet.
	_, lock, diags := e.SyncStack(t.Context(), os.DirFS(repo), "stacks/fleet", false)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	writeTree(t, repo, map[string]string{"stacks/fleet/rigger.lock.hcl": string(lock)})
	commitAll(t, repo, "")

	// norca rigger stack apply loads the stack from the root of the
	// checkout, then packs it.
	s, diags := e.LoadStack(t.Context(), os.DirFS(repo), "stacks/regions/eu")
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	want, diags := s.Package()
	if diags.HasErrors() {
		t.Fatal(diags)
	}

	f := &fakeNorca{}
	r := &Runner{Client: f, Sources: Sources{AllowLocal: true}}
	b := &config.GitOpsBinding{Name: "b", Namespace: "production", Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly},
		Forgejo: &config.RepoConfig{URL: fileURL(repo), Branch: branchOf(t, repo), Subpath: "stacks/regions/eu"}}
	if _, err := r.Run(t.Context(), b, FetchOptionsFor(b), nil); err != nil {
		t.Fatal(err)
	}

	reqs := f.asked()
	if len(reqs) != 1 {
		t.Fatalf("requests %v", f.called())
	}
	if !bytes.Equal(reqs[0].Files, want.Archive) {
		t.Fatalf("the package sent is not the one norca rigger packs (%d bytes, want %d)", len(reqs[0].Files), len(want.Archive))
	}

	names, _, _, err := readStackArchive(reqs[0].Files)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"fleet/rigger.lock.hcl", "modules/api/metadata.hcl"} {
		if !slices.ContainsFunc(names, func(n string) bool { return strings.HasSuffix(n, name) }) {
			t.Errorf("the package has no %s: %v", name, names)
		}
	}
}

// A stack whose local module is not in the repository is fetched again
// once for it, and fails to pack with the error of the module.
func TestGitOpsSync_ModuleOutsideTheSubpathMissing(t *testing.T) {
	repo := t.TempDir()
	writeTree(t, repo, map[string]string{
		"stacks/site/stack.hcl": "rigger {\n  name      = \"site\"\n  namespace = \"production\"\n}\n\nmodule \"db\" {\n  source = \"../../modules/db\"\n}\n",
	})
	commitAll(t, repo, "")

	f := &fakeNorca{}
	fetches := 0
	r := &Runner{Client: f, Sources: Sources{AllowLocal: true}, Report: func(e Event) {
		if e.Phase == PhaseFetch && strings.HasPrefix(e.Details, "fetching") {
			fetches++
		}
	}}
	b := &config.GitOpsBinding{Name: "b", Namespace: "production", Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly},
		Forgejo: &config.RepoConfig{URL: fileURL(repo), Branch: branchOf(t, repo), Subpath: "stacks/site"}}
	if _, err := r.Run(t.Context(), b, FetchOptionsFor(b), nil); err == nil || !strings.Contains(err.Error(), "modules/db") {
		t.Fatalf("the run: %v, want the error of modules/db", err)
	}
	if fetches != 2 {
		t.Errorf("%d fetches, want the stack and modules/db once", fetches)
	}
}

// A daemon reads no source on its machine by default, but its binding's
// own repository is fetched outside the packer: a binding of a file://
// repository still runs, and a stack of it that names a local registry is
// refused with the flag that allows it.
func TestGitOpsSync_DaemonFileBinding(t *testing.T) {
	daemon := Sources{Environment: true, LocalFlag: "--allow-local-sources"}

	repo := t.TempDir()
	site := siteStack("unused")
	writeTree(t, repo, map[string]string{
		"stacks/site/stack.hcl":               "rigger {\n  name      = \"site\"\n  namespace = \"production\"\n}\n\nmodule \"db\" {\n  source = \"./modules/db\"\n}\n",
		"stacks/site/modules/db/metadata.hcl": site["modules/db/metadata.hcl"],
	})
	commitAll(t, repo, "")

	f := &fakeNorca{}
	r := &Runner{Client: f, Sources: daemon}
	b := &config.GitOpsBinding{Name: "b", Namespace: "production", Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly},
		Forgejo: &config.RepoConfig{URL: fileURL(repo), Branch: branchOf(t, repo), Subpath: "stacks/site"}}
	if _, err := r.Run(t.Context(), b, FetchOptionsFor(b), nil); err != nil {
		t.Fatalf("a file:// binding of a daemon: %v", err)
	}
	if reqs := f.asked(); len(reqs) != 1 || len(reqs[0].Files) == 0 {
		t.Fatalf("requests %v", f.called())
	}

	registry, _ := signedRegistry(t)
	dir := t.TempDir()
	writeTree(t, dir, siteStack(registry))
	syncLock(t, dir)
	want := "a local repository is not allowed here; it is read only with --allow-local-sources"
	if _, _, err := NewPacker(daemon).Pack(t.Context(), stackFiles(t, dir)); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("a local registry: %v, want %q", err, want)
	}
}

// moveTag points tag of the repository in dir at a new commit with a
// changed file, and returns that commit.
func moveTag(t *testing.T, dir, tag, file string) string {
	t.Helper()
	writeTree(t, dir, map[string]string{file: "variable \"replicas\" {\n  default = 2\n}\n"})
	commit := commitAll(t, dir, "")
	r, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.DeleteTag(tag); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateTag(tag, plumbing.NewHash(commit), nil); err != nil {
		t.Fatal(err)
	}
	return commit
}

// A source that differs from its lock file is refused without what it is
// now, the commit or the digest: the error reaches the events and the
// notifications of the run, and whoever pushed could pin the lock to it.
func TestPacker_LockMismatchHidesTheSourceNow(t *testing.T) {
	registry := t.TempDir()
	writeTree(t, registry, map[string]string{
		"modules/api/metadata.hcl":  "module {\n  name    = \"api\"\n  version = \"1.0.0\"\n}\n",
		"modules/api/variables.hcl": "variable \"replicas\" {\n  default = 1\n}\n",
	})
	first := commitAll(t, registry, "api/v1.0.0")

	dir := t.TempDir()
	writeTree(t, dir, siteStack(fileURL(registry)))
	syncLock(t, dir)
	files := stackFiles(t, dir)
	allowed := Sources{AllowLocal: true}

	// The digest the lock file records, changed: the content is now another.
	lock := string(files["rigger.lock.hcl"])
	m := regexp.MustCompile(`digest\s*=\s*"([^"]+)"`).FindStringSubmatch(lock)
	if m == nil {
		t.Fatalf("no digest in the lock file:\n%s", lock)
	}
	real := m[1]
	fake := real[:len(real)-4] + "0000"
	if fake == real {
		fake = real[:len(real)-4] + "1111"
	}
	changed := maps.Clone(files)
	changed["rigger.lock.hcl"] = []byte(strings.ReplaceAll(lock, real, fake))
	_, _, err := NewPacker(allowed).Pack(t.Context(), changed)
	if err == nil || strings.Contains(err.Error(), real) || !strings.Contains(err.Error(), "now another") {
		t.Fatalf("a digest that differs: %v, want it without %s", err, real)
	}

	// The tag of the version moved to another commit.
	moved := moveTag(t, registry, "api/v1.0.0", "modules/api/variables.hcl")
	_, _, err = NewPacker(allowed).Pack(t.Context(), files)
	if err == nil || strings.Contains(err.Error(), moved) || !strings.Contains(err.Error(), first) {
		t.Fatalf("a tag that moved: %v, want %s without %s", err, first, moved)
	}
}

// hideFound takes the found value out of every form the Rigger library
// writes, whatever the recorded value is: it comes from a lock file that
// whoever pushes writes, so it may be empty or hold commas, parentheses or
// ", now".
func TestHideFound(t *testing.T) {
	for in, want := range map[string]string{
		// rigger resolve.go and parts.go (lock file), resolve.go and remotestack.go (index)
		"the content of acme/api 1.0.0 is not what the lock file records (sha256:aa, now sha256:bb)": "the content of acme/api 1.0.0 is not what the lock file records (sha256:aa, now another)",
		"the content of acme/api 1.0.0 is not what the index lists (sha256:aa, now sha256:bb)":       "the content of acme/api 1.0.0 is not what the index lists (sha256:aa, now another)",
		// rigger fetch.go: a tag that moved, by commit and by digest
		"r v1: the tag points to another commit than the lock file records (c1, now c2)": "r v1: the tag points to another commit than the lock file records (c1, now another)",
		"r:v1: the tag points to another commit than the lock file records (d1, now d2)": "r:v1: the tag points to another commit than the lock file records (d1, now another)",
		"records (, now sha256:REAL)":                       "records (, now another)",
		"records (x,y, now sha256:REAL)":                    "records (x,y, now another)",
		"records (a(b)c, now sha256:REAL)":                  "records (a(b)c, now another)",
		"records (a), now sha256:FAKE) (, now sha256:REAL)": "records (a), now another) (, now another)",
		"nothing to hide (a, b)":                            "nothing to hide (a, b)",
	} {
		got := hideFound(in)
		if got != want {
			t.Errorf("hideFound(%q) = %q, want %q", in, got, want)
		}
		if strings.Contains(got, "REAL") {
			t.Errorf("hideFound(%q) keeps the found value: %q", in, got)
		}
	}
}

// A module of the global registry and a git source of the same repository
// take the same lock of the cache, and a fetch of the global registry takes
// the whole cache, since it writes the copy of the repository the index
// names, which the lock file may name otherwise.
func TestGuardedFetcher_GlobalAndGitShareALock(t *testing.T) {
	g := &guardedFetcher{inner: fetch.New(t.TempDir()), cache: t.TempDir()}
	global := source.Request{Source: "acme/api", Kind: source.KindGlobal, Repository: "github.com/acme/modules", Namespace: "acme", Name: "api"}
	direct := source.Request{Source: "https://github.com/acme/modules//api", Kind: source.KindGit, Repository: "https://github.com/acme/modules"}
	other := source.Request{Source: "https://github.com/acme/other", Kind: source.KindGit, Repository: "https://github.com/acme/other"}

	waits := func(req source.Request) bool {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		unlock, err := g.lock(ctx, req, true)
		if err == nil {
			unlock()
		}
		return err != nil
	}

	// The versions of a global module, read with its repository.
	unlock, err := g.lock(t.Context(), global, false)
	if err != nil {
		t.Fatal(err)
	}
	if !waits(direct) {
		t.Error("a git source of the repository of a global module took its lock at the same time")
	}
	if waits(other) {
		t.Error("another repository waited for the versions of the global module")
	}
	unlock()
	if waits(direct) {
		t.Error("the lock was not given back")
	}

	// The repository of a lock file need not be the one of the index,
	// whose copy the fetch writes: a fetch of the global registry takes the
	// whole cache, whatever repository it names, or none.
	for _, repository := range []string{"github.com/acme/modules", "github.com/acme/elsewhere", ""} {
		global.Repository = repository
		unlock, err = g.lock(t.Context(), global, true)
		if err != nil {
			t.Fatal(err)
		}
		if !waits(other) {
			t.Errorf("a fetch of the global registry naming %q did not take the whole cache", repository)
		}
		unlock()
	}
}

// A waiter gives up when its context ends, and leaves nothing behind.
func TestCacheLocks_CancelledWaiter(t *testing.T) {
	dir := t.TempDir()
	unlock, err := mirrorLocks.lock(t.Context(), dir, []string{"r"}, false)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := mirrorLocks.lock(ctx, dir, []string{"r"}, false)
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the cancelled waiter: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled waiter still waits")
	}

	unlock()
	abs, _ := filepath.Abs(dir)
	mirrorLocks.mu.Lock()
	left := mirrorLocks.caches[filepath.Clean(abs)]
	mirrorLocks.mu.Unlock()
	if left != nil {
		t.Fatalf("the lock of the cache stays: %+v", left)
	}

	// The key is free again.
	unlock, err = mirrorLocks.lock(t.Context(), dir, []string{"r"}, false)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}
