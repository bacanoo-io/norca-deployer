// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package artifacts

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// entry is an entry of an archive of a test.
type entry struct {
	name, content string
	link          string // a symbolic link to it
}

func tarEntries(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0755, Size: int64(len(e.content)), Typeflag: tar.TypeReg}
		if e.link != "" {
			h = &tar.Header{Name: e.name, Mode: 0777, Linkname: e.link, Typeflag: tar.TypeSymlink}
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.content)); err != nil {
			t.Fatal(err)
		}
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func zipEntries(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		h.SetMode(0755)
		content := e.content
		if e.link != "" {
			h.SetMode(fs.ModeSymlink | 0777)
			content = e.link
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	zw.Close()
	return buf.Bytes()
}

// programResolver is a resolver that trusts the certificate of srv and
// writes its reports into the buffer.
func programResolver(t *testing.T, srv *httptest.Server) (*Resolver, *bytes.Buffer) {
	t.Helper()
	r := quickResolver(&config.DeploymentPlan{}, t.TempDir())
	log := &bytes.Buffer{}
	r.SetLog(log)
	if srv != nil {
		r.client = srv.Client()
	}
	return r, log
}

func tlsServer(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func serve(content []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(content) }
}

// cachedFiles are the files below the cache directory of r.
func cachedFiles(t *testing.T, r *Resolver) []string {
	t.Helper()
	var res []string
	err := filepath.WalkDir(r.cacheDir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			res = append(res, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func wantContent(t *testing.T, f *File, content string) {
	t.Helper()
	data, err := os.ReadFile(f.Path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != content || f.SHA256 != hexSum([]byte(content)) {
		t.Fatalf("got %q with the digest %s, want %q", data, f.SHA256, content)
	}
}

// Ten nodes need one download, also after an answer 503, and a later apply
// needs none.
func TestProgram_DownloadOnce(t *testing.T) {
	var hits atomic.Int32
	srv := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		serve([]byte("program"))(w, r)
	})
	r, _ := programResolver(t, srv)
	p := &config.ProgramConfig{Name: "tool", URL: srv.URL + "/tool-{os}-{arch}", ChecksumSHA256: hexSum([]byte("program"))}
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() {
			// Alpine nodes share the file, since the url has no {musl}.
			f, err := r.Program(t.Context(), p, "linux", "amd64", []string{LibcGlibc, LibcMusl}[i%2])
			if err != nil {
				t.Error(err)
				return
			}
			wantContent(t, f, "program")
		})
	}
	wg.Wait()
	if hits.Load() != 2 {
		t.Fatalf("%d requests, want the one that failed and one more", hits.Load())
	}
	later := quickResolver(r.plan, r.cacheDir)
	later.client = srv.Client()
	if _, err := later.Program(t.Context(), p, "linux", "amd64", LibcGlibc); err != nil || hits.Load() != 2 {
		t.Fatalf("the next apply: %v, %d requests", err, hits.Load())
	}
}

// A damaged file of the cache is downloaded again.
func TestProgram_DamagedCache(t *testing.T) {
	srv := tlsServer(t, serve([]byte("program")))
	r, _ := programResolver(t, srv)
	p := &config.ProgramConfig{Name: "tool", URL: srv.URL + "/tool", ChecksumSHA256: hexSum([]byte("program"))}
	f, err := r.Program(t.Context(), p, "linux", "amd64", LibcGlibc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.Path, []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	later := quickResolver(r.plan, r.cacheDir)
	later.client = srv.Client()
	if f, err = later.Program(t.Context(), p, "linux", "amd64", LibcGlibc); err != nil {
		t.Fatal(err)
	}
	wantContent(t, f, "program")
}

// Nothing of a download that is not the wanted file stays in the cache.
func TestProgram_RefusedDownload(t *testing.T) {
	var target string
	tests := []struct {
		name    string
		handler http.HandlerFunc
		want    string
	}{
		{"another digest", serve([]byte("other")), "does not match the expected"},
		{"too large", serve(bytes.Repeat([]byte("x"), 101)), "is larger than 100 bytes"},
		{"too large without a length", func(w http.ResponseWriter, _ *http.Request) {
			for range 101 {
				_, _ = w.Write([]byte("x"))
				w.(http.Flusher).Flush()
			}
		}, "is larger than 100 bytes"},
		{"not there", http.NotFound, "HTTP 404"},
		{"a redirect without https", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target+"/tool?token=hunter2", http.StatusFound)
		}, "without https"},
		{"redirects without end", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/tool?token=hunter2", http.StatusFound)
		}, "more than 10 redirects"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var plain atomic.Int32
			open := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				plain.Add(1)
				_, _ = w.Write([]byte("program"))
			}))
			defer open.Close()
			target = open.URL
			var hits atomic.Int32
			srv := tlsServer(t, func(w http.ResponseWriter, r *http.Request) { hits.Add(1); tt.handler(w, r) })
			r, log := programResolver(t, srv)
			r.maxBytes = 100
			p := &config.ProgramConfig{Name: "tool", URL: srv.URL + "/tool", ChecksumSHA256: hexSum([]byte("program")),
				Auth: &config.RepositoryAuth{Username: "me", Password: "hunter2"}}
			_, err := r.Program(t.Context(), p, "linux", "amd64", LibcGlibc)
			if err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "programs[tool]") {
				t.Fatalf("got %v, want an error with %q", err, tt.want)
			}
			if text := err.Error() + log.String(); strings.Contains(text, "hunter2") {
				t.Errorf("a secret is in the report: %s", text)
			}
			if files := cachedFiles(t, r); len(files) != 0 {
				t.Errorf("the cache has %v", files)
			}
			if plain.Load() != 0 {
				t.Error("the file was asked for without https")
			}
			if max := int32(11); hits.Load() > max {
				t.Errorf("%d requests: the failure stays, so there is no second try", hits.Load())
			}
		})
	}
}

// The credentials go to the host of the url only: not to another host, a
// subdomain or another port that it redirects to. The query, which can have a
// token, is in no report and not in the Referer.
func TestProgram_AuthOnlyForItsHost(t *testing.T) {
	for _, tt := range []struct {
		name, to string
		auth     bool
	}{
		{"same host", "https://example.com/file?sig=hunter2", true},
		{"same host with the port", "https://EXAMPLE.com:443/file?sig=hunter2", true},
		{"another host", "https://example.org/file?sig=hunter2", false},
		{"a subdomain", "https://files.example.com/file?sig=hunter2", false},
		{"another port", "https://example.com:8443/file?sig=hunter2", false},
	} {
		for _, status := range []int{http.StatusOK, http.StatusForbidden, 0} {
			t.Run(tt.name+" "+http.StatusText(status), func(t *testing.T) {
				var first, second *http.Request
				srv := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/tool" {
						first = r
						http.Redirect(w, r, tt.to, http.StatusFound)
						return
					}
					second = r
					switch status {
					case 0: // the connection breaks
						panic(http.ErrAbortHandler)
					case http.StatusOK:
						_, _ = w.Write([]byte("program"))
					default:
						w.WriteHeader(status)
					}
				})
				r, log := programResolver(t, srv)
				tr := srv.Client().Transport.(*http.Transport).Clone()
				tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
				}
				tr.TLSClientConfig.ServerName = "example.com"
				r.client = &http.Client{Transport: tr}
				p := &config.ProgramConfig{Name: "tool", URL: "https://example.com/tool?key=hunter2", ChecksumSHA256: hexSum([]byte("program")),
					Auth: &config.RepositoryAuth{Username: "me", Password: "hunter2"}}
				_, err := r.Program(t.Context(), p, "linux", "amd64", LibcGlibc)
				if (err == nil) != (status == http.StatusOK) {
					t.Fatalf("got %v", err)
				}
				if first == nil || second == nil {
					t.Fatalf("not both requests came: %v", err)
				}
				if user, password, _ := first.BasicAuth(); user != "me" || password != "hunter2" {
					t.Error("the first request has no credentials")
				}
				if _, _, ok := second.BasicAuth(); ok != tt.auth {
					t.Errorf("credentials after the redirect: %v, want %v", ok, tt.auth)
				}
				if ref := second.Header.Get("Referer"); ref != "" {
					t.Errorf("Referer %q", ref)
				}
				text := log.String()
				if err != nil {
					text += err.Error()
				}
				if strings.Contains(text, "hunter2") {
					t.Errorf("a secret is in the report: %s", text)
				}
				if !strings.Contains(text, "https://example.com/tool") {
					t.Errorf("the report does not name the url: %s", text)
				}
			})
		}
	}
}

func TestProgram_Extract(t *testing.T) {
	files := []entry{{name: "tool-1.0/README", content: "read"}, {name: "tool-1.0/bin/tool", content: "program"}}
	for _, tt := range []struct {
		name, extract, goos string
		entries             []entry
		content, want       string
	}{
		{name: "by the name", extract: "tool", entries: files, content: "program"},
		{name: "by the end of the path", extract: "bin/tool", entries: files, content: "program"},
		{name: "by the whole path", extract: "tool-1.0/bin/tool", entries: files, content: "program"},
		{name: "a name with a dot before it", extract: "tool", entries: []entry{{name: "./tool", content: "program"}}, content: "program"},
		{name: "not there", extract: "other", entries: files, want: "the archive has no file other"},
		{name: "a part of a name", extract: "ool", entries: files, want: "the archive has no file ool"},
		{name: "a link", extract: "tool", entries: []entry{{name: "tool", link: "/etc/shadow"}}, want: "the archive has no file tool"},
		{name: "two files", extract: "tool", entries: append([]entry{{name: "doc/tool", content: "x"}}, files...), want: "give more of the path"},
		{name: "the same file twice", extract: "tool", entries: []entry{{name: "tool", content: "x"}, {name: "tool", content: "y"}}, want: "give more of the path"},
		{name: "a path out of the archive", extract: "tool", entries: []entry{{name: "../../../tool", content: "program"}}, content: "program"},
		{name: "too large", extract: "tool", entries: []entry{{name: "tool", content: strings.Repeat("x", 5000)}}, want: "is larger than 4000 bytes"},
		{name: "exe on Windows", extract: "tool", goos: "windows", entries: []entry{{name: "bin/tool.exe", content: "program"}}, content: "program"},
		// An archive for several systems.
		{name: "exe first on Windows", extract: "tool", goos: "windows",
			entries: []entry{{name: "bin/tool", content: "x"}, {name: "bin/tool.exe", content: "program"}}, content: "program"},
		{name: "without exe on Windows", extract: "tool", goos: "windows",
			entries: []entry{{name: "bin/tool", content: "program"}}, content: "program"},
		{name: "exe given on Windows", extract: "tool.exe", goos: "windows",
			entries: []entry{{name: "bin/tool", content: "x"}, {name: "bin/tool.exe", content: "program"}}, content: "program"},
		{name: "two exe on Windows", extract: "tool", goos: "windows",
			entries: []entry{{name: "a/tool.exe", content: "x"}, {name: "b/tool.exe", content: "y"}, {name: "tool", content: "z"}}, want: "give more of the path"},
		{name: "exe on Linux", extract: "tool", entries: []entry{{name: "bin/tool.exe", content: "x"}}, want: "the archive has no file tool"},
	} {
		for ext, pack := range map[string]func(*testing.T, ...entry) []byte{".tar.gz": tarEntries, ".tgz": tarEntries, ".zip": zipEntries} {
			t.Run(tt.name+ext, func(t *testing.T) {
				archive := pack(t, tt.entries...)
				srv := tlsServer(t, serve(archive))
				r, _ := programResolver(t, srv)
				r.maxBytes = 4000
				goos := "linux"
				if tt.goos != "" {
					goos = tt.goos
				}
				p := &config.ProgramConfig{Name: "tool", URL: srv.URL + "/tool" + ext + "?v=1", Extract: tt.extract, ChecksumSHA256: hexSum(archive)}
				f, err := r.Program(t.Context(), p, goos, "amd64", LibcGlibc)
				if tt.want != "" {
					if err == nil || !strings.Contains(err.Error(), tt.want) {
						t.Fatalf("got %v, want an error with %q", err, tt.want)
					}
				} else {
					if err != nil {
						t.Fatal(err)
					}
					wantContent(t, f, tt.content)
				}
				for _, file := range cachedFiles(t, r) {
					if strings.HasSuffix(file, ".part") {
						t.Errorf("%s is left", file)
					}
				}
			})
		}
	}
}

// One archive with the program of both systems gives each its own file, in
// both orders of the nodes.
func TestProgram_ExtractForBothSystems(t *testing.T) {
	archive := tarEntries(t, entry{name: "tool", content: "linux"}, entry{name: "tool.exe", content: "windows"})
	srv := tlsServer(t, serve(archive))
	for _, order := range [][]string{{"linux", "windows"}, {"windows", "linux"}} {
		r, _ := programResolver(t, srv)
		p := &config.ProgramConfig{Name: "tool", URL: srv.URL + "/tool.tar.gz", Extract: "tool", ChecksumSHA256: hexSum(archive)}
		for _, goos := range order {
			f, err := r.Program(t.Context(), p, goos, "amd64", LibcGlibc)
			if err != nil {
				t.Fatal(err)
			}
			wantContent(t, f, goos)
		}
	}
}

// The files before the wanted one cannot inflate without bound either.
func TestProgram_LargeArchive(t *testing.T) {
	archive := tarEntries(t, entry{name: "zeros", content: strings.Repeat("\x00", 100_000)}, entry{name: "tool", content: "program"})
	srv := tlsServer(t, serve(archive))
	r, _ := programResolver(t, srv)
	r.maxBytes = 10_000
	p := &config.ProgramConfig{Name: "tool", URL: srv.URL + "/tool.tgz", Extract: "tool", ChecksumSHA256: hexSum(archive)}
	if _, err := r.Program(t.Context(), p, "linux", "amd64", LibcGlibc); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("got %v", err)
	}
}

func TestProgram_LocalFile(t *testing.T) {
	dir := t.TempDir()
	archive := tarEntries(t, entry{name: "bin/tool", content: "packed"})
	for name, content := range map[string][]byte{
		"tool-linux-amd64": []byte("glibc"), "tool-linux-amd64_musl": []byte("musl"), "plain": []byte("plain"), "tool.tar.gz": archive,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name          string
		program       config.ProgramConfig
		libc          string
		content, want string
	}{
		{name: "plain", program: config.ProgramConfig{File: "plain"}, libc: LibcGlibc, content: "plain"},
		{name: "with its digest", program: config.ProgramConfig{File: "plain", ChecksumSHA256: strings.ToUpper(hexSum([]byte("plain")))},
			libc: LibcGlibc, content: "plain"},
		{name: "wrong digest", program: config.ProgramConfig{File: "plain", ChecksumSHA256: hexSum([]byte("x"))}, libc: LibcGlibc,
			want: "does not match the expected"},
		{name: "not there", program: config.ProgramConfig{File: "missing"}, libc: LibcGlibc, want: "missing"},
		{name: "archive", program: config.ProgramConfig{File: "tool.tar.gz", Extract: "tool"}, libc: LibcGlibc, content: "packed"},
		{name: "glibc", program: config.ProgramConfig{File: "tool-{os}-{arch}{musl}"}, libc: LibcGlibc, content: "glibc"},
		{name: "musl", program: config.ProgramConfig{File: "tool-{os}-{arch}{musl}"}, libc: LibcMusl, content: "musl"},
		{name: "no musl in the name", program: config.ProgramConfig{File: "tool-{os}-{arch}"}, libc: LibcMusl, content: "glibc"},
		{name: "no digest for musl", program: config.ProgramConfig{File: "tool-{os}-{arch}{musl}",
			ChecksumsSHA256: map[string]string{"linux_amd64": hexSum([]byte("glibc"))}}, libc: LibcMusl, want: "no digest for linux_amd64_musl"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, _ := programResolver(t, nil)
			tt.program.Name, tt.program.File = "tool", filepath.Join(dir, tt.program.File)
			f, err := r.Program(t.Context(), &tt.program, "linux", "amd64", tt.libc)
			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("got %v, want an error with %q", err, tt.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			wantContent(t, f, tt.content)
		})
	}
}

// With {musl} the glibc and the Alpine nodes need two files, so one digest
// cannot be that of both.
func TestProgram_OneDigestForTwoFiles(t *testing.T) {
	srv := tlsServer(t, serve([]byte("program")))
	r, _ := programResolver(t, srv)
	p := &config.ProgramConfig{Name: "tool", URL: srv.URL + "/tool{musl}", ChecksumSHA256: hexSum([]byte("program"))}
	if _, err := r.Program(t.Context(), p, "linux", "amd64", LibcGlibc); err != nil {
		t.Fatal(err)
	}
	_, err := r.Program(t.Context(), p, "linux", "amd64", LibcMusl)
	if err == nil || !strings.Contains(err.Error(), "give checksums_sha256") || !strings.Contains(err.Error(), "linux_amd64_musl") {
		t.Fatalf("got %v", err)
	}
}
