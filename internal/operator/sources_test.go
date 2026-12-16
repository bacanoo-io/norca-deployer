// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

// packerOf is the packer of a run of the operator with settings s.
func packerOf(s *Settings) *gitops.Packer {
	return gitops.NewPacker(s.sources())
}

// writeFiles writes files, by their slash separated names, under dir.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()

	for name, data := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// moduleRegistry is a git repository in a new directory with the module
// api 1.0.0, tagged as a registry tags it.
func moduleRegistry(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"modules/api/metadata.hcl": "module {\n  name    = \"api\"\n  version = \"1.0.0\"\n}\n"})

	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	w, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AddWithOptions(&git.AddOptions{All: true}); err != nil {
		t.Fatal(err)
	}
	h, err := w.Commit("api", &git.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateTag("api/v1.0.0", h, nil); err != nil {
		t.Fatal(err)
	}

	return dir
}

// The operator packs for every Binding author: a source of a stack on its
// host is refused without -allow-file-urls, both the copy of another
// Binding's private repository in its cache, at a path anyone can work out,
// and any other repository there. With the flag both are read.
func TestSettings_SourcesOnTheOperatorHost(t *testing.T) {
	registry := moduleRegistry(t)
	data := t.TempDir()
	s := &Settings{DataDir: data}

	// The copy of a private registry in the cache, where the fetcher of
	// the cache keeps it.
	sum := sha256.Sum256([]byte("https://git.example.com/private/registry"))
	mirror := filepath.Join(s.sourceCache(), "git", hex.EncodeToString(sum[:12])+".git")
	if _, err := git.PlainClone(mirror, true, &git.CloneOptions{URL: registry, Tags: git.AllTags}); err != nil {
		t.Fatal(err)
	}

	file := func(dir string) string {
		p := filepath.ToSlash(dir)
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		return "file://" + p
	}

	for name, repository := range map[string]string{
		"the cache of another binding": file(mirror),
		"a path of the host":           filepath.ToSlash(registry),
	} {
		t.Run(name, func(t *testing.T) {
			stack := t.TempDir()
			writeFiles(t, stack, map[string]string{"stack.hcl": "rigger {\n  name      = \"site\"\n  namespace = \"production\"\n\n" +
				"  registry \"acme\" {\n    source = \"" + repository + "\"\n  }\n}\n\nmodule \"api\" {\n  source  = \"acme/api\"\n  version = \"~> 1.0\"\n}\n"})

			s := &Settings{DataDir: data}
			_, err := packerOf(s).SyncLock(t.Context(), os.DirFS(stack), ".")
			if want := "a local repository is not allowed here; the operator reads local repositories only with -allow-file-urls"; err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("without -allow-file-urls: %v, want %q", err, want)
			}

			s.AllowFileURLs = true
			if _, err := packerOf(s).SyncLock(t.Context(), os.DirFS(stack), "."); err != nil {
				t.Fatalf("with -allow-file-urls: %v", err)
			}
		})
	}
}
