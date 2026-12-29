// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package artifacts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strings"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// errRedirect marks a redirect that a download does not follow.
var errRedirect = errors.New("redirect refused")

// Program returns the file of a program of the plan for a platform, after
// extract; SHA256 is the digest of that file, which the node gets. auth of p
// must be decrypted. A download is cached by its digest, so any number of
// nodes and applies need it once.
func (r *Resolver) Program(ctx context.Context, p *config.ProgramConfig, goos, arch, libc string) (*File, error) {
	return r.memo("program/"+p.Name+"/"+Platform(goos, arch, libc), func() (*File, error) {
		f, err := r.program(ctx, p, goos, arch, libc)
		if err != nil {
			return nil, fmt.Errorf("programs[%s] for %s: %w", p.Name, Platform(goos, arch, libc), err)
		}
		return f, nil
	})
}

func (r *Resolver) program(ctx context.Context, p *config.ProgramConfig, goos, arch, libc string) (*File, error) {
	musl := libc == LibcMusl
	platform, location := p.Platform(goos, arch, musl), p.Location(goos, arch, musl)
	want, err := p.Digest(platform)
	if err != nil {
		return nil, err
	}
	if p.ChecksumSHA256 != "" {
		if first := r.firstUse("program/"+p.Name, location, platform); first.file != location {
			return nil, fmt.Errorf("checksum_sha256 is the digest of one file, but the nodes need those of %[1]s and %[2]s: "+
				"give checksums_sha256 with the digest of each (keys %[1]s, %[2]s)", first.platform, platform)
		}
	}
	var file *File
	if p.URL != "" {
		file, err = r.programDownload(ctx, p, location, want)
	} else {
		file = &File{Path: r.plan.ResolveLocalPath(location)}
		if err = verifyOptional(file.Path, want); err == nil {
			file, err = fileWithDigest(file.Path)
		}
	}
	if err != nil || p.Extract == "" {
		return file, err
	}
	// The digest of the archive and what is taken out of it name the result.
	// Windows can take another file of the same archive.
	key := sha256.Sum256([]byte(p.Extract + map[bool]string{true: "\x00windows"}[goos == "windows"]))
	dest := filepath.Join(r.programDir(file.SHA256), "extract-"+hex.EncodeToString(key[:8]))
	return r.memo("extract/"+dest, func() (*File, error) {
		if err := extractProgram(file.Path, p.Extract, goos, dest, r.maxBytes); err != nil {
			return nil, err
		}
		return fileWithDigest(dest)
	})
}

// programDir is the cache directory of the program file with a digest.
func (r *Resolver) programDir(sum string) string { return filepath.Join(r.cacheDir, "programs", sum) }

func (r *Resolver) programDownload(ctx context.Context, p *config.ProgramConfig, location, want string) (*File, error) {
	u, err := url.Parse(location)
	if err != nil {
		return nil, errors.New("the url cannot be read")
	}
	src := source{url: location, client: programClient(r.client), private: true, auth: p.Auth}
	// The query of a URL can have a token.
	u.RawQuery, u.Fragment = "", ""
	src.shown = u.String()
	// The kind of an archive is known by the end of its name.
	name := "download"
	if strings.HasSuffix(u.Path, ".zip") {
		name = "download.zip"
	}
	dest := filepath.Join(r.programDir(want), name)
	// Nodes of several platforms, and several programs, can share an archive.
	unlock := r.fileLock(dest)
	defer unlock()
	file, err := r.downloadFrom(ctx, src, dest, want)
	if err != nil {
		return nil, err
	}
	return &File{Path: file, SHA256: want}, nil
}

// programClient is c with the rules for the redirects of a program: https
// only, and the credentials go to no other host. (The standard client sends
// them to the subdomains of the host, and to its other ports.)
func programClient(c *http.Client) *http.Client {
	res := *c
	res.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("%w: more than 10 redirects", errRedirect)
		}
		if req.URL.Scheme != "https" {
			return fmt.Errorf("%w: %s sends to an address without https", errRedirect, via[len(via)-1].URL.Host)
		}
		if hostPort(req.URL) != hostPort(via[0].URL) {
			req.Header.Del("Authorization")
		}
		// The query of the last address can have a token.
		req.Header.Del("Referer")
		return nil
	}
	return &res
}

func hostPort(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = "443"
	}
	return strings.ToLower(u.Hostname()) + ":" + port
}

// extractProgram takes one file out of an archive: the one with the name
// extract, or whose path there ends with it. For Windows extract can leave
// out the .exe, and the file with .exe goes first: the other one is for
// another system when the archive has both. Nothing of the archive names a file on this machine.
func extractProgram(archive, extract, goos, dest string, limit int64) error {
	wanted := []string{extract}
	if goos == "windows" {
		wanted = []string{extract + ".exe", extract}
	}
	found := make([][]string, len(wanted))
	err := walkArchive(archive, limit, func(name string, _ func() (io.ReadCloser, error)) (bool, error) {
		for i, w := range wanted {
			if strings.HasSuffix("/"+path.Clean(name), "/"+w) {
				found[i] = append(found[i], name)
			}
		}
		return false, nil
	})
	if err != nil {
		return err
	}
	for i, names := range found {
		switch len(names) {
		case 0:
			continue
		case 1:
			return walkArchive(archive, limit, func(name string, open func() (io.ReadCloser, error)) (bool, error) {
				if name != names[0] {
					return false, nil
				}
				return true, writeEntry(archive, name, open, dest, limit)
			})
		}
		return fmt.Errorf("the archive has %d files %s (%q, %q): give more of the path in extract", len(names), wanted[i], names[0], names[1])
	}
	return fmt.Errorf("the archive has no file %s", extract)
}
