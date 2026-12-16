// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"testing/fstest"

	"github.com/hashicorp/hcl/v2"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/fetch"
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

// PackStack packs the stack in the directory dir of root into the archive
// of the package the servers take. The sources the lock file of the stack
// pins are fetched into a cache of their own, removed after the pack, with
// the credentials creds gives; nil reads them anonymously. A stack whose
// modules and parts are its own files fetches nothing. The warnings of the
// pack (an unsigned version, an advisory) are returned with the archive.
func PackStack(ctx context.Context, root fs.FS, dir string, creds GitCredentials) (archive []byte, warnings []string, err error) {
	var pkg *rigger.Package

	var diags hcl.Diagnostics

	err = withEngine(creds, func(eng *rigger.Engine) {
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
// a lock file of the stack pins stay, the others are resolved. The sources
// are fetched as PackStack fetches them.
func SyncLock(ctx context.Context, root fs.FS, dir string, creds GitCredentials) ([]byte, error) {
	var lock []byte

	var diags hcl.Diagnostics

	err := withEngine(creds, func(eng *rigger.Engine) {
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

// LoadPackage loads the stack of a package as the servers load it: from
// the archive alone, its sources checked against the manifest.
func LoadPackage(ctx context.Context, archive []byte) (*rigger.Stack, error) {
	var s *rigger.Stack

	var diags hcl.Diagnostics

	err := withEngine(nil, func(eng *rigger.Engine) {
		s, diags = eng.LoadPackage(ctx, archive)
	})
	if err != nil {
		return nil, err
	}

	if diags.HasErrors() {
		return nil, fmt.Errorf("the package of the stack was not loaded: %w", diagsError(diags))
	}

	return s, nil
}

// withEngine runs use with an engine of the Rigger library that fetches
// into a cache of its own, removed afterwards, with the credentials creds
// gives (nil reads anonymously), and logs nothing: the diagnostics say what
// went wrong.
func withEngine(creds GitCredentials, use func(*rigger.Engine)) error {
	cache, err := os.MkdirTemp("", "norca-deployer-rigger-")
	if err != nil {
		return fmt.Errorf("the cache of the sources of the stack: %w", err)
	}
	// The cache holds copies of repositories only; what a removal leaves
	// behind is in the temporary directory of the system.
	defer func() { _ = os.RemoveAll(cache) }()

	fetcher := fetch.New(cache)
	if creds != nil {
		fetcher.SetCredentials(fetch.CredentialsFunc(creds))
	}

	eng, err := rigger.New(rigger.WithLogger(slog.New(slog.DiscardHandler)), rigger.WithFetcher(fetcher))
	if err != nil {
		return err
	}
	// An engine without a process of evaluations of its own has nothing to
	// end.
	defer func() { _ = eng.Close() }()

	use(eng)

	return nil
}

// packFiles packs the stack of files, by their paths below its directory.
func packFiles(ctx context.Context, files map[string][]byte, creds GitCredentials) ([]byte, []string, error) {
	if len(files) == 0 {
		return nil, nil, errors.New("the stack has no files")
	}

	root := make(fstest.MapFS, len(files))
	for name, data := range files {
		root[name] = &fstest.MapFile{Data: data, Mode: 0o644}
	}

	return PackStack(ctx, root, ".", creds)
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
// given), an SSH key with its known hosts. A repository on another host is
// read anonymously: the token of one host is never sent to another. Nil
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
