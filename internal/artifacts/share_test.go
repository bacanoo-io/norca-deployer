// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package artifacts

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func writeAged(t *testing.T, path string, age time.Duration) {
	t.Helper()
	if err := os.WriteFile(path, []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-age)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
}

// What a run that was killed left in the cache goes with a later copy, once no run can
// write to it any more. Nothing else goes.
func TestShare_RemovesOldParts(t *testing.T) {
	work, cache := t.TempDir(), t.TempDir()
	for name, age := range map[string]time.Duration{
		"norca.tar.gz.part-123": 25 * time.Hour, "other.zip.part-9": 48 * time.Hour,
		"new.zip.part-7": 23 * time.Hour, "norca.tar.gz.part": 48 * time.Hour, "notes.part-one": 48 * time.Hour, "old.zip": 48 * time.Hour,
	} {
		writeAged(t, filepath.Join(cache, name), age)
	}
	if err := os.Mkdir(filepath.Join(cache, "dir.part-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(work, "norca.tar.gz")
	writeAged(t, src, 0)
	r := &Resolver{cacheDir: cache}
	r.UseWorkDir(work)
	r.share(src)
	want := []string{"dir.part-1", "new.zip.part-7", "norca.tar.gz", "norca.tar.gz.part", "notes.part-one", "old.zip"}
	if got := dirNames(t, cache); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A copy that fails leaves nothing.
func TestShare_FailedCopy(t *testing.T) {
	work, cache := t.TempDir(), t.TempDir()
	src, dest := filepath.Join(work, "norca.tar.gz"), filepath.Join(cache, "norca.tar.gz")
	writeAged(t, src, 0)
	if err := os.Mkdir(dest, 0o700); err != nil { // no file can take its place
		t.Fatal(err)
	}
	writeAged(t, filepath.Join(dest, "a"), 0)
	if err := copyWhole(src, dest); err == nil {
		t.Error("the copy did not fail")
	}
	if got := dirNames(t, cache); !slices.Equal(got, []string{"norca.tar.gz"}) {
		t.Errorf("left in the cache: %q", got)
	}
}
