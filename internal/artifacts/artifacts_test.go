// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package artifacts

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

func tarGz(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: name, Mode: 0755, Size: int64(len(content)), Typeflag: tar.TypeReg})
	tw.Write(content)
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func hexSum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestOfficialReleaseVerifiedAndCached(t *testing.T) {
	archive := tarGz(t, "norca_1.2.3_linux_amd64/norca", []byte("binary"))
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/v1.2.3/norca_1.2.3_SHA256SUMS":
			fmt.Fprintf(w, "%s  norca_1.2.3_linux_amd64.tar.gz\n", hexSum(archive))
		case "/v1.2.3/norca_1.2.3_linux_amd64.tar.gz":
			w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	plan := &config.DeploymentPlan{Release: config.ReleaseConfig{Version: "v1.2.3", Source: config.ReleaseCustomURL, DownloadBaseURL: srv.URL}}
	cache := t.TempDir()
	f, err := NewResolver(plan, cache).NorcaBinary(t.Context(), "linux", "amd64", LibcGlibc)
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(f.Path); string(data) != "binary" || f.SHA256 != hexSum([]byte("binary")) {
		t.Fatalf("extracted %q (%s)", data, f.SHA256)
	}

	// A second resolver reuses the cached archive and the cached sums file:
	// it asks the server nothing.
	before := hits.Load()
	if _, err := NewResolver(plan, cache).NorcaBinary(t.Context(), "linux", "amd64", LibcGlibc); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != before {
		t.Fatalf("cached files downloaded again (%d requests)", hits.Load()-before)
	}
}

// cniServer serves the CNI archive v1.9.1 of amd64 and its .sha256 file;
// fail, when set, answers a request instead (true: handled).
func cniServer(t *testing.T, archive []byte, hits *atomic.Int32, fail func(w http.ResponseWriter, r *http.Request) bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if fail != nil && fail(w, r) {
			return
		}
		switch r.URL.Path {
		case "/v1.9.1/cni-plugins-linux-amd64-v1.9.1.tgz.sha256":
			fmt.Fprintf(w, "%s  cni-plugins-linux-amd64-v1.9.1.tgz\n", hexSum(archive))
		case "/v1.9.1/cni-plugins-linux-amd64-v1.9.1.tgz":
			w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func cniPlan(url string) *config.DeploymentPlan {
	return &config.DeploymentPlan{CNI: &config.CNIConfig{Version: "v1.9.1", Source: config.ReleaseOfficial, DownloadBaseURL: url}}
}

func quickResolver(plan *config.DeploymentPlan, cache string) *Resolver {
	r := NewResolver(plan, cache)
	r.retryDelay = time.Millisecond
	r.SetLog(io.Discard)
	return r
}

// A 504 of the release server (GitHub had one) is tried again.
func TestDownloadRetriesPassingFailures(t *testing.T) {
	archive := []byte("cni")
	var hits, failed atomic.Int32
	srv := cniServer(t, archive, &hits, func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, ".sha256") && failed.Add(1) <= 2 {
			http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
			return true
		}
		return false
	})
	f, err := quickResolver(cniPlan(srv.URL), t.TempDir()).CNIArchive(t.Context(), "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if f.SHA256 != hexSum(archive) || failed.Load() != 3 {
		t.Fatalf("digest %s after %d requests of the sums", f.SHA256, failed.Load())
	}
}

// A failure that stays is reported after the attempts, and a 404 at once.
func TestDownloadGivesUp(t *testing.T) {
	var hits atomic.Int32
	srv := cniServer(t, []byte("cni"), &hits, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
		} else {
			http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
		}
		return true
	})
	_, err := quickResolver(cniPlan(srv.URL), t.TempDir()).CNIArchive(t.Context(), "amd64")
	if err == nil || !strings.Contains(err.Error(), "504") || hits.Load() != downloadAttempts {
		t.Fatalf("after %d requests: %v", hits.Load(), err)
	}

	hits.Store(0)
	r := quickResolver(cniPlan(srv.URL), t.TempDir())
	if _, err := r.download(t.Context(), srv.URL+"/missing", filepath.Join(t.TempDir(), "f"), ""); err == nil || hits.Load() != 1 {
		t.Fatalf("a 404 after %d requests: %v", hits.Load(), err)
	}
}

// With the archive and its sums in the cache, an apply works while the
// release server is down.
func TestCachedSumsNeedNoServer(t *testing.T) {
	archive := []byte("cni")
	var hits atomic.Int32
	var down atomic.Bool
	srv := cniServer(t, archive, &hits, func(w http.ResponseWriter, r *http.Request) bool {
		if down.Load() {
			http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
			return true
		}
		return false
	})
	cache := t.TempDir()
	if _, err := quickResolver(cniPlan(srv.URL), cache).CNIArchive(t.Context(), "amd64"); err != nil {
		t.Fatal(err)
	}
	down.Store(true)
	hits.Store(0)
	f, err := quickResolver(cniPlan(srv.URL), cache).CNIArchive(t.Context(), "amd64")
	if err != nil || f.SHA256 != hexSum(archive) || hits.Load() != 0 {
		t.Fatalf("with the server down: %v, %d requests", err, hits.Load())
	}
}

// A cached sums file that no longer matches the archive (a release
// republished under its version) is downloaded once more.
func TestStaleCachedSumsDownloadedAgain(t *testing.T) {
	archive := []byte("new archive")
	var hits atomic.Int32
	srv := cniServer(t, archive, &hits, nil)
	cache := t.TempDir()
	dir := filepath.Join(cache, "cni", "v1.9.1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := fmt.Sprintf("%s  cni-plugins-linux-amd64-v1.9.1.tgz\n", hexSum([]byte("old archive")))
	if err := os.WriteFile(filepath.Join(dir, "cni-plugins-linux-amd64-v1.9.1.tgz.sha256"), []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := quickResolver(cniPlan(srv.URL), cache).CNIArchive(t.Context(), "amd64")
	if err != nil || f.SHA256 != hexSum(archive) {
		t.Fatalf("%v (%v)", f, err)
	}
}

// Two nodes of different platforms resolve their archives at the same time:
// the one checksum file of the release is downloaded once, not twice into
// the same .part file (review 2026-11-28 S8.3: "The process cannot access
// the file because it is being used by another process" on Windows).
func TestConcurrentPlatformsShareTheSumsDownload(t *testing.T) {
	archives := map[string][]byte{
		"norca_1.2.3_linux_amd64.tar.gz": tarGz(t, "norca_1.2.3_linux_amd64/norca", []byte("amd64")),
		"norca_1.2.3_linux_arm64.tar.gz": tarGz(t, "norca_1.2.3_linux_arm64/norca", []byte("arm64")),
	}
	var sumsHits atomic.Int32
	second := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1.2.3/norca_1.2.3_SHA256SUMS" {
			if sumsHits.Add(1) == 2 {
				close(second)
			}
			// Hold the first answer until a second request comes (or a
			// while), so that two downloads would overlap.
			select {
			case <-second:
			case <-time.After(500 * time.Millisecond):
			}
			for name, data := range archives {
				fmt.Fprintf(w, "%s  %s\n", hexSum(data), name)
				w.(http.Flusher).Flush()
				time.Sleep(20 * time.Millisecond)
			}
			return
		}
		if data, ok := archives[strings.TrimPrefix(r.URL.Path, "/v1.2.3/")]; ok {
			w.Write(data)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	plan := &config.DeploymentPlan{Release: config.ReleaseConfig{Version: "v1.2.3", Source: config.ReleaseCustomURL, DownloadBaseURL: srv.URL}}
	res := quickResolver(plan, t.TempDir())

	errs := make(chan error, 2)
	for _, arch := range []string{"amd64", "arm64"} {
		go func() {
			f, err := res.NorcaBinary(t.Context(), "linux", arch, LibcGlibc)
			if err == nil && f.SHA256 != hexSum([]byte(arch)) {
				err = fmt.Errorf("%s: the binary of another platform", arch)
			}
			errs <- err
		}()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if n := sumsHits.Load(); n != 1 {
		t.Errorf("the checksum file was downloaded %d times, want once", n)
	}
}

func TestLookupSum(t *testing.T) {
	a, b := hexSum([]byte("a")), hexSum([]byte("b"))
	tests := []struct {
		name    string
		content string
		file    string
		want    string // "" means an error
	}{
		{"two spaces", a + "  a.tgz\n" + b + "  b.tgz\n", "b.tgz", b},
		{"binary mode", a + " *a.tgz\n", "a.tgz", a},
		{"tabs", a + "\ta.tgz\n" + b + "\tb.tgz\n", "b.tgz", b},
		{"upper case digest", strings.ToUpper(a) + "  a.tgz\n", "a.tgz", a},
		{"only a digest", a + "\n", "anything.tgz", a},
		{"not listed", a + "  a.tgz\n" + b + "  b.tgz\n", "c.tgz", ""},
		// review 2026-11-28 S8.7: a tab-separated line passed for the file
		// with only a digest, and the first digest came back for any name.
		{"not listed, tabs", a + "\ta.tgz\n" + b + "\tb.tgz\n", "c.tgz", ""},
		{"not listed, one tab line", a + "\ta.tgz\n", "c.tgz", ""},
		{"two bare digests", a + "\n" + b + "\n", "a.tgz", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "SHA256SUMS")
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := lookupSum(path, tt.file)
			switch {
			case tt.want == "" && err == nil:
				t.Fatalf("got %s, want an error", got)
			case tt.want == "" && !strings.Contains(err.Error(), "has no checksum for "+tt.file):
				t.Fatalf("err = %v", err)
			case tt.want != "" && (err != nil || got != tt.want):
				t.Fatalf("got %q, %v; want %s", got, err, tt.want)
			}
		})
	}
}

// releaseServer serves the archives of release v1.2.3 and its SHA256SUMS;
// sumsHits counts the requests of the SHA256SUMS.
func releaseServer(t *testing.T, archives map[string][]byte, sumsHits *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1.2.3/norca_1.2.3_SHA256SUMS" {
			sumsHits.Add(1)
			for name, data := range archives {
				fmt.Fprintf(w, "%s  %s\n", hexSum(data), name)
			}
			return
		}
		if data, ok := archives[strings.TrimPrefix(r.URL.Path, "/v1.2.3/")]; ok {
			w.Write(data)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// release.checksums_sha256 gives the digest of each platform's archive by
// the name of the platform in the archive names; a platform it lacks is
// checked with the SHA256SUMS of the release (review 2026-11-28 S3).
func TestReleaseChecksumsPerPlatform(t *testing.T) {
	archives := map[string][]byte{
		"norca_1.2.3_linux_amd64.tar.gz":      []byte("amd64"),
		"norca_1.2.3_linux_amd64_musl.tar.gz": []byte("amd64 musl"),
		"norca_1.2.3_linux_arm64.tar.gz":      []byte("arm64"),
	}
	var sumsHits atomic.Int32
	srv := releaseServer(t, archives, &sumsHits)
	plan := &config.DeploymentPlan{Release: config.ReleaseConfig{
		Version: "v1.2.3", Source: config.ReleaseCustomURL, DownloadBaseURL: srv.URL,
		ChecksumsSHA256: map[string]string{
			"linux_amd64":      strings.ToUpper(hexSum([]byte("amd64"))),
			"linux_amd64_musl": hexSum([]byte("amd64 musl")),
		},
	}}
	res := quickResolver(plan, t.TempDir())
	for _, tc := range []struct{ arch, libc, archive string }{
		{"amd64", LibcGlibc, "norca_1.2.3_linux_amd64.tar.gz"},
		{"amd64", LibcMusl, "norca_1.2.3_linux_amd64_musl.tar.gz"},
	} {
		d, err := res.ReleaseDownload(t.Context(), "linux", tc.arch, tc.libc)
		if err != nil || d.SHA256 != hexSum(archives[tc.archive]) {
			t.Fatalf("%s: %+v, %v", tc.archive, d, err)
		}
	}
	if n := sumsHits.Load(); n != 0 {
		t.Fatalf("the SHA256SUMS was downloaded %d times for platforms with a digest in the plan", n)
	}
	d, err := res.ReleaseDownload(t.Context(), "linux", "arm64", LibcGlibc)
	if err != nil || d.SHA256 != hexSum(archives["norca_1.2.3_linux_arm64.tar.gz"]) || sumsHits.Load() != 1 {
		t.Fatalf("a platform without a digest in the plan: %+v, %v (%d SHA256SUMS requests)", d, err, sumsHits.Load())
	}

	// The digest of the plan is the one checked.
	plan.Release.ChecksumsSHA256["linux_amd64"] = strings.Repeat("0", 64)
	if _, err := quickResolver(plan, t.TempDir()).ReleaseDownload(t.Context(), "linux", "amd64", LibcGlibc); err != nil {
		t.Fatal(err)
	}
	if d, _ := quickResolver(plan, t.TempDir()).ReleaseDownload(t.Context(), "linux", "amd64", LibcGlibc); d.SHA256 != strings.Repeat("0", 64) {
		t.Fatalf("digest %s, want the one of the plan", d.SHA256)
	}
}

// release.checksum_sha256 is the digest of one archive: a plan that needs a
// second platform gets an error that names the map, not a check of the
// second archive against the first one's digest (review 2026-11-28 S3).
func TestReleaseChecksumScalarIsForOnePlatform(t *testing.T) {
	archives := map[string][]byte{
		"norca_1.2.3_linux_amd64.tar.gz":      []byte("amd64"),
		"norca_1.2.3_linux_amd64_musl.tar.gz": []byte("amd64 musl"),
	}
	var sumsHits atomic.Int32
	srv := releaseServer(t, archives, &sumsHits)
	plan := &config.DeploymentPlan{Release: config.ReleaseConfig{
		Version: "v1.2.3", Source: config.ReleaseCustomURL, DownloadBaseURL: srv.URL,
		ChecksumSHA256: hexSum([]byte("amd64")),
	}}
	res := quickResolver(plan, t.TempDir())
	for range 2 {
		if d, err := res.ReleaseDownload(t.Context(), "linux", "amd64", LibcGlibc); err != nil || d.SHA256 != hexSum([]byte("amd64")) {
			t.Fatalf("the one platform: %+v, %v", d, err)
		}
	}
	d, err := res.ReleaseDownload(t.Context(), "linux", "amd64", LibcMusl)
	if err == nil {
		t.Fatalf("a second platform got %s", d.SHA256)
	}
	for _, want := range []string{"release.checksum_sha256", "release.checksums_sha256", "linux_amd64", "linux_amd64_musl"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not name %s: %v", want, err)
		}
	}
}

// The same for the CNI plugins, whose archives differ by architecture.
func TestCNIChecksums(t *testing.T) {
	archives := map[string][]byte{"amd64": []byte("cni amd64"), "arm64": []byte("cni arm64")}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for arch, data := range archives {
			name := "cni-plugins-linux-" + arch + "-v1.9.1.tgz"
			switch r.URL.Path {
			case "/v1.9.1/" + name:
				w.Write(data)
				return
			case "/v1.9.1/" + name + ".sha256":
				fmt.Fprintf(w, "%s  %s\n", hexSum(data), name)
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	plan := cniPlan(srv.URL)
	plan.CNI.ChecksumsSHA256 = map[string]string{"linux_arm64": hexSum(archives["arm64"])}
	res := quickResolver(plan, t.TempDir())
	for _, arch := range []string{"amd64", "arm64"} {
		if d, err := res.CNIDownload(t.Context(), arch); err != nil || d.SHA256 != hexSum(archives[arch]) {
			t.Fatalf("%s: %+v, %v", arch, d, err)
		}
	}

	plan = cniPlan(srv.URL)
	plan.CNI.ChecksumSHA256 = hexSum(archives["amd64"])
	res = quickResolver(plan, t.TempDir())
	if _, err := res.CNIDownload(t.Context(), "amd64"); err != nil {
		t.Fatal(err)
	}
	if _, err := res.CNIDownload(t.Context(), "arm64"); err == nil || !strings.Contains(err.Error(), "cni.checksums_sha256") {
		t.Fatalf("a second architecture with cni.checksum_sha256: %v", err)
	}
}

// The size of a download is limited, for the release and the CNI archive too.
func TestDownloadLimit(t *testing.T) {
	archive := bytes.Repeat([]byte("x"), 1000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if name, ok := strings.CutSuffix(filepath.Base(r.URL.Path), ".sha256"); ok {
			fmt.Fprintf(w, "%s  %s\n", hexSum(archive), name)
			return
		}
		w.Write(archive)
	}))
	defer srv.Close()
	sum := hexSum(archive)
	plan := cniPlan(srv.URL)
	plan.Release.Source, plan.Release.DownloadBaseURL, plan.Release.ChecksumSHA256 = "custom-url", srv.URL, sum
	for limit, want := range map[int64]bool{int64(len(archive)): true, int64(len(archive)) - 1: false} {
		res := quickResolver(plan, t.TempDir())
		res.maxBytes = limit
		_, cniErr := res.CNIArchive(t.Context(), "amd64")
		_, releaseErr := res.NorcaBinary(t.Context(), "linux", "amd64", LibcGlibc)
		if want {
			// The release has no real archive here: only its size is meant.
			if cniErr != nil || releaseErr != nil && strings.Contains(releaseErr.Error(), "larger than") {
				t.Errorf("limit %d: %v, %v", limit, cniErr, releaseErr)
			}
			continue
		}
		for _, err := range []error{cniErr, releaseErr} {
			if err == nil || !strings.Contains(err.Error(), "the file is larger than") {
				t.Errorf("limit %d: got %v", limit, err)
			}
		}
	}
}

func TestChecksumMismatchRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".sha256") {
			fmt.Fprintf(w, "%s  cni-plugins-linux-amd64-v1.9.1.tgz\n", strings.Repeat("0", 64))
			return
		}
		w.Write([]byte("tampered"))
	}))
	defer srv.Close()

	plan := &config.DeploymentPlan{CNI: &config.CNIConfig{Version: "v1.9.1", Source: config.ReleaseOfficial, DownloadBaseURL: srv.URL}}
	_, err := NewResolver(plan, t.TempDir()).CNIArchive(t.Context(), "amd64")
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("expected a checksum error, got %v", err)
	}
}

func TestLocalArchiveWithPlaceholders(t *testing.T) {
	dir := t.TempDir()
	archive := tarGz(t, "norca", []byte("arm binary"))
	os.WriteFile(filepath.Join(dir, "norca_linux_arm64.tar.gz"), archive, 0644)

	plan := &config.DeploymentPlan{Release: config.ReleaseConfig{
		Source: config.ReleaseLocalPath, LocalBinaryPath: filepath.Join(dir, "norca_{os}_{arch}.tar.gz"),
	}}
	f, err := NewResolver(plan, t.TempDir()).NorcaBinary(t.Context(), "linux", "arm64", LibcGlibc)
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(f.Path); string(data) != "arm binary" {
		t.Fatalf("extracted %q", data)
	}
}

// fakeELF writes a minimal ELF executable of x86-64 whose interpreter is
// interp; an empty interp makes a static one (no PT_INTERP).
func fakeELF(t *testing.T, path, interp string) {
	t.Helper()
	var buf bytes.Buffer
	hdr := elf.Header64{
		Type: uint16(elf.ET_EXEC), Machine: uint16(elf.EM_X86_64), Version: uint32(elf.EV_CURRENT),
		Phoff: 64, Ehsize: 64, Phentsize: 56,
	}
	copy(hdr.Ident[:], elf.ELFMAG)
	hdr.Ident[elf.EI_CLASS], hdr.Ident[elf.EI_DATA], hdr.Ident[elf.EI_VERSION] = byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)
	if interp != "" {
		hdr.Phnum = 1
	}
	if err := binary.Write(&buf, binary.LittleEndian, hdr); err != nil {
		t.Fatal(err)
	}
	if interp != "" {
		prog := elf.Prog64{Type: uint32(elf.PT_INTERP), Flags: uint32(elf.PF_R), Off: 64 + 56,
			Filesz: uint64(len(interp) + 1), Memsz: uint64(len(interp) + 1), Align: 1}
		if err := binary.Write(&buf, binary.LittleEndian, prog); err != nil {
			t.Fatal(err)
		}
		buf.WriteString(interp + "\x00")
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The C library of a binary is read from its interpreter: glibc, musl,
// static (none), or not known (not an ELF file).
func TestBinaryLibc(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		name, interp, content, want string
	}{
		{name: "glibc", interp: "/lib64/ld-linux-x86-64.so.2", want: LibcGlibc},
		{name: "glibc arm64", interp: "/lib/ld-linux-aarch64.so.1", want: LibcGlibc},
		{name: "musl", interp: "/lib/ld-musl-x86_64.so.1", want: LibcMusl},
		{name: "static", want: "static"},
		{name: "not elf", content: "binary", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := filepath.Join(dir, strings.ReplaceAll(tt.name, " ", "-"))
			if tt.content != "" {
				if err := os.WriteFile(p, []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				fakeELF(t, p, tt.interp)
			}
			if got := BinaryLibc(p); got != tt.want {
				t.Fatalf("BinaryLibc = %q, want %q", got, tt.want)
			}
		})
	}
}

// An Alpine node gets the musl archive of the release (norca_<version>_
// linux_<arch>_musl.tar.gz); a binary of the other C library is refused
// with what to use.
func TestMuslReleaseArchive(t *testing.T) {
	dir := t.TempDir()
	glibcBin, muslBin := filepath.Join(dir, "glibc"), filepath.Join(dir, "musl")
	fakeELF(t, glibcBin, "/lib64/ld-linux-x86-64.so.2")
	fakeELF(t, muslBin, "/lib/ld-musl-x86_64.so.1")
	glibc, _ := os.ReadFile(glibcBin)
	musl, _ := os.ReadFile(muslBin)
	archives := map[string][]byte{
		"norca_1.2.3_linux_amd64.tar.gz":      tarGz(t, "norca_1.2.3_linux_amd64/norca", glibc),
		"norca_1.2.3_linux_amd64_musl.tar.gz": tarGz(t, "norca_1.2.3_linux_amd64_musl/norca", musl),
		// A musl archive that holds a glibc binary.
		"norca_1.2.3_linux_arm64_musl.tar.gz": tarGz(t, "norca_1.2.3_linux_arm64_musl/norca", glibc),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1.2.3/norca_1.2.3_SHA256SUMS" {
			for name, data := range archives {
				fmt.Fprintf(w, "%s  %s\n", hexSum(data), name)
			}
			return
		}
		if data, ok := archives[strings.TrimPrefix(r.URL.Path, "/v1.2.3/")]; ok {
			w.Write(data)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	plan := &config.DeploymentPlan{Release: config.ReleaseConfig{Version: "v1.2.3", Source: config.ReleaseCustomURL, DownloadBaseURL: srv.URL}}
	res := quickResolver(plan, t.TempDir())
	for libc, want := range map[string][]byte{LibcGlibc: glibc, LibcMusl: musl} {
		f, err := res.NorcaBinary(t.Context(), "linux", "amd64", libc)
		if err != nil {
			t.Fatalf("%q: %v", libc, err)
		}
		if data, _ := os.ReadFile(f.Path); !bytes.Equal(data, want) {
			t.Fatalf("%q: the binary of the other C library", libc)
		}
	}
	if d, err := res.ReleaseDownload(t.Context(), "linux", "amd64", LibcMusl); err != nil || !strings.HasSuffix(d.URL, "/v1.2.3/norca_1.2.3_linux_amd64_musl.tar.gz") ||
		d.SHA256 != hexSum(archives["norca_1.2.3_linux_amd64_musl.tar.gz"]) {
		t.Fatalf("ReleaseDownload musl = %+v, %v", d, err)
	}
	if _, err := res.NorcaBinary(t.Context(), "linux", "arm64", LibcMusl); err == nil || !strings.Contains(err.Error(), "is a glibc build of norca") ||
		!strings.Contains(err.Error(), "Alpine nodes need the musl build") {
		t.Fatalf("a glibc binary for an Alpine node: %v", err)
	}
}

// local-path: {musl} is _musl for an Alpine node and empty for the others,
// as in the names of the release archives.
func TestLocalPathMusl(t *testing.T) {
	dir := t.TempDir()
	fakeELF(t, filepath.Join(dir, "norca_linux_amd64"), "/lib64/ld-linux-x86-64.so.2")
	fakeELF(t, filepath.Join(dir, "norca_linux_amd64_musl"), "/lib/ld-musl-x86_64.so.1")
	plan := &config.DeploymentPlan{Release: config.ReleaseConfig{
		Source: config.ReleaseLocalPath, LocalBinaryPath: filepath.Join(dir, "norca_{os}_{arch}{musl}"),
	}}
	res := NewResolver(plan, t.TempDir())
	for libc, want := range map[string]string{LibcGlibc: "norca_linux_amd64", LibcMusl: "norca_linux_amd64_musl"} {
		f, err := res.NorcaBinary(t.Context(), "linux", "amd64", libc)
		if err != nil || filepath.Base(f.Path) != want {
			t.Fatalf("%q: %+v %v", libc, f, err)
		}
	}
	// Without {musl} an Alpine node would get the glibc build: refused.
	plan.Release.LocalBinaryPath = filepath.Join(dir, "norca_{os}_{arch}")
	if _, err := NewResolver(plan, t.TempDir()).NorcaBinary(t.Context(), "linux", "amd64", LibcMusl); err == nil ||
		!strings.Contains(err.Error(), "{musl} in release.local_binary_path") {
		t.Fatalf("a glibc binary for an Alpine node: %v", err)
	}
	// A musl build for a node of glibc.
	plan.Release.LocalBinaryPath = filepath.Join(dir, "norca_linux_amd64_musl")
	if _, err := NewResolver(plan, t.TempDir()).NorcaBinary(t.Context(), "linux", "amd64", LibcGlibc); err == nil ||
		!strings.Contains(err.Error(), "is a musl build of norca") {
		t.Fatalf("a musl binary for a node of glibc: %v", err)
	}
}

// local-path with one file for glibc and musl nodes (a static build) and one
// checksum_sha256: the digest is that of the one file, so both platforms
// use it; only two files under one digest are refused (review of
// fix/review-2026-12-01, item A7).
func TestLocalPathOneDigestForOneFile(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "norca")
	fakeELF(t, bin, "")
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	plan := &config.DeploymentPlan{Release: config.ReleaseConfig{
		Source: config.ReleaseLocalPath, LocalBinaryPath: bin, ChecksumSHA256: hexSum(data),
	}}
	res := NewResolver(plan, t.TempDir())
	for _, libc := range []string{LibcGlibc, LibcMusl} {
		if f, err := res.NorcaBinary(t.Context(), "linux", "amd64", libc); err != nil || f.Path != bin {
			t.Fatalf("%s: %+v, %v", libc, f, err)
		}
	}

	// Two files under one digest: the second platform is refused.
	fakeELF(t, filepath.Join(dir, "norca_linux_amd64"), "")
	fakeELF(t, filepath.Join(dir, "norca_linux_arm64"), "")
	plan.Release.LocalBinaryPath = filepath.Join(dir, "norca_{os}_{arch}")
	res = NewResolver(plan, t.TempDir())
	if _, err := res.NorcaBinary(t.Context(), "linux", "amd64", LibcGlibc); err != nil {
		t.Fatal(err)
	}
	if _, err := res.NorcaBinary(t.Context(), "linux", "arm64", LibcGlibc); err == nil || !strings.Contains(err.Error(), "release.checksums_sha256") {
		t.Fatalf("two files under one digest: %v", err)
	}
}

// join_download source official: the URL of norca-join of the release of
// norca-platform for the architecture, and its digest from the SHA256SUMS
// of the release, downloaded once; the binary itself is not downloaded.
func TestJoinDownloadOfficial(t *testing.T) {
	const amd, arm = "1111111111111111111111111111111111111111111111111111111111111111",
		"2222222222222222222222222222222222222222222222222222222222222222"
	var hits atomic.Int32
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		paths = append(paths, r.URL.Path)
		if r.URL.Path != "/releases/v0.2.0/norca-platform_0.2.0_SHA256SUMS" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, "%s  norca-join_0.2.0_linux_amd64\n%s  norca-join_0.2.0_linux_arm64\n"+
			"%s  norca-join_0.2.0_linux_amd64.cdx.json\n", amd, arm, strings.Repeat("3", 64))
	}))
	defer srv.Close()
	join := &config.JoinDownload{Source: config.JoinDownloadOfficial, Version: "v0.2.0", DownloadBaseURL: srv.URL + "/releases/"}
	cache := t.TempDir()
	res := quickResolver(&config.DeploymentPlan{}, cache)
	for arch, sum := range map[string]string{"amd64": amd, "arm64": arm} {
		d, err := res.JoinDownload(t.Context(), join, arch)
		if err != nil {
			t.Fatal(err)
		}
		if want := srv.URL + "/releases/v0.2.0/norca-join_0.2.0_linux_" + arch; d.URL != want || d.SHA256 != sum || d.Archive {
			t.Fatalf("%s: %+v, want %s %s", arch, d, want, sum)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("requests %v: want the sums once", paths)
	}
	// A version without the v names the same release.
	join.Version = "0.2.0"
	if d, err := quickResolver(&config.DeploymentPlan{}, cache).JoinDownload(t.Context(), join, "amd64"); err != nil ||
		d.URL != srv.URL+"/releases/v0.2.0/norca-join_0.2.0_linux_amd64" || hits.Load() != 1 {
		t.Fatalf("0.2.0: %+v %v after %d requests", d, err, hits.Load())
	}

	// No build for the architecture, and a release without the file.
	if _, err := res.JoinDownload(t.Context(), join, "386"); err == nil || !strings.Contains(err.Error(), "amd64 and arm64") {
		t.Fatalf("386: %v", err)
	}
	join.Version = "v0.3.0"
	if _, err := quickResolver(&config.DeploymentPlan{}, t.TempDir()).JoinDownload(t.Context(), join, "amd64"); err == nil ||
		!strings.Contains(err.Error(), "404") {
		t.Fatalf("a release that is not there: %v", err)
	}
}

// join_download source url: the URL and the digest of the plan, as they are.
func TestJoinDownloadURL(t *testing.T) {
	sum := strings.Repeat("A", 64)
	d, err := NewResolver(&config.DeploymentPlan{}, t.TempDir()).JoinDownload(t.Context(),
		&config.JoinDownload{URL: "https://mirror.example/norca-join", ChecksumSHA256: sum}, "arm")
	if err != nil || d.URL != "https://mirror.example/norca-join" || d.SHA256 != strings.ToLower(sum) {
		t.Fatalf("%+v %v", d, err)
	}
}
