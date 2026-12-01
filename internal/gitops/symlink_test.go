// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/storage"
)

// symlinkRepo is a repository whose stacks/a has a stack.hcl and a
// symbolic link link.hcl to it, written with go-git's objects (no link on
// the disk of the test). It returns its directory.
func symlinkRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	st := repo.Storer
	put := func(kind plumbing.ObjectType, write func(w io.Writer) error) plumbing.Hash {
		obj := st.NewEncodedObject()
		obj.SetType(kind)
		w, err := obj.Writer()
		if err != nil {
			t.Fatal(err)
		}
		if err := write(w); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		h, err := st.SetEncodedObject(obj)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	blob := func(data string) plumbing.Hash {
		return put(plumbing.BlobObject, func(w io.Writer) error { _, err := w.Write([]byte(data)); return err })
	}
	tree := func(entries ...object.TreeEntry) plumbing.Hash {
		return encode(t, st, &object.Tree{Entries: entries})
	}
	a := tree(
		object.TreeEntry{Name: "link.hcl", Mode: filemode.Symlink, Hash: blob("stack.hcl")},
		object.TreeEntry{Name: "stack.hcl", Mode: filemode.Regular, Hash: blob(stackHCL)},
	)
	root := tree(object.TreeEntry{Name: "stacks", Mode: filemode.Dir, Hash: tree(object.TreeEntry{Name: "a", Mode: filemode.Dir, Hash: a})})
	sig := object.Signature{Name: "t", Email: "t@example.com", When: time.Now()}
	commit := encode(t, st, &object.Commit{Author: sig, Committer: sig, Message: "a link", TreeHash: root})
	if err := st.SetReference(plumbing.NewHashReference("refs/heads/main", commit)); err != nil {
		t.Fatal(err)
	}
	if err := st.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	return dir
}

// encode stores a tree or a commit.
func encode(t *testing.T, st storage.Storer, o interface {
	Encode(plumbing.EncodedObject) error
}) plumbing.Hash {
	t.Helper()
	obj := st.NewEncodedObject()
	if err := o.Encode(obj); err != nil {
		t.Fatal(err)
	}
	h, err := st.SetEncodedObject(obj)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// A clone skips a symbolic link as the archive does: the same stack is sent
// whether it was cloned (verified) or read from an archive (review G6.9).
func TestFetch_TheCloneSkipsSymlinksAsTheArchiveDoes(t *testing.T) {
	dir := symlinkRepo(t)
	res, err := FetchStackInMemory(context.Background(), &FetchOptions{URL: "file://" + filepath.ToSlash(dir), Branch: "main", Subpath: "stacks/a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := res.Files["link.hcl"]; ok || len(res.Files) != 1 {
		t.Fatalf("files %v", keys(res.Files))
	}
}

func keys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
