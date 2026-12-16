// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"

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
