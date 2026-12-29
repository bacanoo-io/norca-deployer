// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing/fstest"

	"github.com/hashicorp/hcl/v2"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/credstore"
	"github.com/bacanoo-io/norca/rigger/fetch"
	"github.com/bacanoo-io/norca/rigger/host"
	"github.com/bacanoo-io/norca/rigger/source"
)

// A stack goes to the servers as one package, which the Rigger library of
// Norca packs (Engine.Package), as norca rigger stack apply packs it: the
// files of the stack, the modules and parts of every source it uses as its
// lock file pins them, fetched here, and the manifest of those sources with
// their digests and signatures. The servers evaluate exactly that package
// and check every source it records; they take no stack without it.

// stackFile is the file a directory must have at its root to be a stack.
const stackFile = "stack.hcl"

// GitCredentials returns the credentials of a git repository a source of a
// stack names (a module, a part, a registry), nil to read it anonymously.
type GitCredentials func(ctx context.Context, repository string) (*fetch.Credentials, error)

// Sources are where a program fetches the sources of the stacks it packs.
type Sources struct {
	// Cache is the directory the sources are fetched into and kept in
	// between runs, by repository and commit, as the rigger program keeps
	// its cache: a later run asks a repository only whether it changed.
	// "" fetches into a temporary directory, removed after each pack.
	Cache string

	// AllowLocal lets a source be a repository or a directory on the file
	// system of the machine that packs (a file:// URL, a path, dir://):
	// for a program a person runs; the operator, which packs for every
	// Binding author, only with -allow-file-urls.
	AllowLocal bool

	// LocalFlag is the flag that sets AllowLocal, which the refusal of a
	// local source names; "" names the operator's -allow-file-urls.
	LocalFlag string

	// Environment takes the credentials of the environment of the rigger
	// program (RIGGER_GIT_* and RIGGER_OCI_*) for a repository a binding
	// gives none for.
	Environment bool

	// Login takes the credentials of the person who runs the program for
	// a repository a binding gives none for, after those of the
	// environment: those rigger login keeps, and the ssh agent for an ssh
	// repository. Not for a program that runs unattended.
	Login bool
}

// PersonalSources are the sources of a program a person runs: local
// sources, and the credentials of the environment and of the person.
func PersonalSources(cache string) Sources {
	return Sources{Cache: cache, AllowLocal: true, Environment: true, Login: true}
}

// Packer packs the stacks of one run, each once: a plan, an apply, a
// status and a destroy of the same files in the run send the same package,
// packed by the first. Its sources are fetched once per run into the cache
// of its Sources. The zero Packer packs with a temporary cache, reads
// every source anonymously and refuses local ones. It is safe for
// concurrent use; one pack runs at a time. Close it when the run ends.
type Packer struct {
	sources Sources

	// git and route are those of a binding's repository, for its sources
	// on the same host (Runner.packerFor).
	git   GitCredentials
	route *sourceRoute

	// fetcher replaces the fetcher of the cache (tests).
	fetcher source.Fetcher

	mu    sync.Mutex
	cache *fetch.Fetcher
	packs map[[sha256.Size]byte]packed
}

// packed is a stack packed: the archive of its package, and the name of the
// stack its manifest records, which the servers name the stack by.
type packed struct {
	archive []byte
	stack   string
}

// NewPacker returns the packer of a run that fetches as s says.
func NewPacker(s Sources) *Packer {
	return &Packer{sources: s}
}

// Close ends the run of the packer: the idle connections to the binding's
// host, which its sources were fetched over, are closed. The packer packs
// no more after it.
func (p *Packer) Close() {
	if p != nil {
		p.route.close()
	}
}

// Pack packs the stack of files, by their paths below its directory, into
// the archive of the package the servers take; the same files packed again
// in the run give the archive of the first pack, without the warnings.
// The warnings of a pack (an unsigned version, an advisory) are returned
// with the archive.
func (p *Packer) Pack(ctx context.Context, files map[string][]byte) (archive []byte, warnings []string, err error) {
	return p.PackIn(ctx, files, "")
}

// PackIn is Pack for the stack in the directory dir of files, whose local
// modules and parts may be anywhere in them (../modules); "" is Pack.
func (p *Packer) PackIn(ctx context.Context, files map[string][]byte, dir string) (archive []byte, warnings []string, err error) {
	pk, warnings, err := p.packIn(ctx, files, dir)
	if err != nil {
		return nil, nil, err
	}

	return pk.archive, warnings, nil
}

// packIn is PackIn with the name of the stack the package records.
func (p *Packer) packIn(ctx context.Context, files map[string][]byte, dir string) (packed, []string, error) {
	if len(files) == 0 {
		return packed{}, nil, errors.New("the stack has no files")
	}

	dir = cmp.Or(dir, ".")

	key := filesDigest(files, dir)

	p.mu.Lock()
	defer p.mu.Unlock()

	if pk, ok := p.packs[key]; ok {
		return pk, nil, nil
	}

	pk, warnings, err := p.pack(ctx, mapFS(files), dir)
	if err != nil {
		return packed{}, nil, err
	}

	if p.packs == nil {
		p.packs = map[[sha256.Size]byte]packed{}
	}

	p.packs[key] = pk

	return pk, warnings, nil
}

// PackDir packs the stack in the directory dir of root, whose modules and
// parts may be anywhere in root (../modules).
func (p *Packer) PackDir(ctx context.Context, root fs.FS, dir string) (archive []byte, warnings []string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	pk, warnings, err := p.pack(ctx, root, dir)
	if err != nil {
		return nil, nil, err
	}

	return pk.archive, warnings, nil
}

// pack packs the stack in dir of root; p.mu is held.
func (p *Packer) pack(ctx context.Context, root fs.FS, dir string) (pk packed, warnings []string, err error) {
	var pkg *rigger.Package

	var diags hcl.Diagnostics

	asked, err := p.withEngine(ctx, func(ctx context.Context, eng *rigger.Engine) {
		pkg, diags = eng.Package(ctx, root, dir)
	})
	if err != nil {
		return packed{}, nil, err
	}

	if err := ctx.Err(); err != nil {
		// The end of the run, which the diagnostics only quote.
		return packed{}, nil, fmt.Errorf("the stack was not packed: %w", err)
	}

	if diags.HasErrors() {
		return packed{}, nil, fmt.Errorf("the stack was not packed: %w", stackError(asked, diags))
	}

	for _, d := range diags {
		warnings = append(warnings, diagText(d))
	}

	return packed{archive: pkg.Archive, stack: pkg.Manifest.Stack}, warnings, nil
}

// SyncLock resolves the sources of the stack in the directory dir of root,
// as norca rigger stack sync does, and returns its lock file: the versions
// a lock file of the stack pins stay, the others are resolved.
func (p *Packer) SyncLock(ctx context.Context, root fs.FS, dir string) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	var lock []byte

	var diags hcl.Diagnostics

	asked, err := p.withEngine(ctx, func(ctx context.Context, eng *rigger.Engine) {
		_, lock, diags = eng.SyncStack(ctx, root, dir, false)
	})
	if err != nil {
		return nil, err
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("the stack was not synced: %w", err)
	}

	if diags.HasErrors() {
		return nil, fmt.Errorf("the stack was not synced: %w", stackError(asked, diags))
	}

	return lock, nil
}

// Validate evaluates the stack of files without a cluster, as rigger stack
// validate does: with the values of over put over each value file of the
// stack (values/*.vars.hcl, examples/*.vars.hcl), or with them alone when
// it has none. over holds the values as the servers get them, in JSON;
// nil for none. The jobs of its modules are not decoded (uncheckedJobs):
// the servers' plan checks them.
func (p *Packer) Validate(ctx context.Context, files map[string][]byte, over map[string]any) error {
	values := rigger.Values{}

	if len(over) > 0 {
		data, err := json.Marshal(over)
		if err != nil {
			return err
		}

		var diags hcl.Diagnostics
		if values, diags = rigger.ParseValuesJSON("the values of the run", data); diags.HasErrors() {
			return diagsError(diags)
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	var diags hcl.Diagnostics

	_, err := p.withEngine(ctx, func(ctx context.Context, eng *rigger.Engine) {
		s, loadDiags := eng.LoadStack(ctx, mapFS(files), ".")
		if diags = loadDiags; diags.HasErrors() {
			return
		}

		diags = append(diags, validateValueFiles(ctx, eng, s, values)...)
	}, rigger.WithJobDecoder(uncheckedJobs{}))
	if err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("the stack was not validated: %w", err)
	}

	if diags.HasErrors() {
		return diagsError(diags)
	}

	return nil
}

// validateValueFiles evaluates s with each of its value files and the
// values of over put over them, or with over alone when it has none: the
// rule of rigger stack validate.
func validateValueFiles(ctx context.Context, eng *rigger.Engine, s *rigger.Stack, over rigger.Values) hcl.Diagnostics {
	files := s.ValueFiles()
	if len(files) == 0 {
		return eng.ValidateStack(ctx, s, over)
	}

	var diags hcl.Diagnostics

	for _, name := range files {
		src, err := s.ReadValueFile(name)
		if err != nil {
			return append(diags, &hcl.Diagnostic{Severity: hcl.DiagError, Summary: "Values not read", Detail: name + ": " + err.Error()})
		}

		vals, moreDiags := rigger.ParseValues(name, src)
		if diags = append(diags, moreDiags...); moreDiags.HasErrors() {
			continue
		}

		maps.Copy(vals, over)

		diags = append(diags, eng.ValidateStack(ctx, s, vals)...)
	}

	return diags
}

// uncheckedJobs takes the job of a module without decoding it, named by
// its label. The job specification is Norca's, and so is its decoder, which
// this program does not link (it carries no Norca package but the link CA
// rules of api/mtls/linkca): a validation
// here checks a stack but its jobs, and the servers' plan checks those.
type uncheckedJobs struct{}

func (uncheckedJobs) DecodeJob(_ context.Context, spec host.JobSpec) (host.Job, hcl.Diagnostics) {
	id := ""
	if len(spec.Block.Labels) > 0 {
		id = spec.Block.Labels[0]
	}

	return host.Job{ID: id, Spec: json.RawMessage("{}")}, nil
}

// LoadPackage loads the stack of a package as the servers load it: from
// the archive alone, its sources checked against the manifest. Nothing is
// fetched.
func LoadPackage(ctx context.Context, archive []byte) (*rigger.Stack, error) {
	eng, err := rigger.New(rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		return nil, err
	}
	// An engine without a process of evaluations of its own has nothing to
	// end.
	defer func() { _ = eng.Close() }()

	s, diags := eng.LoadPackage(ctx, archive)
	if diags.HasErrors() {
		return nil, fmt.Errorf("the package of the stack was not loaded: %w", diagsError(diags))
	}

	return s, nil
}

// withEngine runs use with an engine of the Rigger library, with opts,
// that fetches with the fetcher of the run and logs nothing: the
// diagnostics say what went wrong. asked: it asked a source. Its context carries the route of the
// binding's git host (sourceRoute). p.mu is held.
func (p *Packer) withEngine(ctx context.Context, use func(context.Context, *rigger.Engine), opts ...rigger.Option) (asked bool, err error) {
	installSourceTransport()

	fetcher := p.fetcher
	if fetcher == nil {
		f, done, err := p.newFetcher()
		if err != nil {
			return false, err
		}
		defer done()

		fetcher = f
	}

	guarded := &guardedFetcher{
		inner: fetcher, allowLocal: p.sources.AllowLocal, localFlag: p.sources.LocalFlag, cache: p.sources.Cache,
		route: p.route,
	}

	opts = append([]rigger.Option{rigger.WithLogger(slog.New(slog.DiscardHandler)), rigger.WithFetcher(guarded)}, opts...)

	eng, err := rigger.New(opts...)
	if err != nil {
		return false, err
	}
	defer func() { _ = eng.Close() }()

	use(withSourceRoute(ctx, p.route), eng)

	return guarded.asked.Load(), nil
}

// newFetcher returns the fetcher of the run: one of the cache of the
// sources, made once, so that each repository is asked once in the run;
// without a cache, one of a temporary directory that done removes.
func (p *Packer) newFetcher() (f *fetch.Fetcher, done func(), err error) {
	if p.sources.Cache == "" {
		dir, err := os.MkdirTemp("", "norca-deployer-rigger-")
		if err != nil {
			return nil, nil, fmt.Errorf("the cache of the sources of the stack: %w", err)
		}

		// The cache holds copies of repositories only; what a removal
		// leaves behind is in the temporary directory of the system.
		return p.setCredentials(fetch.New(dir)), func() { _ = os.RemoveAll(dir) }, nil
	}

	if p.cache == nil {
		// It keeps the sources of private repositories: for this user only.
		if err := os.MkdirAll(p.sources.Cache, 0o700); err != nil {
			return nil, nil, fmt.Errorf("the cache of the sources of the stacks: %w", err)
		}

		p.cache = p.setCredentials(fetch.New(p.sources.Cache))
	}

	return p.cache, func() {}, nil
}

// setCredentials gives f the credentials of the run: those of the binding
// for its origin, else those of the environment and of the person as the
// sources take them.
func (p *Packer) setCredentials(f *fetch.Fetcher) *fetch.Fetcher {
	git, sources := p.git, p.sources

	f.SetCredentials(func(ctx context.Context, repository string) (*fetch.Credentials, error) {
		if git != nil {
			if c, err := git(ctx, repository); c != nil || err != nil {
				return c, err
			}
		}

		return sources.credentials(repository)
	})

	if sources.Environment || sources.Login {
		f.SetOCICredentials(func(host string) (user, password string, ok bool, err error) {
			return sources.lookup(credstore.OCI, host)
		})
	}

	return f
}

// readStack reads the stack in dir of fsys, and its local modules and parts,
// without fetching any source: for what it reads, not what it finds wrong.
func readStack(ctx context.Context, fsys fs.FS, dir string) error {
	eng, err := rigger.New(rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		return err
	}
	// An engine without a process of evaluations of its own has nothing to
	// end.
	defer func() { _ = eng.Close() }()

	// The diagnostics are those of the pack, which reads the stack again.
	_, _ = eng.ReadStack(ctx, fsys, cmp.Or(dir, "."))

	return nil
}

// probeFS is a file system that notes the paths asked of it that it does
// not have.
type probeFS struct {
	fsys fs.FS

	mu      sync.Mutex
	missing map[string]bool
}

func (p *probeFS) Open(name string) (fs.File, error) {
	f, err := p.fsys.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		p.mu.Lock()
		p.missing[path.Clean(name)] = true
		p.mu.Unlock()
	}

	return f, err
}

// mapFS is the file system of the files of a stack, by their paths.
func mapFS(files map[string][]byte) fstest.MapFS {
	root := make(fstest.MapFS, len(files))
	for name, data := range files {
		root[name] = &fstest.MapFile{Data: data, Mode: 0o644}
	}

	return root
}

// filesDigest is the digest of the files of a stack in dir: its
// directory, their names and their contents.
func filesDigest(files map[string][]byte, dir string) [sha256.Size]byte {
	h := sha256.New()

	fmt.Fprintf(h, "%d:%s", len(dir), dir)

	for _, name := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(h, "%d:%s%d:", len(name), name, len(files[name]))
		h.Write(files[name])
	}

	var sum [sha256.Size]byte

	copy(sum[:], h.Sum(nil))

	return sum
}

// diagsError is the error of the diagnostics with an error, each on its
// own: where it is, what it is, and why.
func diagsError(diags hcl.Diagnostics) error {
	var errs []error

	for _, d := range diags {
		if d.Severity == hcl.DiagError {
			errs = append(errs, errors.New(diagText(d)))
		}
	}

	return errors.Join(errs...)
}

// FilesError is an error in the files of a stack: the next run has it too. What a
// source answers can be another thing then, so an error after a source was asked is
// none.
type FilesError struct{ Err error }

func (e *FilesError) Error() string { return e.Err.Error() }
func (e *FilesError) Unwrap() error { return e.Err }

// stackError is the error of diags, a FilesError when no source was asked before.
func stackError(asked bool, diags hcl.Diagnostics) error {
	err := diagsError(diags)
	if asked {
		return err
	}
	return &FilesError{err}
}

// diagText is a diagnostic as one line: its place in the stack, its summary
// and its detail, without what a source is now where it differs from the
// lock file (hideFound).
func diagText(d *hcl.Diagnostic) string {
	text := d.Summary
	if d.Detail != "" {
		text += ": " + d.Detail
	}

	if d.Subject != nil {
		text = d.Subject.String() + ": " + text
	}

	return hideFound(text)
}

// foundValue is what the Rigger library writes after the value a lock file
// or an index records when a source differs from it: "(<recorded>, now
// <found>)", the found value a commit or a digest, last before the closing
// parenthesis in every form it has. The match is anchored on the found
// side only: the recorded value is what the lock file says, which whoever
// pushes writes, and may be empty or hold commas and parentheses.
var foundValue = regexp.MustCompile(`, now [^()\s]+\)`)

// hideFound takes the commit and the digest a source has now out of the
// text of a refusal, leaving the value recorded: the errors of a run reach
// its events and its notifications, and whoever can push could pin a
// source they cannot read to what they learn there.
func hideFound(text string) string {
	return foundValue.ReplaceAllString(text, ", now another)")
}

// CredentialsFor gives the credentials of a binding's repository (opts) to
// the repositories of its sources at the same origin, as the fetch of the
// binding uses them. A token or a password over http(s) (the user oauth2
// unless one is given) goes to the scheme, the host and the port of the
// binding only: https, unless the binding itself is http. An SSH key with
// its known hosts goes to ssh repositories on the same host and port only;
// its passphrase opens the key and is never sent as a password. Nil when
// the binding has no credentials.
func CredentialsFor(opts *FetchOptions) GitCredentials {
	a := opts.Auth
	if a == nil || (a.Token == "" && a.Password == "" && a.SSHPrivateKey == "") {
		return nil
	}

	origin, ok := sourceOrigin(opts.URL)
	if !ok {
		return nil
	}

	var c *fetch.Credentials

	if strings.HasPrefix(origin, "ssh://") {
		if a.SSHPrivateKey == "" {
			return nil
		}

		c = &fetch.Credentials{SSHUser: a.Username, SSHKey: []byte(a.SSHPrivateKey), SSHKeyPassphrase: a.Password, KnownHosts: []byte(a.KnownHosts)}
	} else {
		c = &fetch.Credentials{Username: a.Username, Password: a.Password}
		if a.Token != "" {
			c.Password = a.Token
			if c.Username == "" {
				c.Username = "oauth2"
			}
		}

		if c.Password == "" {
			return nil
		}
	}

	return func(_ context.Context, repository string) (*fetch.Credentials, error) {
		if o, ok := sourceOrigin(repository); !ok || o != origin {
			return nil, nil
		}

		out := *c

		return &out, nil
	}
}

// sourceOrigin is the origin of the address of a git repository, its
// scheme, host and port, in lower case and with the default port of its
// scheme written out: a URL (https://, http://, ssh://), the form of scp
// (git@host:owner/repo, ssh) and an address without a scheme
// (github.com/o/r, https). A path of the local file system has none.
func sourceOrigin(address string) (string, bool) {
	if address == "" || fetch.LocalRepository(address) {
		return "", false
	}

	if source.IsSCPAddress(address) {
		rest := address
		if _, after, ok := strings.Cut(address, "@"); ok {
			rest = after
		}

		host, _, _ := strings.Cut(rest, ":")
		if host == "" {
			return "", false
		}

		return "ssh://" + strings.ToLower(host) + ":22", true
	}

	u, err := url.Parse(fetch.RepositoryURL(address))
	if err != nil || u.Hostname() == "" {
		return "", false
	}

	scheme := strings.ToLower(u.Scheme)

	port := map[string]string{"https": "443", "http": "80", "ssh": "22"}[scheme]
	if port == "" {
		return "", false
	}

	return scheme + "://" + strings.ToLower(u.Hostname()) + ":" + cmp.Or(u.Port(), port), true
}
