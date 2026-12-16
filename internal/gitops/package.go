// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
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
	"slices"
	"strings"
	"sync"
	"testing/fstest"

	"github.com/hashicorp/hcl/v2"

	rigger "github.com/bacanoo-io/norca/rigger"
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

	// Rigger takes the credentials of the rigger program (RiggerCredentials:
	// the environment, then rigger login) for a repository a binding gives
	// none for: for a program a person runs, not for the operator.
	Rigger bool
}

// Packer packs the stacks of one run, each once: a plan, an apply, a
// status and a destroy of the same files in the run send the same package,
// packed by the first. Its sources are fetched once per run into the cache
// of its Sources. The zero Packer packs with a temporary cache and reads
// every source anonymously. It is safe for concurrent use; one pack runs at
// a time.
type Packer struct {
	sources Sources

	// git and tls are those of a binding's repository, for its sources on
	// the same host (Runner.packerFor).
	git GitCredentials
	tls *sourceTLS

	// fetcher replaces the fetcher of the cache (tests).
	fetcher source.Fetcher

	mu    sync.Mutex
	cache *fetch.Fetcher
	packs map[[sha256.Size]byte][]byte
}

// NewPacker returns the packer of a run that fetches as s says.
func NewPacker(s Sources) *Packer {
	return &Packer{sources: s}
}

// Pack packs the stack of files, by their paths below its directory, into
// the archive of the package the servers take; the same files packed again
// in the run give the archive of the first pack, without the warnings.
// The warnings of a pack (an unsigned version, an advisory) are returned
// with the archive.
func (p *Packer) Pack(ctx context.Context, files map[string][]byte) (archive []byte, warnings []string, err error) {
	if len(files) == 0 {
		return nil, nil, errors.New("the stack has no files")
	}

	key := filesDigest(files)

	p.mu.Lock()
	defer p.mu.Unlock()

	if archive, ok := p.packs[key]; ok {
		return archive, nil, nil
	}

	archive, warnings, err = p.pack(ctx, mapFS(files), ".")
	if err != nil {
		return nil, nil, err
	}

	if p.packs == nil {
		p.packs = map[[sha256.Size]byte][]byte{}
	}

	p.packs[key] = archive

	return archive, warnings, nil
}

// PackDir packs the stack in the directory dir of root, whose modules and
// parts may be anywhere in root (../modules).
func (p *Packer) PackDir(ctx context.Context, root fs.FS, dir string) (archive []byte, warnings []string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.pack(ctx, root, dir)
}

// pack packs the stack in dir of root; p.mu is held.
func (p *Packer) pack(ctx context.Context, root fs.FS, dir string) (archive []byte, warnings []string, err error) {
	var pkg *rigger.Package

	var diags hcl.Diagnostics

	err = p.withEngine(ctx, func(ctx context.Context, eng *rigger.Engine) {
		pkg, diags = eng.Package(ctx, root, dir)
	})
	if err != nil {
		return nil, nil, err
	}

	if err := ctx.Err(); err != nil {
		// The end of the run, which the diagnostics only quote.
		return nil, nil, fmt.Errorf("the stack was not packed: %w", err)
	}

	if diags.HasErrors() {
		return nil, nil, fmt.Errorf("the stack was not packed: %w", diagsError(diags))
	}

	for _, d := range diags {
		warnings = append(warnings, diagText(d))
	}

	return pkg.Archive, warnings, nil
}

// SyncLock resolves the sources of the stack in the directory dir of root,
// as norca rigger stack sync does, and returns its lock file: the versions
// a lock file of the stack pins stay, the others are resolved.
func (p *Packer) SyncLock(ctx context.Context, root fs.FS, dir string) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	var lock []byte

	var diags hcl.Diagnostics

	err := p.withEngine(ctx, func(ctx context.Context, eng *rigger.Engine) {
		_, lock, diags = eng.SyncStack(ctx, root, dir, false)
	})
	if err != nil {
		return nil, err
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("the stack was not synced: %w", err)
	}

	if diags.HasErrors() {
		return nil, fmt.Errorf("the stack was not synced: %w", diagsError(diags))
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

	err := p.withEngine(ctx, func(ctx context.Context, eng *rigger.Engine) {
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
// this program does not link (it carries no Norca package): a validation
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
// diagnostics say what went wrong. Its context carries the TLS settings of
// the binding's host. p.mu is held.
func (p *Packer) withEngine(ctx context.Context, use func(context.Context, *rigger.Engine), opts ...rigger.Option) error {
	installSourceTransport()

	fetcher := p.fetcher
	if fetcher == nil {
		f, done, err := p.newFetcher()
		if err != nil {
			return err
		}
		defer done()

		fetcher = f
	}

	opts = append([]rigger.Option{rigger.WithLogger(slog.New(slog.DiscardHandler)), rigger.WithFetcher(fetcher)}, opts...)

	eng, err := rigger.New(opts...)
	if err != nil {
		return err
	}
	defer func() { _ = eng.Close() }()

	use(withSourceTLS(ctx, p.tls), eng)

	return nil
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
// for its host, else those of the environment when the sources take them.
func (p *Packer) setCredentials(f *fetch.Fetcher) *fetch.Fetcher {
	git, rig := p.git, p.sources.Rigger

	f.SetCredentials(func(ctx context.Context, repository string) (*fetch.Credentials, error) {
		if git != nil {
			if c, err := git(ctx, repository); c != nil || err != nil {
				return c, err
			}
		}

		if rig {
			return RiggerCredentials(ctx, repository)
		}

		return nil, nil
	})

	if rig {
		f.SetOCICredentials(riggerOCICredentials)
	}

	return f
}

// mapFS is the file system of the files of a stack, by their paths.
func mapFS(files map[string][]byte) fstest.MapFS {
	root := make(fstest.MapFS, len(files))
	for name, data := range files {
		root[name] = &fstest.MapFile{Data: data, Mode: 0o644}
	}

	return root
}

// filesDigest is the digest of the files of a stack: their names and their
// contents.
func filesDigest(files map[string][]byte) [sha256.Size]byte {
	h := sha256.New()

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

// diagText is a diagnostic as one line: its place in the stack, its summary
// and its detail.
func diagText(d *hcl.Diagnostic) string {
	text := d.Summary
	if d.Detail != "" {
		text += ": " + d.Detail
	}

	if d.Subject != nil {
		text = d.Subject.String() + ": " + text
	}

	return text
}

// CredentialsFor gives the credentials of a binding's repository (opts) to
// the repositories of its sources on the same host, as the fetch of the
// binding uses them: a token over http(s) (the user oauth2 unless one is
// given), an SSH key with its known hosts. A repository on another host
// gets none of them: the token of one host is never sent to another. Nil
// when the binding has no credentials.
func CredentialsFor(opts *FetchOptions) GitCredentials {
	a := opts.Auth
	if a == nil || (a.Token == "" && a.Password == "" && a.SSHPrivateKey == "") {
		return nil
	}

	host := repositoryHost(opts.URL)
	if host == "" {
		return nil
	}

	c := &fetch.Credentials{Username: a.Username, Password: a.Password, SSHUser: a.Username, KnownHosts: []byte(a.KnownHosts)}
	if a.Token != "" {
		c.Password = a.Token
		if c.Username == "" {
			c.Username = "oauth2"
		}
	}

	if a.SSHPrivateKey != "" {
		c.SSHKey, c.SSHKeyPassphrase = []byte(a.SSHPrivateKey), a.Password
	}

	return func(_ context.Context, repository string) (*fetch.Credentials, error) {
		if repositoryHost(repository) != host {
			return nil, nil
		}

		out := *c

		return &out, nil
	}
}

// repositoryHost is the host of the address of a git repository, in lower
// case and without a port: a URL (https://, ssh://), the form of scp
// (git@host:owner/repo) and an address without a scheme (github.com/o/r).
// A path of the local file system has none.
func repositoryHost(address string) string {
	if strings.Contains(address, "://") {
		u, err := url.Parse(address)
		if err != nil || u.Scheme == "file" {
			return ""
		}

		return strings.ToLower(u.Hostname())
	}

	if strings.HasPrefix(address, "/") || strings.HasPrefix(address, ".") || strings.Contains(address, `\`) {
		return ""
	}

	// git@host:owner/repo
	if at, rest, ok := strings.Cut(address, "@"); ok && !strings.Contains(at, "/") {
		host, _, _ := strings.Cut(rest, ":")

		return strings.ToLower(host)
	}

	host, _, _ := strings.Cut(address, "/")
	if !strings.Contains(host, ".") {
		// C:/repos/x, or a name that is no host.
		return ""
	}

	host, _, _ = strings.Cut(host, ":")

	return strings.ToLower(host)
}
