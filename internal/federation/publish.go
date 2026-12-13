// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package federation is the program norca-federation: it publishes the
// configuration package of a federation of Norca regions through the
// federation endpoints of the Norca API.
//
// A configuration package is a Rigger stack, the stack federation of the
// namespace norca-system, with every module and part in its own files
// (vendored), at the root of its files, whose releases render
// only configuration (no job, no secret, no generated value). It carries the
// values of each region as regions/<region>.vars.hcl. A publish signs the
// tree digest of the stack for the (epoch, version) pair it is published as
// and the lineage of the config of the federation it is published in,
// packs the stack and the signature into the envelope of package fedpackage,
// and sends it to the origin region, which checks it again for every region
// of the federation.
package federation

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing/fstest"

	"github.com/hashicorp/hcl/v2"

	"github.com/bacanoo-io/norca/norca/api"
	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/cli/norcaapi"
	"github.com/bacanoo-io/norca/rigger/fedpackage"
	"github.com/bacanoo-io/norca/rigger/sign"
)

const (
	// signedModule is the module a signature of a package names; its
	// version is "<epoch>.<version>" of the pair the package is published
	// as, so that a signature never counts for another pair, and its
	// lineage that of the config of the origin, so that it never counts for
	// the same pair of a config made fresh.
	signedModule = "federation"

	// regionFiles matches the value files of the regions, at the root of
	// the stack: regions/<region>.vars.hcl.
	regionFiles = "regions/*.vars.hcl"

	// regionFileSuffix is the suffix of a region file after the region.
	regionFileSuffix = ".vars.hcl"

	// stackName and stackNamespace are the rigger block of the stack of a
	// package: each region applies it with a federation run, which runs
	// only the stack federation of the namespace norca-system.
	stackName      = "federation"
	stackNamespace = "norca-system"
)

// PublishOptions are the inputs of a publish.
type PublishOptions struct {
	// Dir is the directory of the stack: a synced stack (its lock file
	// pins the modules and parts of sources).
	Dir string
	// KeyPEM is the signing key, an encrypted private key of package sign
	// (the format of cosign), and KeyPassword its password.
	KeyPEM      []byte
	KeyPassword []byte
	// Message is the message of the history entry of the version.
	Message string
	// AllowedKinds are the kinds of object, besides the configuration
	// kinds, the package may carry: the allowed_kinds of the federation.
	AllowedKinds []string
	// VendorOut, when set, also writes the vendored stack there for review.
	VendorOut string
	// Lineage, when set, is the lineage the config of the origin must have:
	// the publish is refused when the origin reports another one, before
	// anything is signed. Without it the package is signed for the lineage
	// the origin reports, which its servers check against their config.
	Lineage string
}

// Publisher publishes configuration packages.
type Publisher struct {
	// Engine vendors and checks the stack (NewEngine).
	Engine *rigger.Engine
	// API is the federation endpoints of the origin region; Publish uses
	// Current and Publish of it.
	API FederationAPI
}

// DiagnosticsError is the error of a step of a publish that Rigger refused
// with diagnostics: What says which step, Diags are its diagnostics.
type DiagnosticsError struct {
	What  string
	Diags hcl.Diagnostics
}

// Error is What and every error of the diagnostics, one per line.
func (e *DiagnosticsError) Error() string {
	var b strings.Builder

	b.WriteString(e.What)

	for _, d := range e.Diags {
		if d.Severity != hcl.DiagError {
			continue
		}

		b.WriteString("\n  ")

		if d.Subject != nil {
			b.WriteString(d.Subject.String() + ": ")
		}

		b.WriteString(d.Summary)

		if d.Detail != "" {
			b.WriteString("; " + d.Detail)
		}
	}

	return b.String()
}

// Publish publishes the stack of o.Dir as the next version of the
// federation, in this order:
//
//  1. It reads the signing key, so that a wrong password fails first.
//  2. It vendors the stack (Engine.VendorStack): every module and part of a
//     source is copied into the files of the stack, which are then loaded at
//     their root, as the servers load a package. With o.VendorOut they are
//     also written there. The stack must be the stack federation of the
//     namespace norca-system (checkStack).
//  3. It checks the stack as a configuration package once without values,
//     as a region without a region file installs it, and once with each
//     regions/<region>.vars.hcl (Engine.CheckFederationStack), and stops at
//     the first refusal, naming the region.
//  4. It reads the state of the federation (Current) for the pair the next
//     publish takes and the lineage of the config, and refuses when the
//     region of the API is not the origin, when the origin reports no
//     lineage, or another one than o.Lineage asks for.
//  5. It signs the tree digest of the vendored stack for module federation,
//     version "<epoch>.<version>" of that pair and that lineage. The lineage
//     comes from the origin unsigned: the servers refuse a statement whose
//     lineage is not that of their config, so a wrong one publishes nothing.
//  6. It packs the stack (Stack.Archive) and the signature into the envelope
//     (fedpackage.Write), at most fedpackage.MaxBytes.
//  7. It sends the envelope with the pair, the digest, the public key and
//     o.Message (Publish), and returns the answer: the pointer written and
//     the warnings of the servers (those of Current first).
//
// Step 4 also refuses when the server reports the zero pair as the next one:
// no version can be published, and the error carries the server's warnings.
func (p *Publisher) Publish(ctx context.Context, o PublishOptions) (*api.FederationPublishResponse, error) {
	key, err := sign.ParsePrivateKey(o.KeyPEM, o.KeyPassword)
	if err != nil {
		return nil, fmt.Errorf("the signing key: %w", err)
	}

	publicPEM, err := sign.MarshalPublicKey(&key.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("the public key of the signing key: %w", err)
	}

	files, err := p.vendor(ctx, o.Dir)
	if err != nil {
		return nil, err
	}

	if o.VendorOut != "" {
		if err := writeVendored(o.VendorOut, files); err != nil {
			return nil, err
		}
	}

	st, diags := p.Engine.LoadStack(ctx, files, ".")
	if diags.HasErrors() {
		return nil, &DiagnosticsError{What: "the vendored stack does not load", Diags: diags}
	}

	if err := checkStack(st); err != nil {
		return nil, err
	}

	if err := p.check(ctx, st, files, o.AllowedKinds); err != nil {
		return nil, err
	}

	cur, _, err := p.API.Current((&api.QueryOptions{}).WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("reading the state of the federation: %w", err)
	}

	if cur.Region != cur.Origin {
		return nil, fmt.Errorf("region %s is not the origin %s of the federation: a package is published in the origin (NORCA_REGION=%s)",
			cur.Region, cur.Origin, cur.Origin)
	}

	// The server answers the zero pair when the next pair would overflow; a
	// real pair has an epoch and a version of at least 1.
	if cur.Next == (api.FederationPair{}) {
		return nil, fmt.Errorf("the federation cannot take a new version: the server reports no next pair (%s)",
			strings.Join(cur.Warnings, "; "))
	}

	if cur.Lineage == "" {
		return nil, fmt.Errorf("the origin %s reports no lineage of the config of the federation: a package is signed for it "+
			"(the servers give the config its lineage when they make it; publish again)", cur.Origin)
	}

	if o.Lineage != "" && o.Lineage != cur.Lineage {
		return nil, fmt.Errorf("the config of the federation in the origin %s has the lineage %s, not %s as asked: "+
			"the config was made again, and nothing was signed", cur.Origin, cur.Lineage, o.Lineage)
	}

	digest, err := st.Digest()
	if err != nil {
		return nil, fmt.Errorf("the digest of the vendored stack: %w", err)
	}

	sig, err := sign.ForLineage(key, digest, signedModule, fmt.Sprintf("%d.%d", cur.Next.Epoch, cur.Next.Version), cur.Lineage)
	if err != nil {
		return nil, fmt.Errorf("signing the package: %w", err)
	}

	archive, err := st.Archive()
	if err != nil {
		return nil, fmt.Errorf("packing the vendored stack: %w", err)
	}

	envelope, err := fedpackage.Write(archive, []sign.Signature{sig})
	if err != nil {
		return nil, fmt.Errorf("packing the package (the stack is %d bytes packed, a package at most %d): %w",
			len(archive), fedpackage.MaxBytes, err)
	}

	resp, _, err := p.API.Publish(&api.FederationPublishRequest{
		Package:    envelope,
		Epoch:      cur.Next.Epoch,
		Version:    cur.Next.Version,
		Digest:     digest,
		PublicKeys: []string{string(publicPEM)},
		Message:    o.Message,
	}, (&api.WriteOptions{}).WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("publishing %d.%d: %w", cur.Next.Epoch, cur.Next.Version, err)
	}

	// The warnings of the state read before the publish come first.
	resp.Warnings = append(slices.Clone(cur.Warnings), resp.Warnings...)

	return resp, nil
}

// vendor vendors the stack of dir and returns its files, at the root. The
// stack is read from the root of the git repository that holds dir (the
// directory itself outside one), so that a local module outside the stack
// directory is named as such rather than not found.
func (p *Publisher) vendor(ctx context.Context, dir string) (fstest.MapFS, error) {
	root, rel, err := stackRoot(dir)
	if err != nil {
		return nil, err
	}

	v, diags := p.Engine.VendorStack(ctx, os.DirFS(root), rel)
	if diags.HasErrors() {
		return nil, &DiagnosticsError{What: "vendoring the stack " + dir, Diags: diags}
	}

	files := make(fstest.MapFS, len(v.Files))
	for name, data := range v.Files {
		files[name] = &fstest.MapFile{Data: data}
	}

	return files, nil
}

// checkStack refuses a stack other than the stack federation of the
// namespace norca-system, with the message of the servers' publish check:
// each region's federation run refuses another, so a publish of it would
// succeed and then fail in every region. A stack that names no namespace is
// of default.
func checkStack(st *rigger.Stack) error {
	if name, namespace := st.Name(), st.Namespace(); name != stackName || namespace != stackNamespace {
		return fmt.Errorf("the stack of the package is %q in the namespace %q: a federation stack is %q in the namespace %q, "+
			"as each region's federation run refuses another", name, namespace, stackName, stackNamespace)
	}

	return nil
}

// check checks st as a configuration package without values, then with
// the values of each region file of files, by region name, and returns the
// first refusal.
func (p *Publisher) check(ctx context.Context, st *rigger.Stack, files fstest.MapFS, allowedKinds []string) error {
	check := rigger.FederationCheck{Fields: norcaapi.FederationFields{AllowedKinds: slices.Clone(allowedKinds)}}

	if diags := p.Engine.CheckFederationStack(ctx, st, nil, check); diags.HasErrors() {
		return &DiagnosticsError{What: "the package is refused without the values of a region", Diags: diags}
	}

	for _, name := range slices.Sorted(maps.Keys(files)) {
		if ok, _ := path.Match(regionFiles, name); !ok {
			continue
		}

		region := strings.TrimSuffix(path.Base(name), regionFileSuffix)

		values, diags := rigger.ParseValues(name, files[name].Data)
		if diags.HasErrors() {
			return &DiagnosticsError{What: fmt.Sprintf("region %s: the values of %s do not parse", region, name), Diags: diags}
		}

		if diags := p.Engine.CheckFederationStack(ctx, st, values, check); diags.HasErrors() {
			return &DiagnosticsError{What: fmt.Sprintf("region %s: the package is refused with the values of %s", region, name), Diags: diags}
		}
	}

	return nil
}

// writeVendored writes the files of the vendored stack into dir, which
// must not exist or be empty: files left from another stack would be
// mistaken for files of this one.
func writeVendored(dir string, files fstest.MapFS) error {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("the directory of the vendored stack: %w", err)
	}

	if len(entries) > 0 {
		return fmt.Errorf("the directory of the vendored stack %s is not empty", dir)
	}

	if err := os.CopyFS(dir, files); err != nil {
		return fmt.Errorf("writing the vendored stack into %s: %w", dir, err)
	}

	return nil
}

// stackRoot returns the root of the git repository that holds dir (the
// nearest parent with a .git entry) and the path of dir in it, with
// slashes; dir itself and "." outside a repository.
func stackRoot(dir string) (root, rel string, err error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", "", err
	}

	info, err := os.Stat(abs)
	if err != nil {
		return "", "", fmt.Errorf("the stack directory: %w", err)
	}

	if !info.IsDir() {
		return "", "", fmt.Errorf("the stack directory %s is not a directory", dir)
	}

	for d := abs; ; {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			rel, err := filepath.Rel(d, abs)
			if err != nil {
				return "", "", err
			}

			return d, filepath.ToSlash(rel), nil
		}

		parent := filepath.Dir(d)
		if parent == d {
			return abs, ".", nil
		}

		d = parent
	}
}
