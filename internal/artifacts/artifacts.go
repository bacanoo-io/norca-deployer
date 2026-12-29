// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package artifacts resolves the files the deployer copies to the nodes: the
// norca binary and the CNI plugin archive. Downloads happen on the deployer
// machine (the nodes need no internet access), are verified with SHA-256 and
// cached in the state directory.
package artifacts

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// File is a local file ready to copy to a node.
type File struct {
	Path   string
	SHA256 string
}

// Resolver resolves and caches artifacts per platform. It is safe for
// concurrent use by the per-node goroutines.
type Resolver struct {
	plan     *config.DeploymentPlan
	cacheDir string
	// sharedCache is the cache of the plan for a resolver with a directory of
	// its own (UseWorkDir); "" for none.
	sharedCache string
	client      *http.Client
	// log is where the downloads are reported (stdout by default).
	log io.Writer
	// retryDelay is the wait before the first retry of a download that
	// failed for a passing reason; it doubles with each retry.
	retryDelay time.Duration
	// maxBytes bounds the size of a download and of a file extracted from an
	// archive.
	maxBytes int64

	mu      sync.Mutex
	results map[string]*result
	// files serializes the work on one cache file that several platforms
	// share, such as the checksum file of a release (fileLock).
	files map[string]*sync.Mutex
	// digestUse is, per setting ("release", "cni", a program), the file and the
	// platform its one digest (checksum_sha256) was first used for
	// (planDigest).
	digestUse map[string]digestUse
}

// digestUse is the first use of the one digest of a setting: the file it is
// the digest of (the archive of a platform, or the local file of
// local-path), and the platform.
type digestUse struct{ file, platform string }

// SetLog sends the reports of the downloads to w instead of stdout: a
// command whose stdout is its output (a script) reports them on stderr.
func (r *Resolver) SetLog(w io.Writer) { r.log = w }

// UseWorkDir makes the resolver work in dir, which belongs to the caller: it
// downloads and extracts there. Of the cache it uses what is there, and it puts
// a copy of each download into it for the next run. It works without the
// permission to do that.
func (r *Resolver) UseWorkDir(dir string) { r.sharedCache, r.cacheDir = r.cacheDir, dir }

// places are the paths where a file of the cache can be: its own, and the one
// in the cache of the plan (UseWorkDir).
func (r *Resolver) places(path string) []string {
	res := []string{path}
	if r.sharedCache != "" {
		if rel, err := filepath.Rel(r.cacheDir, path); err == nil {
			res = append(res, filepath.Join(r.sharedCache, rel))
		}
	}
	return res
}

// share puts a copy of a download, which is whole and has its digest, into the
// cache of the plan. A copy that fails only costs the next run a download.
func (r *Resolver) share(path string) {
	if places := r.places(path); len(places) > 1 {
		removeOldParts(filepath.Dir(places[1]))
		_ = copyWhole(path, places[1])
	}
}

// partMaxAge is the age from which the temporary file of a copy belongs to no run any
// more.
const partMaxAge = 24 * time.Hour

// partRe is the name of a temporary file of copyWhole.
var partRe = regexp.MustCompile(`\.part-[0-9]+$`)

// removeOldParts removes the temporary files that killed runs left in dir: each can be
// as large as a release, and its name does not come again.
func removeOldParts(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !partRe.MatchString(e.Name()) {
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > partMaxAge {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// copyWhole copies a file in a way that dest is there whole or not at all. The
// temporary file has a name of its own, because an apply can write to the same
// cache now.
func copyWhole(src, dest string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	out, err := os.CreateTemp(filepath.Dir(dest), filepath.Base(dest)+".part-*")
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if err = errors.Join(err, out.Close()); err == nil {
		err = os.Rename(out.Name(), dest)
	}
	if err != nil {
		_ = os.Remove(out.Name())
	}
	return err
}

type result struct {
	once sync.Once
	file *File
	err  error
}

func NewResolver(plan *config.DeploymentPlan, cacheDir string) *Resolver {
	return &Resolver{
		plan:       plan,
		cacheDir:   cacheDir,
		client:     &http.Client{Timeout: 10 * time.Minute},
		log:        os.Stdout,
		retryDelay: 2 * time.Second,
		maxBytes:   maxBinaryBytes,
		results:    map[string]*result{},
		files:      map[string]*sync.Mutex{},

		digestUse: map[string]digestUse{},
	}
}

// downloadAttempts is how many times a download is tried when it fails for a
// passing reason: a network error, or an answer 5xx or 429 of the server.
const downloadAttempts = 4

func (r *Resolver) memo(key string, fn func() (*File, error)) (*File, error) {
	r.mu.Lock()
	res, ok := r.results[key]
	if !ok {
		res = &result{}
		r.results[key] = res
	}
	r.mu.Unlock()
	res.once.Do(func() { res.file, res.err = fn() })
	return res.file, res.err
}

// The C libraries of the Linux builds of Norca: the release is built with
// cgo, so a binary runs only with the C library it was built against.
const (
	// LibcGlibc is the default Linux build (glibc 2.31 and newer); a
	// platform without a C library of its own (windows) takes it too.
	LibcGlibc = "glibc"
	// LibcMusl is the build for Alpine Linux: the release archives
	// norca_<version>_linux_<arch>_musl.tar.gz.
	LibcMusl = "musl"
)

// libcSuffix is the suffix of the names of a build of a C library: _musl
// for musl, nothing for glibc.
func libcSuffix(libc string) string {
	if libc == LibcMusl {
		return "_musl"
	}
	return ""
}

// Platform is the name of a platform in the names of the release archives
// and in the keys of checksums_sha256: <os>_<arch>, with _musl for the musl
// build (linux_amd64, linux_arm64_musl, windows_amd64).
func Platform(goos, arch, libc string) string {
	return goos + "_" + arch + libcSuffix(libc)
}

// ReleaseDigest is the digest the plan gives for the release archive (or
// the local file of local-path) of a platform; "" when it gives none, and
// the SHA256SUMS of the release is used.
func (r *Resolver) ReleaseDigest(goos, arch, libc string) (string, error) {
	rel := r.plan.Release
	platform := Platform(goos, arch, libc)
	file := platform // the release archive of the platform
	if rel.Source == config.ReleaseLocalPath {
		file = r.plan.ResolveLocalPath(expandRelease(rel.LocalBinaryPath, goos, arch, libc))
	}
	return r.planDigest("release", rel.ChecksumSHA256, rel.ChecksumsSHA256, platform, file)
}

// CNIDigest is the digest the plan gives for the CNI plugin archive of a
// Linux architecture, as ReleaseDigest.
func (r *Resolver) CNIDigest(arch string) (string, error) {
	c := r.plan.CNI
	platform := Platform("linux", arch, LibcGlibc)
	file := platform
	if c.Source == config.ReleaseLocalPath {
		file = r.plan.ResolveLocalPath(expand(c.LocalArchivePath, "linux", arch))
	}
	return r.planDigest("cni", c.ChecksumSHA256, c.ChecksumsSHA256, platform, file)
}

// planDigest is the digest of the setting (release, cni) for a platform: its
// entry of checksums_sha256, or checksum_sha256, the digest of one file, as
// long as the plan needs one file only: the archive of one platform, or the
// one local file of local-path that several platforms share (a static
// build for glibc and musl nodes). A second file is an error that names the
// map: checking it against the digest of another one can only fail, and an
// install script that does so fails on every machine.
func (r *Resolver) planDigest(setting, one string, perPlatform map[string]string, platform, file string) (string, error) {
	if len(perPlatform) > 0 {
		// A platform without an entry is checked as without any digest:
		// with the checksum file of the release.
		return strings.ToLower(perPlatform[platform]), nil
	}
	if one == "" {
		return "", nil
	}
	if first := r.firstUse(setting, file, platform); first.file != file {
		return "", fmt.Errorf("%[1]s.checksum_sha256 is the digest of one archive, but this plan needs the archives of %[2]s and %[3]s: "+
			"give %[1]s.checksums_sha256 with the digest of each (keys %[2]s, %[3]s), or no digest (the checksum file of the release is used)",
			setting, first.platform, platform)
	}
	return strings.ToLower(one), nil
}

// firstUse is the first use of the one digest of a setting, which is this one
// when there was none.
func (r *Resolver) firstUse(setting, file, platform string) digestUse {
	r.mu.Lock()
	defer r.mu.Unlock()
	first, ok := r.digestUse[setting]
	if !ok {
		first = digestUse{file: file, platform: platform}
		r.digestUse[setting] = first
	}
	return first
}

// NorcaBinary returns the norca binary for a platform; libc is the C
// library of a Linux node (LibcGlibc or LibcMusl).
func (r *Resolver) NorcaBinary(ctx context.Context, goos, arch, libc string) (*File, error) {
	return r.ReleaseBinary(ctx, "norca", goos, arch, libc)
}

// ReleaseBinary returns a binary of the release archive for a platform. A
// Linux binary of the other C library than the node's is refused (an ELF
// interpreter of glibc for an Alpine node, of musl for the others).
func (r *Resolver) ReleaseBinary(ctx context.Context, name, goos, arch, libc string) (*File, error) {
	suffix := libcSuffix(libc)
	return r.memo(name+"/"+goos+"/"+arch+suffix, func() (*File, error) {
		f, err := r.releaseBinary(ctx, name, goos, arch, libc)
		if err != nil || goos != "linux" {
			return f, err
		}
		if err := checkLibc(f.Path, libc); err != nil {
			return nil, err
		}
		return f, nil
	})
}

func (r *Resolver) releaseBinary(ctx context.Context, name, goos, arch, libc string) (*File, error) {
	rel := r.plan.Release
	binName := name
	if goos == "windows" {
		binName = name + ".exe"
	}
	target := Platform(goos, arch, libc)
	switch rel.Source {
	case config.ReleaseLocalPath:
		sum, err := r.ReleaseDigest(goos, arch, libc)
		if err != nil {
			return nil, err
		}
		src := r.plan.ResolveLocalPath(expandRelease(rel.LocalBinaryPath, goos, arch, libc))
		if config.IsArchive(src) {
			if err := verifyOptional(src, sum); err != nil {
				return nil, err
			}
			dest := filepath.Join(r.cacheDir, "norca", "local", target, binName)
			if err := extractBinary(src, binName, dest, r.maxBytes); err != nil {
				return nil, err
			}
			return fileWithDigest(dest)
		}
		if err := verifyOptional(src, sum); err != nil {
			return nil, err
		}
		return fileWithDigest(src)

	case config.ReleaseOfficial, config.ReleaseCustomURL:
		var archive string
		rf, err := r.withSums(func(fresh bool) (*remoteFile, error) {
			rf, err := r.releaseArchive(ctx, goos, arch, libc, fresh)
			if err != nil {
				return rf, err
			}
			archive, err = r.download(ctx, rf.url, filepath.Join(rf.dir, rf.name), rf.sha256)
			return rf, err
		})
		if err != nil {
			return nil, err
		}
		dest := filepath.Join(rf.dir, target, binName)
		if err := extractBinary(archive, binName, dest, r.maxBytes); err != nil {
			return nil, err
		}
		return fileWithDigest(dest)
	}
	return nil, fmt.Errorf("release source %q does not provide a binary", rel.Source)
}

// BinaryLibc returns the C library an executable needs, by its ELF
// interpreter: LibcGlibc, LibcMusl, "static" (no interpreter), or "unknown"
// for an ELF file of another loader. A file that is not ELF gives "" (it is
// not checked).
func BinaryLibc(path string) string {
	f, err := elf.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	for _, p := range f.Progs {
		if p.Type != elf.PT_INTERP {
			continue
		}
		data := make([]byte, min(p.Filesz, 4096))
		if _, err := p.ReadAt(data, 0); err != nil {
			return "unknown"
		}
		interp := strings.TrimRight(string(data), "\x00")
		switch {
		case strings.Contains(interp, "ld-musl-"):
			return LibcMusl
		case strings.Contains(interp, "ld-linux"):
			return LibcGlibc
		}
		return "unknown"
	}
	return "static"
}

// checkLibc refuses a Linux binary of the other C library than the node's.
func checkLibc(path, libc string) error {
	switch got := BinaryLibc(path); {
	case libc == LibcMusl && got == LibcGlibc:
		return fmt.Errorf("%s is a glibc build of norca: Alpine nodes need the musl build "+
			"(the release archive norca_<version>_linux_<arch>_musl.tar.gz, or {musl} in release.local_binary_path)", path)
	case libc != LibcMusl && got == LibcMusl:
		return fmt.Errorf("%s is a musl build of norca (for Alpine): this node needs the glibc build "+
			"(the release archive norca_<version>_linux_<arch>.tar.gz; {musl} in release.local_binary_path is empty for it)", path)
	}
	return nil
}

// remoteFile is a file of a release on the internet: its URL, its name, the
// digest it must have, and the cache directory of its release. cachedSums is
// true when the digest was read from a checksum file of the cache, not one
// downloaded now.
type remoteFile struct {
	url, name, sha256, dir string
	cachedSums             bool
}

// errChecksum marks a downloaded file whose digest is not the expected one.
var errChecksum = errors.New("checksum mismatch")

// withSums runs fetch, which resolves a remote file and downloads it. When
// the digest came from a cached checksum file and the download does not
// match it, the checksum file may be out of date (a release republished
// under the same version): fetch runs once more with a fresh one.
func (r *Resolver) withSums(fetch func(fresh bool) (*remoteFile, error)) (*remoteFile, error) {
	rf, err := fetch(false)
	if err != nil && rf != nil && rf.cachedSums && errors.Is(err, errChecksum) {
		fmt.Fprintf(r.log, "    The cached checksums of %s do not match, downloading them again\n", rf.name)
		return fetch(true)
	}
	return rf, err
}

// sums returns the digest of name from the checksum file of a release at
// dest, downloading the file from url unless the cache already has one that
// lists name. The files of a released version do not change, so a cached
// list is used as it is (fresh forces the download): once the files are
// cached, an apply does not depend on the release server.
func (r *Resolver) sums(ctx context.Context, url, dest, name string, fresh bool) (string, bool, error) {
	// The nodes of several platforms share the checksum file of a release:
	// one downloads it, the others then find it in the cache.
	unlock := r.fileLock(dest)
	defer unlock()
	if !fresh {
		for _, p := range r.places(dest) {
			if sum, err := lookupSum(p, name); err == nil {
				return sum, true, nil
			}
		}
	}
	if _, err := r.download(ctx, url, dest, ""); err != nil {
		return "", false, err
	}
	sum, err := lookupSum(dest, name)
	return sum, false, err
}

// fileLock locks the cache file path for the caller and returns the unlock.
func (r *Resolver) fileLock(path string) (unlock func()) {
	r.mu.Lock()
	m, ok := r.files[path]
	if !ok {
		m = &sync.Mutex{}
		r.files[path] = m
	}
	r.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// releaseArchive resolves the release archive of a platform (sources
// official and custom-url): norca_<version>_<os>_<arch>[_musl].tar.gz.
// Without release.checksum_sha256 the digest comes from the SHA256SUMS file
// of the release, downloaded once and cached.
func (r *Resolver) releaseArchive(ctx context.Context, goos, arch, libc string, fresh bool) (*remoteFile, error) {
	rel := r.plan.Release
	version := strings.TrimPrefix(rel.Version, "v")
	ext := ".tar.gz"
	if goos == "windows" {
		ext = ".zip"
	}
	archiveName := fmt.Sprintf("norca_%s_%s_%s%s%s", version, goos, arch, libcSuffix(libc), ext)
	sumsName := fmt.Sprintf("norca_%s_SHA256SUMS", version)
	base := strings.TrimRight(rel.DownloadBaseURL, "/") + "/" + rel.Version + "/"
	dir := filepath.Join(r.cacheDir, "norca", version)

	sum, err := r.ReleaseDigest(goos, arch, libc)
	if err != nil {
		return nil, err
	}
	rf := &remoteFile{url: base + archiveName, name: archiveName, sha256: sum, dir: dir}
	if rf.sha256 == "" {
		if rf.sha256, rf.cachedSums, err = r.sums(ctx, base+sumsName, filepath.Join(dir, sumsName), archiveName, fresh); err != nil {
			return nil, err
		}
	}
	return rf, nil
}

// CNIArchive returns the CNI plugin archive (.tgz) for a Linux architecture.
func (r *Resolver) CNIArchive(ctx context.Context, arch string) (*File, error) {
	return r.memo("cni/"+arch, func() (*File, error) {
		c := r.plan.CNI
		switch c.Source {
		case config.ReleaseLocalPath:
			sum, err := r.CNIDigest(arch)
			if err != nil {
				return nil, err
			}
			src := r.plan.ResolveLocalPath(expand(c.LocalArchivePath, "linux", arch))
			if err := verifyOptional(src, sum); err != nil {
				return nil, err
			}
			return fileWithDigest(src)
		default:
			var dest string
			rf, err := r.withSums(func(fresh bool) (*remoteFile, error) {
				rf, err := r.cniArchive(ctx, arch, fresh)
				if err != nil {
					return rf, err
				}
				dest, err = r.download(ctx, rf.url, filepath.Join(rf.dir, rf.name), rf.sha256)
				return rf, err
			})
			if err != nil {
				return nil, err
			}
			return &File{Path: dest, SHA256: rf.sha256}, nil
		}
	})
}

// cniArchive resolves the CNI plugin archive of an architecture (sources
// official and custom-url). Without cni.checksum_sha256 the digest comes
// from the .sha256 file next to the archive, downloaded once and cached.
func (r *Resolver) cniArchive(ctx context.Context, arch string, fresh bool) (*remoteFile, error) {
	c := r.plan.CNI
	name := fmt.Sprintf("cni-plugins-linux-%s-%s.tgz", arch, c.Version)
	url := strings.TrimRight(c.DownloadBaseURL, "/") + "/" + c.Version + "/" + name
	dir := filepath.Join(r.cacheDir, "cni", c.Version)
	sum, err := r.CNIDigest(arch)
	if err != nil {
		return nil, err
	}
	rf := &remoteFile{url: url, name: name, sha256: sum, dir: dir}
	if rf.sha256 == "" {
		if rf.sha256, rf.cachedSums, err = r.sums(ctx, url+".sha256", filepath.Join(dir, name+".sha256"), name, fresh); err != nil {
			return nil, err
		}
	}
	return rf, nil
}

// Download is a file that a machine downloads itself (the install script of
// a scaled machine): its URL and the SHA-256 it must have.
type Download struct {
	URL    string
	SHA256 string
	// Archive is true for a release archive that holds the binary (a
	// .tar.gz); false for the file itself.
	Archive bool
}

// ReleaseDownload returns the URL and the digest of the release archive of a
// platform, the one ReleaseBinary downloads and extracts, without
// downloading it. Only the sources official and custom-url have one; the
// SHA256SUMS of the release is downloaded when the plan has no checksum.
func (r *Resolver) ReleaseDownload(ctx context.Context, goos, arch, libc string) (*Download, error) {
	switch r.plan.Release.Source {
	case config.ReleaseOfficial, config.ReleaseCustomURL:
	default:
		return nil, fmt.Errorf("release source %q has no download URL", r.plan.Release.Source)
	}
	rf, err := r.releaseArchive(ctx, goos, arch, libc, false)
	if err != nil {
		return nil, err
	}
	return &Download{URL: rf.url, SHA256: rf.sha256, Archive: true}, nil
}

// CNIDownload returns the URL and the digest of the CNI plugin archive of a
// Linux architecture, the one CNIArchive downloads, without downloading it.
// The source local-path has none.
func (r *Resolver) CNIDownload(ctx context.Context, arch string) (*Download, error) {
	if r.plan.CNI.Source == config.ReleaseLocalPath {
		return nil, fmt.Errorf("cni source %q has no download URL", r.plan.CNI.Source)
	}
	rf, err := r.cniArchive(ctx, arch, false)
	if err != nil {
		return nil, err
	}
	return &Download{URL: rf.url, SHA256: rf.sha256, Archive: true}, nil
}

// JoinDownload returns the URL and the digest of the norca-join binary of
// node_scaling.machine.join_download for a Linux architecture, the file the
// install script of a scaled machine downloads. Source url gives the URL
// and the digest of the plan; source official the binary
// norca-join_<version>_linux_<arch> of the release of norca-platform, with
// the digest from the norca-platform_<version>_SHA256SUMS of the release,
// downloaded once and cached as the checksums of the Norca release are.
// There is no musl variant: the binary is static and serves glibc and musl
// (Alpine) machines alike.
func (r *Resolver) JoinDownload(ctx context.Context, d *config.JoinDownload, arch string) (*Download, error) {
	if !d.Official() {
		return &Download{URL: d.URL, SHA256: strings.ToLower(d.ChecksumSHA256)}, nil
	}
	if !slices.Contains(config.JoinReleaseArchs, arch) {
		return nil, fmt.Errorf("norca-join: the releases of norca-platform have it for %s, not for linux/%s",
			strings.Join(config.JoinReleaseArchs, " and "), arch)
	}
	version := strings.TrimPrefix(d.Version, "v")
	name := fmt.Sprintf("norca-join_%s_linux_%s", version, arch)
	sumsName := fmt.Sprintf("norca-platform_%s_SHA256SUMS", version)
	base := strings.TrimRight(d.DownloadBaseURL, "/") + "/v" + version + "/"
	dir := filepath.Join(r.cacheDir, "norca-join", version)
	sum, _, err := r.sums(ctx, base+sumsName, filepath.Join(dir, sumsName), name, false)
	if err != nil {
		return nil, fmt.Errorf("norca-join %s: %w", d.Version, err)
	}
	return &Download{URL: base + name, SHA256: sum}, nil
}

func expand(p, goos, arch string) string {
	return strings.NewReplacer("{os}", goos, "{arch}", arch).Replace(p)
}

// expandRelease replaces the placeholders of release.local_binary_path:
// {os}, {arch}, and {musl}, which is _musl for the musl build (Alpine) and
// empty otherwise, as in the names of the release archives.
func expandRelease(p, goos, arch, libc string) string {
	return config.ExpandPlatform(p, goos, arch, libc == LibcMusl)
}

// source is where a download comes from.
type source struct {
	url string
	// shown is the URL in the reports and the errors.
	shown  string
	client *http.Client
	// private keeps the addresses of redirects out of the errors: they can
	// have a token.
	private bool
	// auth are the credentials for the host of url, nil for none.
	auth *config.RepositoryAuth
}

// hide leaves the address out of an error of the client for a private source.
func (s source) hide(err error) error {
	var ue *url.Error
	if s.private && errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// download fetches url into dest unless the cache already has the file with the
// wanted digest, and returns where the file is. An empty want accepts any
// content (used for checksum files).
func (r *Resolver) download(ctx context.Context, url, dest, want string) (string, error) {
	return r.downloadFrom(ctx, source{url: url, shown: url, client: r.client}, dest, want)
}

func (r *Resolver) downloadFrom(ctx context.Context, src source, dest, want string) (string, error) {
	if want != "" {
		for _, p := range r.places(dest) {
			if got, err := FileSHA256(p); err == nil && got == want {
				return p, nil
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return "", err
	}
	fmt.Fprintf(r.log, "    Downloading %s\n", src.shown)
	delay := r.retryDelay
	for attempt := 1; ; attempt++ {
		err := r.fetch(ctx, src, dest, want)
		if err == nil {
			r.share(dest)
		}
		var passing *passingError
		if err == nil || !errors.As(err, &passing) || attempt == downloadAttempts {
			return dest, err
		}
		fmt.Fprintf(r.log, "    %v; trying again in %s (attempt %d of %d)\n", err, delay, attempt+1, downloadAttempts)
		select {
		case <-ctx.Done():
			return dest, err
		case <-time.After(delay):
		}
		delay *= 2
	}
}

// passingError is a failure of a download that may not happen again: a
// network error, or an answer 5xx or 429 of the server (a 504 of GitHub, for
// example). Any other answer, and a file that does not match its digest,
// is final.
type passingError struct{ err error }

func (e *passingError) Error() string { return e.err.Error() }
func (e *passingError) Unwrap() error { return e.err }

// fetch makes one attempt of a download.
func (r *Resolver) fetch(ctx context.Context, src source, dest, want string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.url, nil)
	if err != nil {
		return fmt.Errorf("download %s: %w", src.shown, src.hide(err))
	}
	if src.auth != nil {
		req.SetBasicAuth(src.auth.Username, src.auth.Password)
	}
	resp, err := src.client.Do(req)
	if err != nil {
		err = src.hide(err)
		if ctx.Err() != nil || errors.Is(err, errRedirect) {
			return fmt.Errorf("download %s: %w", src.shown, err)
		}
		return &passingError{fmt.Errorf("download %s: %w", src.shown, err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("download %s: HTTP %s", src.shown, resp.Status)
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
			return &passingError{err}
		}
		return err
	}
	tooLarge := fmt.Errorf("download %s: the file is larger than %d bytes", src.shown, r.maxBytes)
	if resp.ContentLength > r.maxBytes {
		return tooLarge
	}
	f, err := createPart(dest)
	if err != nil {
		return err
	}
	tmp := f.Name()
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, r.maxBytes+1))
	// A Close error of a written file is a file that is not complete.
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(tmp)
		if copyErr != nil && ctx.Err() == nil {
			// The connection broke while the body was read.
			return &passingError{fmt.Errorf("download %s: %w", src.shown, copyErr)}
		}
		return fmt.Errorf("download %s: %w", src.shown, errors.Join(copyErr, closeErr))
	}
	if n > r.maxBytes {
		_ = os.Remove(tmp)
		return tooLarge
	}
	if got := hex.EncodeToString(h.Sum(nil)); want != "" && got != want {
		_ = os.Remove(tmp)
		return fmt.Errorf("download %s: sha256 %s does not match the expected %s: %w", src.shown, got, want, errChecksum)
	}
	return putPart(tmp, dest)
}

// createPart makes the temporary file of dest. It has a name of its own, because the applies of
// two regions can use one cache at the same time.
func createPart(dest string) (*os.File, error) {
	removeOldParts(filepath.Dir(dest))
	return os.CreateTemp(filepath.Dir(dest), filepath.Base(dest)+".part-*")
}

// putPart puts the temporary file in the place of dest. A dest with the same content stays:
// another apply can read it now, and Windows does not replace such a file. It also refuses for a
// moment while another apply does the same, so there are several tries.
func putPart(tmp, dest string) error {
	for end := time.Now().Add(time.Second); ; time.Sleep(10 * time.Millisecond) {
		sum, err := FileSHA256(tmp)
		if err != nil {
			return errors.Join(err, os.Remove(tmp))
		}
		if there, err := FileSHA256(dest); err == nil && there == sum {
			return os.Remove(tmp)
		}
		if err = os.Rename(tmp, dest); err == nil {
			return nil
		}
		if time.Now().After(end) {
			return errors.Join(err, os.Remove(tmp))
		}
	}
}

// lookupSum finds the digest of a file name in a sha256sum style file.
func lookupSum(sumsPath, name string) (string, error) {
	f, err := os.Open(sumsPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	// bare is the digest of a file that holds nothing else: such a
	// single-entry checksum file names no file at all.
	var bare string
	lines := 0
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 0 {
			continue
		}
		lines++
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name {
			return strings.ToLower(fields[0]), nil
		}
		if len(fields) == 1 && len(fields[0]) == 64 {
			bare = fields[0]
		}
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("%s: %w", filepath.Base(sumsPath), err)
	}
	if lines == 1 && bare != "" {
		return strings.ToLower(bare), nil
	}
	return "", fmt.Errorf("%s has no checksum for %s", filepath.Base(sumsPath), name)
}

func verifyOptional(p, want string) error {
	if want == "" {
		if _, err := os.Stat(p); err != nil {
			return err
		}
		return nil
	}
	got, err := FileSHA256(p)
	if err != nil {
		return err
	}
	if got != strings.ToLower(want) {
		return fmt.Errorf("%s: sha256 %s does not match the expected %s", p, got, want)
	}
	return nil
}

func fileWithDigest(p string) (*File, error) {
	sum, err := FileSHA256(p)
	if err != nil {
		return nil, err
	}
	return &File{Path: p, SHA256: sum}, nil
}

// FileSHA256 returns the hex SHA-256 of a local file.
func FileSHA256(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// maxBinaryBytes bounds the size of a download and of a file extracted from
// an archive. The archive is checksummed, but a file that inflates without
// bound would still fill the disk before anyone looks at it.
const maxBinaryBytes = 1 << 30

// extractBinary extracts the entry named binName from a release archive.
func extractBinary(archive, binName, dest string, limit int64) error {
	found := false
	err := walkArchive(archive, limit, func(name string, open func() (io.ReadCloser, error)) (bool, error) {
		found = path.Base(name) == binName
		if !found {
			return false, nil
		}
		return true, writeEntry(archive, name, open, dest, limit)
	})
	if err == nil && !found {
		err = fmt.Errorf("%s has no %s", filepath.Base(archive), binName)
	}
	return err
}

// walkArchive calls visit for each regular file of an archive (.zip, or a tar
// with gzip) until visit is done. A link or a directory is never visited.
func walkArchive(archive string, limit int64, visit func(name string, open func() (io.ReadCloser, error)) (done bool, err error)) error {
	if strings.HasSuffix(archive, ".zip") {
		zr, err := zip.OpenReader(archive)
		if err != nil {
			return err
		}
		defer zr.Close()
		for _, f := range zr.File {
			if !f.Mode().IsRegular() {
				continue
			}
			if done, err := visit(f.Name, f.Open); done || err != nil {
				return err
			}
		}
		return nil
	}
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	// The files before the wanted one are inflated too.
	tr := tar.NewReader(&boundedReader{r: gz, left: 4 * limit})
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s: %w", filepath.Base(archive), err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		open := func() (io.ReadCloser, error) { return io.NopCloser(tr), nil }
		if done, err := visit(hdr.Name, open); done || err != nil {
			return err
		}
	}
}

// boundedReader gives an error when more than left bytes are read.
type boundedReader struct {
	r    io.Reader
	left int64
}

func (b *boundedReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if b.left -= int64(n); b.left < 0 {
		return 0, errors.New("the content is too large")
	}
	return n, err
}

// writeEntry writes an entry of an archive to dest.
func writeEntry(archive, name string, open func() (io.ReadCloser, error), dest string, limit int64) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return err
	}
	src, err := open()
	if err != nil {
		return err
	}
	defer src.Close()
	out, err := createPart(dest)
	if err != nil {
		return err
	}
	tmp := out.Name()
	n, err := io.Copy(out, io.LimitReader(src, limit+1))
	if err == nil {
		err = out.Chmod(0o700) // a program
	}
	if err == nil && n > limit {
		err = fmt.Errorf("%s in %s is larger than %d bytes", path.Base(name), filepath.Base(archive), limit)
	}
	// Closing a written file can report a late write error: a binary that is
	// not complete must not be renamed into place.
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return putPart(tmp, dest)
}
