// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"os"
	"testing"
	"testing/fstest"

	"github.com/bacanoo-io/norca/rigger/source"
)

// answerFetcher has one version of each module, with these files.
type answerFetcher struct{ files fstest.MapFS }

func (answerFetcher) Versions(context.Context, source.Request) ([]source.Available, error) {
	return []source.Available{{Version: "1.0.0", Ref: "api/v1.0.0", Commit: "c0ffee"}}, nil
}

func (a answerFetcher) Fetch(_ context.Context, req source.Request) (source.Fetched, error) {
	if a.files == nil {
		return source.Fetched{}, errors.New("no route to the host")
	}
	return source.Fetched{FS: a.files, Dir: req.Path, Origin: source.Origin{Version: "1.0.0", Ref: "api/v1.0.0", Commit: "c0ffee"}}, nil
}

// An error of the files of a stack says so. One that needed an answer of a source does
// not, also when it is what the source gave that is wrong.
func TestPacker_FilesError(t *testing.T) {
	stack := siteStack("https://git.example/registry.git")
	wrong := siteStack("https://git.example/registry.git")
	wrong["stack.hcl"] += "\nwrong {\n}\n"
	for name, tt := range map[string]struct {
		stack map[string]string
		files fstest.MapFS
		want  bool
	}{
		"a wrong block":    {wrong, nil, true},
		"no answer":        {stack, nil, false},
		"a wrong download": {stack, fstest.MapFS{"modules/api/metadata.hcl": {Data: []byte("module {")}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeTree(t, dir, tt.stack)
			_, err := (&Packer{fetcher: answerFetcher{tt.files}}).SyncLock(t.Context(), os.DirFS(dir), ".")
			if err == nil {
				t.Fatal("no error")
			}
			if _, ok := errors.AsType[*FilesError](err); ok != tt.want {
				t.Errorf("of the files %t, want %t: %v", ok, tt.want, err)
			}
		})
	}
	// A pack without its lock file asks no source.
	dir := t.TempDir()
	writeTree(t, dir, stack)
	_, _, err := (&Packer{fetcher: answerFetcher{}}).PackDir(t.Context(), os.DirFS(dir), ".")
	if _, ok := errors.AsType[*FilesError](err); !ok {
		t.Errorf("a pack without a lock file: %v", err)
	}
	// With one it asks for the files at once.
	good := fstest.MapFS{"modules/api/metadata.hcl": {Data: []byte("module {\n  name    = \"api\"\n  version = \"1.0.0\"\n}\n")}}
	lock, err := (&Packer{fetcher: answerFetcher{good}}).SyncLock(t.Context(), os.DirFS(dir), ".")
	if err != nil {
		t.Fatal(err)
	}
	writeTree(t, dir, map[string]string{"rigger.lock.hcl": string(lock)})
	if _, _, err := (&Packer{fetcher: answerFetcher{good}}).PackDir(t.Context(), os.DirFS(dir), "."); err != nil {
		t.Fatal(err)
	}
	_, _, err = (&Packer{fetcher: answerFetcher{}}).PackDir(t.Context(), os.DirFS(dir), ".")
	if _, ok := errors.AsType[*FilesError](err); ok || err == nil {
		t.Errorf("a pack whose source is gone: %v", err)
	}
}
