// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package artifacts

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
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

// Two applies of one directory, such as those of two regions, take the same programs out of the
// same archive at the same time, and one of them reads a program that the other one has.
func TestWriteEntry_TwoRuns(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "cache", "norca")
	content := bytes.Repeat([]byte("norca"), 100_000)
	write := func(data []byte) error {
		return writeEntry("norca.tar.gz", "norca", func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }, dest, 1<<20)
	}
	together := func(do func() error) {
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				for range 10 {
					if err := do(); err != nil {
						t.Error(err)
					}
				}
			})
		}
		wg.Wait()
	}
	together(func() error { return write(content) })
	together(func() error {
		data, err := os.ReadFile(dest)
		if err == nil && !bytes.Equal(data, content) {
			err = fmt.Errorf("the file has %d bytes", len(data))
		}
		return errors.Join(err, write(content))
	})
	open, err := os.Open(dest)
	if err != nil {
		t.Fatal(err)
	}
	if err := write(content); err != nil {
		t.Errorf("while another run reads the file: %v", err)
	}
	if err := errors.Join(open.Close(), write([]byte("new"))); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(dest); err != nil || string(data) != "new" {
		t.Errorf("another program: %q, %v", data, err)
	}
	if got := dirNames(t, filepath.Dir(dest)); !slices.Equal(got, []string{"norca"}) {
		t.Errorf("left in the cache: %q", got)
	}
	if info, err := os.Stat(dest); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Errorf("the mode is %v, %v", info.Mode(), err)
	}
}
