// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package artifacts

import (
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// tree is what a directory holds, with the time of each entry.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	res := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := os.Lstat(path) // d.Info has the time of a directory late on Windows
		if err != nil {
			return err
		}
		res[path] = fmt.Sprint(fi.Size(), fi.Mode(), fi.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// A run that only reads uses the files of the cache, and puts what it needs
// more into its own directory.
func TestResolver_WorkDir(t *testing.T) {
	archive, cni := tarGz(t, "norca_1.2.3_linux_amd64/norca", []byte("binary")), tarGz(t, "bridge", []byte("plugin"))
	tool := tarGz(t, "tool", []byte("tool"))
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch filepath.Base(r.URL.Path) {
		case "norca_1.2.3_SHA256SUMS":
			fmt.Fprintf(w, "%s  norca_1.2.3_linux_amd64.tar.gz\n", hexSum(archive))
		case "norca_1.2.3_linux_amd64.tar.gz":
			w.Write(archive)
		case "cni-plugins-linux-amd64-v1.tgz":
			w.Write(cni)
		case "cni-plugins-linux-amd64-v1.tgz.sha256":
			fmt.Fprintln(w, hexSum(cni))
		case "tool.tar.gz":
			w.Write(tool)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	plan := &config.DeploymentPlan{
		Release: config.ReleaseConfig{Version: "v1.2.3", Source: config.ReleaseCustomURL, DownloadBaseURL: srv.URL},
		CNI:     &config.CNIConfig{Version: "v1", Source: config.ReleaseCustomURL, DownloadBaseURL: srv.URL},
	}
	program := &config.ProgramConfig{Name: "tool", URL: srv.URL + "/tool.tar.gz", ChecksumSHA256: hexSum(tool), Extract: "tool"}
	resolve := func(r *Resolver) (files []*File) {
		t.Helper()
		r.SetLog(io.Discard)
		bin, err := r.NorcaBinary(t.Context(), "linux", "amd64", LibcGlibc)
		if err != nil {
			t.Fatal(err)
		}
		plugins, err := r.CNIArchive(t.Context(), "amd64")
		if err != nil {
			t.Fatal(err)
		}
		prog, err := r.Program(t.Context(), program, "linux", "amd64", LibcGlibc)
		if err != nil {
			t.Fatal(err)
		}
		return []*File{bin, plugins, prog}
	}

	// Nothing is in the cache, whose directory is not made.
	cache, work := filepath.Join(t.TempDir(), "cache"), t.TempDir()
	r := NewResolver(plan, cache)
	r.UseWorkDir(work)
	first := resolve(r)
	if _, err := os.Stat(cache); err == nil {
		t.Error("the cache was made")
	}
	for _, f := range first {
		if !strings.HasPrefix(f.Path, work) {
			t.Errorf("%s is not in the directory of the run", f.Path)
		}
	}

	// A cache that an apply filled: no download, and it stays as it is.
	resolve(NewResolver(plan, cache))
	before, asked := tree(t, cache), hits.Load()
	r = NewResolver(plan, cache)
	r.UseWorkDir(t.TempDir())
	for i, f := range resolve(r) {
		if f.SHA256 != first[i].SHA256 {
			t.Errorf("%s: %s, want %s", f.Path, f.SHA256, first[i].SHA256)
		}
	}
	if n := hits.Load() - asked; n != 0 {
		t.Errorf("%d requests for files of the cache", n)
	}
	if !maps.Equal(before, tree(t, cache)) {
		t.Error("the cache changed")
	}

	// Old checksums in the cache are read again, and stay there.
	sums := filepath.Join(cache, "norca", "1.2.3", "norca_1.2.3_SHA256SUMS")
	if err := os.WriteFile(sums, []byte(strings.Repeat("0", 64)+"  norca_1.2.3_linux_amd64.tar.gz\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before = tree(t, cache)
	r = NewResolver(plan, cache)
	r.UseWorkDir(t.TempDir())
	resolve(r)
	if !maps.Equal(before, tree(t, cache)) {
		t.Error("the cache with old checksums changed")
	}

	// The file of an archive of this machine is taken out in the directory too.
	local := filepath.Join(t.TempDir(), "norca.tar.gz")
	if err := os.WriteFile(local, archive, 0o600); err != nil {
		t.Fatal(err)
	}
	plan.Release = config.ReleaseConfig{Source: config.ReleaseLocalPath, LocalBinaryPath: local}
	r = NewResolver(plan, cache)
	r.UseWorkDir(t.TempDir())
	resolve(r)
	if !maps.Equal(before, tree(t, cache)) {
		t.Error("the cache changed for a local archive")
	}
}
