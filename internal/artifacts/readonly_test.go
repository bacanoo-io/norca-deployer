// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package artifacts

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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

// cacheFiles are the files below dir, without the directories.
func cacheFiles(t *testing.T, dir string) (files []string) {
	t.Helper()
	for p := range tree(t, dir) {
		if fi, err := os.Stat(p); err != nil {
			t.Fatal(err)
		} else if !fi.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			files = append(files, filepath.ToSlash(rel))
		}
	}
	slices.Sort(files)
	return files
}

// cacheServer serves a release, the CNI plugins and a program, and counts the
// requests.
type cacheServer struct {
	*httptest.Server
	archive []byte
	tool    []byte
	hits    atomic.Int32
	// serve, when it is set, answers for the archive of the release.
	serve func(w http.ResponseWriter)
}

func newCacheServer(t *testing.T) *cacheServer {
	t.Helper()
	s := &cacheServer{archive: tarGz(t, "norca_1.2.3_linux_amd64/norca", []byte("binary")), tool: tarGz(t, "tool", []byte("tool"))}
	cni := tarGz(t, "bridge", []byte("plugin"))
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		switch filepath.Base(r.URL.Path) {
		case "norca_1.2.3_SHA256SUMS":
			fmt.Fprintf(w, "%s  norca_1.2.3_linux_amd64.tar.gz\n", hexSum(s.archive))
		case "norca_1.2.3_linux_amd64.tar.gz":
			if s.serve != nil {
				s.serve(w)
				return
			}
			w.Write(s.archive)
		case "cni-plugins-linux-amd64-v1.tgz":
			w.Write(cni)
		case "cni-plugins-linux-amd64-v1.tgz.sha256":
			fmt.Fprintln(w, hexSum(cni))
		case "tool.tar.gz":
			w.Write(s.tool)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *cacheServer) plan() *config.DeploymentPlan {
	return &config.DeploymentPlan{
		Release: config.ReleaseConfig{Version: "v1.2.3", Source: config.ReleaseCustomURL, DownloadBaseURL: s.URL},
		CNI:     &config.CNIConfig{Version: "v1", Source: config.ReleaseCustomURL, DownloadBaseURL: s.URL},
	}
}

func (s *cacheServer) resolve(t *testing.T, r *Resolver) (files []*File) {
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
	program := &config.ProgramConfig{Name: "tool", URL: s.URL + "/tool.tar.gz", ChecksumSHA256: hexSum(s.tool), Extract: "tool"}
	prog, err := r.Program(t.Context(), program, "linux", "amd64", LibcGlibc)
	if err != nil {
		t.Fatal(err)
	}
	return []*File{bin, plugins, prog}
}

// workResolver is the resolver of a run that only reads.
func workResolver(t *testing.T, plan *config.DeploymentPlan, cache string) (*Resolver, string) {
	t.Helper()
	r, work := NewResolver(plan, cache), t.TempDir()
	r.UseWorkDir(work)
	return r, work
}

// A run that only reads keeps its downloads in the cache of the plan, so the
// next run and the apply need no download. The files that it uses itself are
// those of its own directory.
func TestResolver_WorkDir(t *testing.T) {
	s := newCacheServer(t)
	plan, cache := s.plan(), filepath.Join(t.TempDir(), "state", "cache")
	r, work := workResolver(t, plan, cache)
	first := s.resolve(t, r)
	for _, f := range first {
		if !strings.HasPrefix(f.Path, work) {
			t.Errorf("%s is not in the directory of the run", f.Path)
		}
	}
	want := []string{"cni/v1/cni-plugins-linux-amd64-v1.tgz", "cni/v1/cni-plugins-linux-amd64-v1.tgz.sha256",
		"norca/1.2.3/norca_1.2.3_SHA256SUMS", "norca/1.2.3/norca_1.2.3_linux_amd64.tar.gz", "programs/" + hexSum(s.tool) + "/download"}
	if got := cacheFiles(t, cache); !slices.Equal(got, want) {
		t.Errorf("the cache has %q, want the downloads %q", got, want)
	}

	// The next run downloads nothing, and leaves the cache as it is. So does an
	// apply.
	before, asked := tree(t, cache), s.hits.Load()
	r, _ = workResolver(t, plan, cache)
	for i, f := range s.resolve(t, r) {
		if f.SHA256 != first[i].SHA256 {
			t.Errorf("%s: %s, want %s", f.Path, f.SHA256, first[i].SHA256)
		}
	}
	if !maps.Equal(before, tree(t, cache)) {
		t.Error("the cache changed")
	}
	s.resolve(t, NewResolver(plan, cache))
	if n := s.hits.Load() - asked; n != 0 {
		t.Errorf("%d requests for files of the cache", n)
	}

	// Checksums and an archive that are wrong in the cache are replaced.
	dir := filepath.Join(cache, "norca", "1.2.3")
	sums, archive := filepath.Join(dir, "norca_1.2.3_SHA256SUMS"), filepath.Join(dir, "norca_1.2.3_linux_amd64.tar.gz")
	if err := errors.Join(os.WriteFile(sums, []byte(strings.Repeat("0", 64)+"  norca_1.2.3_linux_amd64.tar.gz\n"), 0o600),
		os.WriteFile(archive, s.archive[:10], 0o600)); err != nil {
		t.Fatal(err)
	}
	r, _ = workResolver(t, plan, cache)
	s.resolve(t, r)
	if sum, err := FileSHA256(archive); err != nil || sum != hexSum(s.archive) {
		t.Errorf("the archive in the cache: %s, %v", sum, err)
	}
	if sum, err := lookupSum(sums, "norca_1.2.3_linux_amd64.tar.gz"); err != nil || sum != hexSum(s.archive) {
		t.Errorf("the checksums in the cache: %s, %v", sum, err)
	}

	// What comes out of an archive of this machine is no download.
	local := filepath.Join(t.TempDir(), "norca.tar.gz")
	if err := os.WriteFile(local, s.archive, 0o600); err != nil {
		t.Fatal(err)
	}
	before = tree(t, cache)
	plan.Release = config.ReleaseConfig{Source: config.ReleaseLocalPath, LocalBinaryPath: local}
	r, _ = workResolver(t, plan, cache)
	s.resolve(t, r)
	if !maps.Equal(before, tree(t, cache)) {
		t.Error("the cache changed for a local archive")
	}
}

// A download that is cut, or that is another file than the one that is meant,
// leaves nothing in the cache of the plan.
func TestResolver_WorkDirBadDownload(t *testing.T) {
	for name, serve := range map[string]func(s *cacheServer, w http.ResponseWriter){
		"cut": func(s *cacheServer, w http.ResponseWriter) {
			w.Header().Set("Content-Length", strconv.Itoa(len(s.archive)))
			w.Write(s.archive[:len(s.archive)/2])
		},
		"another file": func(s *cacheServer, w http.ResponseWriter) { w.Write(s.tool) },
	} {
		t.Run(name, func(t *testing.T) {
			s, cache := newCacheServer(t), filepath.Join(t.TempDir(), "cache")
			s.serve = func(w http.ResponseWriter) { serve(s, w) }
			r, _ := workResolver(t, s.plan(), cache)
			r.SetLog(io.Discard)
			r.retryDelay = 0
			if _, err := r.NorcaBinary(t.Context(), "linux", "amd64", LibcGlibc); err == nil {
				t.Fatal("no error")
			}
			if got := cacheFiles(t, cache); !slices.Equal(got, []string{"norca/1.2.3/norca_1.2.3_SHA256SUMS"}) {
				t.Errorf("the cache has %q", got)
			}
		})
	}
}

// Without the right to write there the run works in its own directory.
func TestResolver_WorkDirWithoutCache(t *testing.T) {
	s := newCacheServer(t)
	// A file where the directory should be refuses every user, root too.
	cache := filepath.Join(t.TempDir(), "cache")
	if err := os.WriteFile(cache, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r, _ := workResolver(t, s.plan(), cache)
	s.resolve(t, r)
}
