// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"archive/tar"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: a hashed known_hosts entry is HMAC-SHA1 by its format
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/client"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/transport"
	githttp "github.com/go-git/go-git/v6/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v6/plumbing/transport/ssh"
	"github.com/go-git/go-git/v6/storage/memory"

	"github.com/bacanoo-io/norca-deployer/internal/netpath"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const (
	// fetchTimeout bounds a fetch.
	fetchTimeout = 3 * time.Minute

	// The limits of a stack directory in memory, those of the archive the
	// servers take. A repository is fetched by anyone who can push to it.
	maxStackBytes = 64 << 20
	maxStackFiles = 4096

	// maxCloneBytes bounds what a clone over HTTP reads: the pack is held
	// in memory before the stack directory can be cut out of it and before
	// the signature is checked, so anyone who can push could fill it.
	maxCloneBytes = 512 << 20
)

var (
	commitRe   = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	zeroCommit = regexp.MustCompile(`^0+$`)

	// sensitiveHeaders must not follow a redirect to another host.
	sensitiveHeaders = []string{"Authorization", "PRIVATE-TOKEN"}
)

// FetchStackInMemory fetches the stack directory of a repository purely into
// memory: the files below the subpath, which has the stack.hcl at its root,
// and those below the layers the options name.
func FetchStackInMemory(ctx context.Context, opts *FetchOptions) (*FetchResult, error) {
	if opts.URL == "" {
		return nil, errors.New("repository URL is required")
	}
	filter, err := fetchFilterOf(opts)
	if err != nil {
		return nil, err
	}
	subpath := filter.subpath

	if err := CheckVerifyKeys(opts.VerifyKeys); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	ref := resolveRef(opts)
	provider := fetchProvider(opts)

	// 1. Direct HTTP tarball archive streaming, without packfile overhead.
	// An archive has no signatures: a verified stack is always cloned.
	var archiveErr error
	if len(opts.VerifyKeys) == 0 {
		var files, layers map[string][]byte
		var commit string
		files, layers, commit, archiveErr = fetchArchiveStream(ctx, provider, opts, ref, filter)
		if archiveErr == nil && len(files) > 0 {
			res, err := buildFetchResult(provider, namedRef(opts, defaultBranch), subpath, commitOf(opts, commit), files, opts.RootFile)
			if err != nil {
				return nil, err
			}
			res.Layers = layers
			return res, nil
		}
	}

	// 2. Fallback: generic in-memory clone with go-git/v6.
	c, err := fetchWithGoGit(ctx, opts, filter)
	if err != nil {
		if archiveErr != nil {
			return nil, fmt.Errorf("in-memory fetch failed for %s (%s): archive: %w; clone: %w", SanitizeURL(opts.URL), ref, archiveErr, err)
		}
		return nil, fmt.Errorf("in-memory fetch failed for %s (%s): %w", SanitizeURL(opts.URL), ref, err)
	}
	res, err := buildFetchResult(provider, namedRef(opts, c.head), subpath, c.commit, c.files, opts.RootFile)
	if err != nil {
		return nil, err
	}
	res.Layers = c.layers
	res.Signer, res.Signed = c.signer, c.signed
	if archiveErr != nil && !errors.Is(archiveErr, errNoArchiveAPI) {
		// A host whose archive API is not where it was looked for: said,
		// not hidden behind the clone.
		res.ArchiveError = archiveErr.Error()
	}
	return res, nil
}

// errNoArchiveAPI is a repository URL that no archive API serves (SSH, a
// file): it is cloned without a word.
var errNoArchiveAPI = errors.New("no archive API for this URL")

// fetchProvider is the provider whose API a fetch asks: the one of the
// options, else the one the host of the URL suggests.
func fetchProvider(opts *FetchOptions) string {
	if p := strings.ToLower(opts.Provider); p != "" {
		return p
	}

	return detectProvider(opts.URL)
}

// hasArchiveAPI reports whether an archive API may serve the repository at
// rawURL: an http or https one.
func hasArchiveAPI(rawURL string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https")
}

// ArchiveRoot returns the URL below which the fetch of a binding asks the
// archive API of its forge for the stack, sending the token of the
// repository (buildArchiveURLAndHeaders); ok is false for a repository URL
// no archive API serves. norca-gitops checks it against the allowed_urls of
// the repository's secret before the token is used.
func ArchiveRoot(b *config.GitOpsBinding) (root string, ok bool, err error) {
	opts := FetchOptionsFor(b)
	if !hasArchiveAPI(opts.URL) {
		return "", false, nil
	}

	root, err = archiveRoot(fetchProvider(opts), opts)
	if err != nil {
		return "", false, err
	}

	return root, true, nil
}

// defaultBranch is the branch a binding follows when it names no branch,
// ref or tag: on every path, the archive, the clone, the poll and the
// webhook filter, whatever the default branch of the repository is.
const defaultBranch = "main"

// noBranch is the error of a branch the repository does not have; for a
// binding that names none, it says to name one.
func noBranch(branch string) error {
	if branch == "" {
		return fmt.Errorf("the repository has no branch %s, which a binding without branch, ref or tag follows: set branch: %w", defaultBranch, ErrNoHead)
	}
	return fmt.Errorf("branch %s: %w", branch, ErrNoHead)
}

// resolveRef returns what to fetch: a commit, then a ref, a tag or a branch.
func resolveRef(opts *FetchOptions) string {
	if wantedCommit(opts) != "" {
		return opts.CommitSHA
	}
	return namedRef(opts, defaultBranch)
}

// namedRef returns the ref, the tag or the branch the options name. They
// name none when they name only a commit, and fallback is what was fetched
// when they name nothing.
func namedRef(opts *FetchOptions, fallback string) string {
	switch {
	case opts.Ref != "":
		return opts.Ref
	case opts.Tag != "":
		return opts.Tag
	case opts.Branch != "":
		return opts.Branch
	case wantedCommit(opts) != "":
		return ""
	}
	return fallback
}

func wantedCommit(opts *FetchOptions) string {
	if zeroCommit.MatchString(opts.CommitSHA) {
		return ""
	}
	return opts.CommitSHA
}

func commitOf(opts *FetchOptions, fetched string) string {
	if c := wantedCommit(opts); c != "" {
		return c
	}
	return fetched
}

// fetchFilter sorts the files of a repository a fetch keeps: those below
// the subpath, by their paths below it, and the others below a layer, by
// their paths in the repository.
type fetchFilter struct {
	subpath string
	layers  []string
}

// fetchFilterOf is the filter of the fetch options: their subpath and
// layers, cleaned.
func fetchFilterOf(opts *FetchOptions) (fetchFilter, error) {
	subpath, err := cleanSubpath(opts.Subpath)
	if err != nil {
		return fetchFilter{}, err
	}
	f := fetchFilter{subpath: subpath}
	for _, l := range opts.Layers {
		layer, err := cleanSubpath(l)
		if err != nil {
			return fetchFilter{}, fmt.Errorf("layer: %w", err)
		}
		f.layers = append(f.layers, layer)
	}
	return f, nil
}

// place is where a file of the repository goes: below the subpath (layer
// false) or below a layer, with its path there; ok is false for a file the
// fetch leaves.
func (f fetchFilter) place(name string) (rel string, layer, ok bool) {
	if rel, ok := belowSubpath(name, f.subpath); ok {
		return rel, false, true
	}
	for _, l := range f.layers {
		if _, ok := belowSubpath(name, l); ok {
			return name, true, true
		}
	}
	return "", false, false
}

// cleanSubpath normalizes a subpath relative to the repository root and
// refuses one that leaves it.
func cleanSubpath(subpath string) (string, error) {
	cleaned := path.Clean("/" + strings.ReplaceAll(subpath, `\`, "/"))
	if slices.Contains(strings.Split(subpath, "/"), "..") {
		return "", fmt.Errorf("subpath %q leaves the repository", subpath)
	}
	return strings.TrimPrefix(cleaned, "/"), nil
}

// repoHostPath returns the host and path of a repository URL, also of the scp
// form git@host:owner/repo.git.
func repoHostPath(repoURL string) (string, string) {
	if !strings.Contains(repoURL, "://") {
		if at := strings.Index(repoURL, "@"); at >= 0 {
			repoURL = repoURL[at+1:]
		}
		host, p, ok := strings.Cut(repoURL, ":")
		if !ok {
			return "", ""
		}
		return strings.ToLower(host), p
	}
	u, err := url.Parse(repoURL)
	if err != nil {
		return "", ""
	}
	return strings.ToLower(u.Hostname()), u.Path
}

// repoPath returns the owner/repo path of a URL in a comparable form.
func repoPath(repoURL string) string {
	_, p := repoHostPath(repoURL)
	return strings.ToLower(strings.TrimSuffix(strings.Trim(p, "/"), ".git"))
}

// DetectProvider guesses the provider of a repository URL that names none,
// from its host, never from its path: github.com, a host with "gitlab" or
// "gitea" in its name, else forgejo.
func DetectProvider(repoURL string) string {
	return detectProvider(repoURL)
}

// detectProvider guesses the provider from the host, never from the path of
// a repository.
func detectProvider(repoURL string) string {
	host, _ := repoHostPath(repoURL)
	switch {
	case host == "github.com" || strings.HasSuffix(host, ".github.com"):
		return "github"
	case strings.Contains(host, "gitlab"):
		return "gitlab"
	case strings.Contains(host, "gitea"):
		return "gitea"
	}
	return "forgejo"
}

// userinfoRe is the user part of a URL that can't be parsed.
var userinfoRe = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9+.-]*://)[^/?#]*@`)

// SanitizeURL removes the credentials of a URL, for a log, an error and the
// origin the servers record. The user of an SSH URL is part of its address
// (ssh://git@host/...) and stays; its password does not.
func SanitizeURL(repoURL string) string {
	u, err := url.Parse(repoURL)
	switch {
	case err != nil:
		// A credential may be why it can't be parsed.
		return userinfoRe.ReplaceAllString(repoURL, "$1")
	case u.User == nil:
		return repoURL
	case u.Scheme == "ssh":
		if _, secret := u.User.Password(); !secret {
			return repoURL
		}
		u.User = url.User(u.User.Username())
	default:
		u.User = nil
	}
	return u.String()
}

func buildHTTPClient(tlsCfg *TLSConfig, path *netpath.Path) *http.Client {
	var tConfig *tls.Config
	if tlsCfg != nil {
		tConfig = &tls.Config{
			InsecureSkipVerify: tlsCfg.InsecureSkipVerify, //nolint:gosec // G402: --insecure-skip-tls-verify is the user's explicit choice
		}
		if tlsCfg.CACertPEM != "" {
			pool, _ := x509.SystemCertPool()
			if pool == nil {
				pool = x509.NewCertPool()
			}
			pool.AppendCertsFromPEM([]byte(tlsCfg.CACertPEM))
			if path != nil && path.Profile != nil && path.Profile.CACertPEM != "" {
				// A proxy that inspects TLS signs with its own CA.
				pool.AppendCertsFromPEM([]byte(path.Profile.CACertPEM))
			}
			tConfig.RootCAs = pool
		}
	}

	var transport *http.Transport
	if path != nil {
		// The connection layer says the hop: the environment is not read.
		transport = netpath.Transport(path, tConfig)
	} else {
		transport = &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: tConfig}
	}

	return &http.Client{
		Transport:     transport,
		Timeout:       fetchTimeout,
		CheckRedirect: stripCredentialsOnRedirect,
	}
}

// stripCredentialsOnRedirect drops the credentials when a redirect leaves the
// first host (GitHub to AWS S3) or goes from https to http. net/http only
// does this for the standard headers, not for PRIVATE-TOKEN.
func stripCredentialsOnRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	first := via[0].URL
	if req.URL.Host != first.Host || (first.Scheme == "https" && req.URL.Scheme != "https") {
		for _, h := range sensitiveHeaders {
			req.Header.Del(h)
		}
	}
	return nil
}

func fetchArchiveStream(ctx context.Context, provider string, opts *FetchOptions, ref string, filter fetchFilter) (files, layers map[string][]byte, commit string, err error) {
	if !hasArchiveAPI(opts.URL) {
		return nil, nil, "", errNoArchiveAPI
	}
	archiveURL, headers, err := buildArchiveURLAndHeaders(provider, opts, ref)
	if err != nil {
		return nil, nil, "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, archiveURL, nil)
	if err != nil {
		return nil, nil, "", err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := buildHTTPClient(opts.TLS, opts.Path).Do(req)
	if err != nil {
		return nil, nil, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, nil, "", fmt.Errorf("archive endpoint returned HTTP %d", resp.StatusCode)
	}
	return extractTarGzStream(resp.Body, filter)
}

// archiveRoot returns the URL of the repository in the archive API of its
// forge: every archive request of a fetch lies below it.
func archiveRoot(provider string, opts *FetchOptions) (string, error) {
	u, err := url.Parse(opts.URL)
	if err != nil {
		return "", err
	}

	trimmedPath := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	baseURL := fmt.Sprintf("%s://%s", u.Scheme, u.Host)

	switch provider {
	case "forgejo", "gitea":
		// Forgejo & Gitea: /api/v1/repos/{owner}/{repo}. A repository is
		// owner/repo, the last two segments of the path; what comes before
		// them is the prefix the forge is served under, and its API is under
		// it too.
		prefix, ownerRepo := "", trimmedPath
		if segments := strings.Split(trimmedPath, "/"); len(segments) > 2 {
			prefix = "/" + strings.Join(segments[:len(segments)-2], "/")
			ownerRepo = strings.Join(segments[len(segments)-2:], "/")
		}
		return fmt.Sprintf("%s%s/api/v1/repos/%s", baseURL, prefix, ownerRepo), nil

	case "github":
		// GitHub: api.github.com/repos/{owner}/{repo}. A GitHub Enterprise
		// Server has its API on its own host: the token of a repository must
		// never go to any other.
		apiBase := opts.APIURL
		if apiBase == "" {
			if u.Hostname() == "github.com" {
				apiBase = "https://api.github.com"
			} else {
				apiBase = baseURL + "/api/v3"
			}
		}
		return fmt.Sprintf("%s/repos/%s", strings.TrimSuffix(apiBase, "/"), trimmedPath), nil

	case "gitlab":
		// GitLab: /api/v4/projects/{encoded_project_path}.
		project := strings.Trim(opts.ProjectPath, "/")
		if project == "" {
			project = trimmedPath
		}
		apiBase := opts.APIURL
		if apiBase == "" {
			apiBase = baseURL + "/api/v4"
		}
		return fmt.Sprintf("%s/projects/%s", strings.TrimSuffix(apiBase, "/"), url.PathEscape(project)), nil
	}

	return "", fmt.Errorf("unsupported archive provider: %s", provider)
}

func buildArchiveURLAndHeaders(provider string, opts *FetchOptions, ref string) (string, map[string]string, error) {
	root, err := archiveRoot(provider, opts)
	if err != nil {
		return "", nil, err
	}

	token := ""
	if opts.Auth != nil {
		if opts.Auth.Token != "" {
			token = opts.Auth.Token
		} else if opts.Auth.Password != "" {
			token = opts.Auth.Password
		}
	}

	headers := make(map[string]string)

	switch provider {
	case "forgejo", "gitea":
		// Forgejo & Gitea: {root}/archive/{ref}.tar.gz.
		if token != "" {
			headers["Authorization"] = "token " + token
		}
		return fmt.Sprintf("%s/archive/%s.tar.gz", root, url.PathEscape(ref)), headers, nil

	case "github":
		// GitHub: {root}/tarball/{ref}.
		headers["Accept"] = "application/vnd.github+json"
		if token != "" {
			headers["Authorization"] = "Bearer " + token
		}
		return fmt.Sprintf("%s/tarball/%s", root, url.PathEscape(ref)), headers, nil
	}

	// GitLab (archiveRoot knows no other): {root}/repository/archive.tar.gz?sha={ref}.
	if token != "" {
		headers["PRIVATE-TOKEN"] = token
	}
	return fmt.Sprintf("%s/repository/archive.tar.gz?sha=%s", root, url.QueryEscape(ref)), headers, nil
}

// stackSpace counts what a stack directory takes in memory.
type stackSpace struct {
	files int
	bytes int64
}

func (s *stackSpace) add(size int64) error {
	s.files++
	s.bytes += size
	if s.files > maxStackFiles {
		return fmt.Errorf("the stack directory has more than %d files", maxStackFiles)
	}
	if s.bytes > maxStackBytes {
		return fmt.Errorf("the stack directory is larger than %d MiB", maxStackBytes>>20)
	}
	return nil
}

// extractTarGzStream reads the files the filter keeps, whose subpath and
// layers cleanSubpath has normalized: those below the subpath, and those of
// the layers by their paths in the repository (nil without layers). git
// archive stores the commit in the global PAX header.
func extractTarGzStream(body io.Reader, filter fetchFilter) (files, layers map[string][]byte, commit string, err error) {
	gz, err := gzip.NewReader(body)
	if err != nil {
		return nil, nil, "", err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	files = make(map[string][]byte)
	var space stackSpace

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, "", err
		}

		if hdr.Typeflag == tar.TypeXGlobalHeader {
			if c := hdr.PAXRecords["comment"]; commitRe.MatchString(c) {
				commit = c
			}
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}

		// Most archives have a top-level directory prefix: repo-ref/file
		name := path.Clean(strings.ReplaceAll(hdr.Name, `\`, "/"))
		if strings.HasPrefix(name, "../") || strings.HasPrefix(name, "/") {
			continue
		}
		relPath := name
		if _, rest, ok := strings.Cut(name, "/"); ok {
			relPath = rest
		}
		relPath, layer, ok := filter.place(relPath)
		if !ok {
			continue
		}
		// A name that cleans to the directory itself or leaves it (a/..,
		// x/../..) would hide the other files or a path outside: no Git
		// host makes one.
		if relPath == "." || !fs.ValidPath(relPath) {
			return nil, nil, "", fmt.Errorf("the archive has the entry %q, which is no file below the directory", hdr.Name)
		}

		if err := space.add(hdr.Size); err != nil {
			return nil, nil, "", err
		}
		// The size in the header is what the reader returns at most.
		content, err := io.ReadAll(tr)
		if err != nil {
			return nil, nil, "", err
		}
		if !layer {
			files[relPath] = content
			continue
		}
		if layers == nil {
			layers = make(map[string][]byte)
		}
		layers[relPath] = content
	}

	return files, layers, commit, nil
}

// belowSubpath returns the path of a file relative to subpath, if it is in it.
func belowSubpath(name, subpath string) (string, bool) {
	if subpath == "" {
		return name, name != ""
	}
	rel, ok := strings.CutPrefix(name, subpath+"/")
	return rel, ok && rel != ""
}

// sshAuth builds the SSH credentials of a repository. The known hosts stay in
// memory; without them go-git uses the known_hosts files of the user.
func sshAuth(auth *AuthCredentials, repoURL string) (client.SSHAuth, error) {
	user := auth.Username
	if user == "" {
		user = "git"
		if u, err := url.Parse(repoURL); err == nil && u.User != nil && u.User.Username() != "" {
			user = u.User.Username()
		}
	}
	keys, err := gitssh.NewPublicKeys(user, []byte(auth.SSHPrivateKey), auth.Password)
	if err != nil {
		return nil, fmt.Errorf("the SSH private key does not parse (%w)", err)
	}
	if auth.KnownHosts == "" {
		return keys, nil
	}
	known, err := parseKnownHosts(auth.KnownHosts)
	if err != nil {
		return nil, err
	}
	keys.HostKeyCallback = known.check
	return &knownHostsAuth{PublicKeys: keys, known: known}, nil
}

// knownHostsAuth is the SSH authentication of a repository with known hosts
// in memory. It names the host key algorithms of the keys it knows: without
// them go-git takes them from the known_hosts files of the user, and fails
// when there are none ("unable to find any valid known_hosts file") or lets
// the client ask for a key type the lines do not have.
type knownHostsAuth struct {
	*gitssh.PublicKeys
	known *knownHosts
}

// ClientConfig implements client.SSHAuth.
func (a *knownHostsAuth) ClientConfig(ctx context.Context, req *transport.Request) (*gossh.ClientConfig, error) {
	cfg, err := a.PublicKeys.ClientConfig(ctx, req)
	if err != nil {
		return nil, err
	}
	host := ""
	if req != nil && req.URL != nil {
		host = net.JoinHostPort(req.URL.Hostname(), cmp.Or(req.URL.Port(), "22"))
	}
	cfg.HostKeyAlgorithms = a.known.algorithms(host)
	return cfg, nil
}

// knownHosts are known_hosts lines in memory, read as ssh reads them: a key
// under @revoked is refused for every host, a line under @cert-authority
// names no host key (host certificates are not taken), and a hashed host
// (|1|salt|hash, as ssh-keyscan -H writes it) is matched by its HMAC.
type knownHosts struct {
	entries []knownHostsEntry
	revoked map[string]bool
}

type knownHostsEntry struct {
	hosts []string
	key   gossh.PublicKey
}

func parseKnownHosts(lines string) (*knownHosts, error) {
	k := &knownHosts{revoked: map[string]bool{}}
	rest := []byte(lines)
	for len(rest) > 0 {
		marker, hosts, key, _, next, err := gossh.ParseKnownHosts(rest)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("known_hosts: %w", err)
		}
		rest = next
		switch marker {
		case "revoked":
			k.revoked[string(key.Marshal())] = true
		case "":
			k.entries = append(k.entries, knownHostsEntry{hosts: hosts, key: key})
		}
	}
	if len(k.entries) == 0 {
		return nil, errors.New("known_hosts: no host keys")
	}
	return k, nil
}

// knownHostsCallback checks host keys against known_hosts lines in memory.
func knownHostsCallback(lines string) (gossh.HostKeyCallback, error) {
	k, err := parseKnownHosts(lines)
	if err != nil {
		return nil, err
	}
	return k.check, nil
}

// check is the gossh.HostKeyCallback of the lines.
func (k *knownHosts) check(hostname string, _ net.Addr, key gossh.PublicKey) error {
	if k.revoked[string(key.Marshal())] {
		return fmt.Errorf("host key of %s is revoked in known_hosts", hostname)
	}
	for _, e := range k.forHost(hostname) {
		if string(e.key.Marshal()) == string(key.Marshal()) {
			return nil
		}
	}
	return fmt.Errorf("host key of %s is not in known_hosts", hostname)
}

// forHost returns the entries that name a host ("host:port").
func (k *knownHosts) forHost(hostname string) []knownHostsEntry {
	want := knownhosts.Normalize(hostname)
	var found []knownHostsEntry
	for _, e := range k.entries {
		if slices.ContainsFunc(e.hosts, func(h string) bool { return knownHostMatches(h, want) }) {
			found = append(found, e)
		}
	}
	return found
}

// algorithms returns the host key algorithms of the keys the lines have for
// a host ("host:port"), for ssh.ClientConfig.HostKeyAlgorithms. A host the
// lines do not name gets those of every key, so that the check, not the
// lookup of a known_hosts file, refuses it.
func (k *knownHosts) algorithms(hostname string) []string {
	entries := k.forHost(hostname)
	if len(entries) == 0 {
		entries = k.entries
	}
	var algos []string
	for _, e := range entries {
		if k.revoked[string(e.key.Marshal())] {
			continue
		}
		types := []string{e.key.Type()}
		if e.key.Type() == gossh.KeyAlgoRSA {
			// An RSA key signs with SHA-2 too.
			types = []string{gossh.KeyAlgoRSASHA512, gossh.KeyAlgoRSASHA256, gossh.KeyAlgoRSA}
		}
		for _, a := range types {
			if !slices.Contains(algos, a) {
				algos = append(algos, a)
			}
		}
	}
	return algos
}

// knownHostMatches tells whether a host of a known_hosts line is the
// normalized host want: by its text, or by its HMAC-SHA1 when it is hashed.
func knownHostMatches(host, want string) bool {
	hashed, ok := strings.CutPrefix(host, "|1|")
	if !ok {
		return knownhosts.Normalize(host) == want
	}
	salt64, hash64, ok := strings.Cut(hashed, "|")
	if !ok {
		return false
	}
	salt, err := base64.StdEncoding.DecodeString(salt64)
	if err != nil {
		return false
	}
	hash, err := base64.StdEncoding.DecodeString(hash64)
	if err != nil {
		return false
	}
	mac := hmac.New(sha1.New, salt)
	mac.Write([]byte(want))
	return hmac.Equal(mac.Sum(nil), hash)
}

func gitClientOptions(opts *FetchOptions) ([]client.Option, error) {
	var clientOpts []client.Option
	isHTTP := strings.HasPrefix(opts.URL, "http://") || strings.HasPrefix(opts.URL, "https://")
	if opts.Path != nil {
		// The connection layer: the git and ssh protocols dial through
		// the path.
		clientOpts = append(clientOpts, client.WithDialer(opts.Path.DialContext))
	}
	if isHTTP || opts.Path != nil {
		// HTTP(S) takes a client of its own: over the path, with the TLS
		// settings of the options (the client's own TLS options don't
		// reach it), and reading at most maxCloneBytes.
		c := buildHTTPClient(opts.TLS, opts.Path)
		c.Timeout = 0 // the context of the fetch bounds a clone
		c.Transport = &limitedTransport{base: c.Transport, left: maxCloneBytes}
		clientOpts = append(clientOpts, client.WithHTTPClient(c))
	}
	if a := opts.Auth; a != nil {
		if a.SSHPrivateKey != "" {
			auth, err := sshAuth(a, opts.URL)
			if err != nil {
				return nil, err
			}
			clientOpts = append(clientOpts, client.WithSSHAuth(auth))
		}
		user, pass := a.Username, a.Password
		if a.Token != "" {
			if user == "" {
				user = "oauth2"
			}
			pass = a.Token
		}
		if user != "" || pass != "" {
			clientOpts = append(clientOpts, client.WithHTTPAuth(&githttp.BasicAuth{Username: user, Password: pass}))
		}
	}
	if opts.TLS != nil && opts.Path == nil && !isHTTP {
		if opts.TLS.InsecureSkipVerify {
			clientOpts = append(clientOpts, client.WithInsecureSkipTLS())
		}
		if opts.TLS.CACertPEM != "" {
			clientOpts = append(clientOpts, client.WithCABundle([]byte(opts.TLS.CACertPEM)))
		}
	}
	return clientOpts, nil
}

// cloned is what a clone fetched.
type cloned struct {
	files map[string][]byte
	// layers are the files of the layers, by their paths in the
	// repository; nil without layers.
	layers map[string][]byte
	commit string
	// head is the branch the clone checked out when the options name
	// nothing: the default branch of the repository.
	head string
	// signer and signed say who signed what, when it was verified.
	signer, signed string
}

func fetchWithGoGit(ctx context.Context, opts *FetchOptions, filter fetchFilter) (*cloned, error) {
	clientOpts, err := gitClientOptions(opts)
	if err != nil {
		return nil, err
	}
	cloneOpts := &git.CloneOptions{URL: opts.URL, ClientOptions: clientOpts}

	// A branch or tag needs only its tip; any other revision needs the
	// history to be found in.
	revision := wantedCommit(opts)
	if revision == "" {
		revision = opts.Ref
	}
	if revision == "" {
		cloneOpts.SingleBranch = true
		cloneOpts.Depth = 1
		cloneOpts.Tags = git.NoTags
		if opts.Tag != "" {
			cloneOpts.ReferenceName = plumbing.NewTagReferenceName(opts.Tag)
		} else {
			// Options that name nothing follow main, as the archive, the
			// poll and the webhook filter do: never the remote's HEAD.
			cloneOpts.ReferenceName = plumbing.NewBranchReferenceName(cmp.Or(opts.Branch, defaultBranch))
		}
	} else {
		cloneOpts.Tags = git.AllTags
	}

	// Clone strictly into RAM.
	repo, err := git.CloneContext(ctx, memory.NewStorage(), memfs.New(), cloneOpts)
	if err != nil {
		// A branch that the remote lacks, or a remote without any branch.
		missing := errors.Is(err, git.ErrRemoteRefNotFound) || errors.Is(err, plumbing.ErrReferenceNotFound) ||
			errors.Is(err, transport.ErrEmptyRemoteRepository)
		if revision == "" && opts.Tag == "" && missing {
			return nil, noBranch(opts.Branch)
		}
		return nil, err
	}

	res := &cloned{}
	var hash plumbing.Hash
	if revision == "" {
		head, err := repo.Head()
		if err != nil {
			return nil, err
		}
		hash = head.Hash()
		if head.Name().IsBranch() {
			res.head = head.Name().Short()
		}
	} else if wantedCommit(opts) != "" {
		h, err := repo.ResolveRevision(plumbing.Revision(revision))
		if err != nil {
			return nil, fmt.Errorf("revision %s: %w", revision, err)
		}
		hash = *h
	} else if hash, err = clonedRef(repo, revision); err != nil {
		return nil, err
	}

	// The head of an annotated tag can be the tag.
	var commit *object.Commit
	if tag, err := repo.TagObject(hash); err == nil {
		commit, err = tag.Commit()
		if err != nil {
			return nil, err
		}
	} else if commit, err = repo.CommitObject(hash); err != nil {
		return nil, err
	}
	res.commit = commit.Hash.String()

	if len(opts.VerifyKeys) > 0 {
		tags, err := signingTags(repo, opts)
		if err != nil {
			return nil, err
		}
		if res.signer, res.signed, err = verifySignature(repo, commit, tags, opts.VerifyKeys); err != nil {
			return nil, fmt.Errorf("signature verification failed: %w", err)
		}
	}

	tree, err := commit.Tree()
	if err != nil {
		return nil, err
	}

	files := make(map[string][]byte)
	var space stackSpace
	err = tree.Files().ForEach(func(f *object.File) error {
		relPath, layer, ok := filter.place(f.Name)
		// A symbolic link is skipped, as the archive path skips it: its
		// blob is the link target, not a file of the stack, and a stack
		// must be the same whether it was cloned or read from an archive.
		if !ok || f.Mode == filemode.Symlink {
			return nil
		}
		if err := space.add(f.Size); err != nil {
			return err
		}
		reader, err := f.Reader()
		if err != nil {
			return err
		}
		defer reader.Close()

		data, err := io.ReadAll(reader)
		if err != nil {
			return err
		}
		if !layer {
			files[relPath] = data
			return nil
		}
		if res.layers == nil {
			res.layers = make(map[string][]byte)
		}
		res.layers[relPath] = data
		return nil
	})
	if err != nil {
		return nil, err
	}
	res.files = files
	return res, nil
}

// clonedRef finds a ref of a binding in a clone by the rule of the poll
// (refNames): a reference by its name, never a bare name as the start of a
// hash; a whole commit ID last. The branches of a clone are those of the
// remote.
func clonedRef(repo *git.Repository, ref string) (plumbing.Hash, error) {
	for _, name := range refNames(ref) {
		if branch, ok := strings.CutPrefix(name, "refs/heads/"); ok {
			name = "refs/remotes/origin/" + branch
		}
		if r, err := repo.Reference(plumbing.ReferenceName(name), true); err == nil {
			return r.Hash(), nil
		}
	}
	if fullCommit.MatchString(ref) {
		return plumbing.NewHash(ref), nil
	}
	return plumbing.ZeroHash, fmt.Errorf("revision %s: %w", ref, ErrNoHead)
}

// clonedTag is the name of the tag a ref of a binding stands for in a clone,
// by the rule of clonedRef; empty when the ref is a branch, a commit or not
// there.
func clonedTag(repo *git.Repository, ref string) string {
	for _, name := range refNames(ref) {
		lookup := name
		if branch, ok := strings.CutPrefix(name, "refs/heads/"); ok {
			lookup = "refs/remotes/origin/" + branch
		}
		if _, err := repo.Reference(plumbing.ReferenceName(lookup), true); err == nil {
			tag, _ := strings.CutPrefix(name, "refs/tags/")
			if tag == name {
				return ""
			}
			return tag
		}
	}
	return ""
}

// signingTags are the tags of a clone whose signature counts for a fetch: the
// tag that the options name, by itself or as their ref, also when the commit
// is pinned (the poll, a heal, a rollback), and those of SigningTags. A tag
// signs only the commit it points at (verifySignature).
func signingTags(repo *git.Repository, opts *FetchOptions) ([]string, error) {
	var names []string
	if opts.Tag != "" {
		names = append(names, opts.Tag)
	} else if opts.Ref != "" {
		if tag := clonedTag(repo, opts.Ref); tag != "" {
			names = append(names, tag)
		}
	}
	if len(opts.SigningTags) == 0 {
		return names, nil
	}

	refs, err := repo.Tags()
	if err != nil {
		return nil, fmt.Errorf("listing the tags of the clone: %w", err)
	}
	err = refs.ForEach(func(ref *plumbing.Reference) error {
		if name := ref.Name().Short(); matchAny(opts.SigningTags, name) {
			names = append(names, name)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing the tags of the clone: %w", err)
	}
	return names, nil
}

func buildFetchResult(provider, ref, subpath, commit string, files map[string][]byte, rootFile string) (*FetchResult, error) {
	if len(files) == 0 {
		return nil, errors.New("no files found in the repository or its subpath")
	}

	// The stack is at the root of the subpath: that is where the servers
	// are told it is. A tree has its manifest there.
	if rootFile == "" {
		rootFile = stackFile
	}
	if _, ok := files[rootFile]; !ok {
		what := "the directory of a stack"
		if rootFile != stackFile {
			what = "the root of a workbook"
		}
		return nil, fmt.Errorf("no %s in %q of the repository: the subpath is %s", rootFile, subpath, what)
	}

	return &FetchResult{Provider: provider, CommitSHA: commit, Ref: ref, Files: files, Subpath: subpath}, nil
}

// FetchOptionsFor returns the fetch options of a binding whose secrets are
// resolved.
func FetchOptionsFor(b *config.GitOpsBinding) *FetchOptions {
	repo := b.EffectiveRepo()
	opts := &FetchOptions{
		Provider: b.EffectiveProvider(),
		URL:      repo.URL,
		Branch:   repo.Branch,
		Ref:      repo.Ref,
		Subpath:  repo.Subpath,
		APIURL:   b.EffectiveAPIURL(),
		Auth: &AuthCredentials{
			Token:         repo.AuthSecret,
			SSHPrivateKey: repo.SSHPrivateKey,
			KnownHosts:    repo.KnownHosts,
		},
		TLS: &TLSConfig{
			InsecureSkipVerify: repo.InsecureSkipVerify,
			CACertPEM:          repo.CACertPEM,
		},
	}
	if b.GitLab != nil {
		opts.ProjectPath = b.GitLab.ProjectPath
	}
	if b.Verify.Active() {
		opts.VerifyKeys = b.Verify.PublicKeys
	}
	return opts
}

// PinnedOptions returns the fetch options of a commit that ran before
// (gitops rollback, the heal of a workbook). The tag it came with may be
// another one than the binding follows now, so every tag that filter_tags
// lets in may vouch for the commit: a push of the tag would run it too.
func PinnedOptions(b *config.GitOpsBinding, commit string) *FetchOptions {
	opts := FetchOptionsFor(b)
	opts.CommitSHA = commit
	if filtersChoose(b) {
		opts.SigningTags = b.Webhook.FilterTags
	}
	return opts
}

// errCloneTooLarge stops a clone that reads more than maxCloneBytes.
var errCloneTooLarge = fmt.Errorf("the repository sent more than %d MiB: a stack directory is fetched from a smaller repository, or from an archive of its host", maxCloneBytes>>20)

// limitedTransport bounds the bytes all the answers of one clone may
// carry together.
type limitedTransport struct {
	base http.RoundTripper
	mu   sync.Mutex
	left int64
}

func (t *limitedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &limitedBody{ReadCloser: resp.Body, t: t}
	return resp, nil
}

// limitedBody counts what it reads against the transport's budget.
type limitedBody struct {
	io.ReadCloser
	t *limitedTransport
}

func (b *limitedBody) Read(p []byte) (int, error) {
	b.t.mu.Lock()
	left := b.t.left
	b.t.mu.Unlock()
	if left <= 0 {
		return 0, errCloneTooLarge
	}
	if int64(len(p)) > left {
		p = p[:left]
	}
	n, err := b.ReadCloser.Read(p)
	b.t.mu.Lock()
	b.t.left -= int64(n)
	b.t.mu.Unlock()
	return n, err
}
