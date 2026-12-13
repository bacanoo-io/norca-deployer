// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package fedverify verifies a configuration package of the federation of
// regions before norca-gitops applies it (gitops.FederationVerifier). It is a
// package of its own because it needs Rigger, which the norca-deployer
// binary does not carry: only norca-gitops imports it.
package fedverify

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"strings"

	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/fedpackage"
	"github.com/bacanoo-io/norca/rigger/sign"
)

// signedModule is the module a signature of a package names; its version is
// "<epoch>.<version>" of the pair the package was published as, so that a
// signature never counts for another pair, and its lineage that of the
// config it was published in, so that it never counts for that pair of a
// config made fresh either.
const signedModule = "federation"

// The bounds of the files of a stack archive, as Rigger bounds them: the
// size of the tar and the number of files.
const (
	maxStackBytes = 64 << 20
	maxStackFiles = 4096
)

// Verify checks the envelope of the package epoch.version of the config of
// lineage against the digest of its pointer and returns the files of its
// stack by their paths. In this order:
//
//  1. Each trusted key is a PEM public key, and there is one at least; the
//     lineage is an id as the servers make them (sign.ValidLineage).
//  2. The envelope reads (fedpackage.Read).
//  3. A signature by one of the trusted keys signs digest for the module
//     federation, the version "<epoch>.<version>" and the lineage. A
//     statement that names another lineage, or none, does not count: it is
//     of a package of another config, whose pairs start again. This comes
//     before the stack is loaded: nothing of the stack is parsed that no
//     trusted key vouches for.
//  4. The stack loads at the root of the files of its archive, and has the
//     digest.
//
// The files are those the digest covers: the archive's, without the files
// whose path has an element that starts with a dot (the manifest of the
// archive among them), which neither the digest nor Rigger reads.
func Verify(ctx context.Context, envelope []byte, epoch, version uint64, digest, lineage string, trustedKeys []string) (map[string][]byte, error) {
	keys, err := parseKeys(trustedKeys)
	if err != nil {
		return nil, err
	}

	if lineage == "" {
		return nil, errors.New("no lineage of the config of the federation to check the signature for")
	}

	if !sign.ValidLineage(lineage) {
		return nil, fmt.Errorf("%.40q is no lineage of a config of a federation (an id of 8-4-4-4-12 hex digits): "+
			"no signature is checked for it", lineage)
	}

	archive, sigs, err := fedpackage.Read(envelope)
	if err != nil {
		return nil, err
	}

	pair := fmt.Sprintf("%d.%d", epoch, version)
	if len(sign.VerifyStatement(digest, signedModule, pair, lineage, sigs, keys)) == 0 {
		// What the statements name is said, not trusted: it tells a package
		// of another config from one no trusted key signed.
		named := namedLineages(digest, sigs)

		return nil, fmt.Errorf("no signature by a trusted key signs the digest %s for the version %s of the lineage %s, "+
			"the config of the federation the servers hold (%d signatures in the package: %s)", digest, pair, lineage, len(sigs), named)
	}

	if err := checkDigest(ctx, archive, digest); err != nil {
		return nil, err
	}

	return stackFiles(archive)
}

// parseKeys parses the trusted keys.
func parseKeys(texts []string) ([]sign.PublicKey, error) {
	if len(texts) == 0 {
		return nil, errors.New("no trusted key: federation.trusted_keys names none")
	}

	keys := make([]sign.PublicKey, 0, len(texts))
	for i, text := range texts {
		key, err := sign.ParsePublicKey([]byte(text))
		if err != nil {
			return nil, fmt.Errorf("federation.trusted_keys[%d]: %w", i, err)
		}

		keys = append(keys, key)
	}

	return keys, nil
}

// checkDigest loads the stack of the archive, which must be at the root of
// its files, and compares its digest with digest.
func checkDigest(ctx context.Context, archive []byte, digest string) error {
	eng, err := rigger.New(rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		return err
	}
	defer eng.Close()

	st, diags := eng.LoadStackFiles(ctx, archive)
	if diags.HasErrors() {
		return fmt.Errorf("the stack of the package does not load: %w", diags)
	}

	if dir := st.Dir(); dir != "." {
		return fmt.Errorf("the stack of the package is in the directory %s, not at the root of its files", dir)
	}

	got, err := st.Digest()
	if err != nil {
		return fmt.Errorf("the digest of the stack of the package: %w", err)
	}

	if got != digest {
		return fmt.Errorf("the stack of the package has the digest %s, not %s, which the pointer names and the signature signs", got, digest)
	}

	return nil
}

// stackFiles reads the files of a stack archive (a gzip compressed tar) that
// Rigger loaded: its regular files by their paths, without those whose path
// has an element that starts with a dot.
func stackFiles(archive []byte) (map[string][]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, fmt.Errorf("the stack archive of the package: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(io.LimitReader(gz, maxStackBytes+1))
	files := map[string][]byte{}
	entries := 0

	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return nil, fmt.Errorf("the stack archive of the package: %w", err)
		}

		if entries++; entries > maxStackFiles+1 {
			return nil, fmt.Errorf("the stack archive of the package has more than %d files", maxStackFiles)
		}

		if h.Typeflag != tar.TypeReg || !fs.ValidPath(h.Name) {
			return nil, fmt.Errorf("the entry %q of the stack archive of the package is not a file of a stack", h.Name)
		}

		data, err := io.ReadAll(tr)
		if err != nil {
			return nil, fmt.Errorf("the stack archive of the package: %s: %w", h.Name, err)
		}

		if hidden(h.Name) {
			continue
		}

		if _, dup := files[h.Name]; dup {
			return nil, fmt.Errorf("the stack archive of the package has %q twice", h.Name)
		}

		files[h.Name] = data
	}

	return files, nil
}

// hidden reports whether an element of the path starts with a dot.
func hidden(name string) bool {
	for element := range strings.SplitSeq(name, "/") {
		if strings.HasPrefix(element, ".") {
			return true
		}
	}

	return false
}

// quotedLineages is the number of lineages the refusal of a package quotes:
// its statements are the publisher's, as many as the package holds.
const quotedLineages = 3

// namedLineages says, for the refusal of a package, which lineages the
// statements of sigs name for digest. Nothing of it is verified, so nothing
// a signer chose the form of is quoted: only the lineages that are an id as
// the servers make them (sign.Lineages), the first few of them, and the
// count of the rest and of the other values.
func namedLineages(digest string, sigs []sign.Signature) string {
	lineages, other := sign.Lineages(digest, sigs)
	if len(lineages) == 0 && other == 0 {
		return "none of them names a lineage"
	}

	var named strings.Builder

	named.WriteString("they name ")

	if len(lineages) > 0 {
		named.WriteString("the lineage ")
		named.WriteString(strings.Join(lineages[:min(len(lineages), quotedLineages)], ", "))

		if more := len(lineages) - quotedLineages; more > 0 {
			fmt.Fprintf(&named, " and %d more", more)
		}

		if other > 0 {
			named.WriteString(" and ")
		}
	}

	switch {
	case other == 1:
		named.WriteString("1 value that is no lineage of a config (not quoted)")
	case other > 1:
		fmt.Fprintf(&named, "%d values that are no lineage of a config (not quoted)", other)
	}

	return named.String()
}
