// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"fmt"
	"sort"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/object"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// CheckVerifyKeys refuses public keys that can't be read, so that a typing
// error shows when a binding starts instead of as a refused stack.
func CheckVerifyKeys(keys []string) error {
	for i, key := range keys {
		if _, err := openpgp.ReadArmoredKeyRing(strings.NewReader(key)); err != nil {
			return fmt.Errorf("public key %d: %w", i+1, err)
		}
	}
	return nil
}

// CheckBinding checks the settings of a binding whose secrets are resolved.
func CheckBinding(b *config.GitOpsBinding) error {
	if err := CheckVerifyKeys(FetchOptionsFor(b).VerifyKeys); err != nil {
		return fmt.Errorf("gitops binding %s: %w", b.Name, err)
	}
	return nil
}

// signerName returns the identity of a key.
func signerName(e *openpgp.Entity) string {
	names := make([]string, 0, len(e.Identities))
	for name := range e.Identities {
		names = append(names, name)
	}
	if len(names) == 0 {
		return e.PrimaryKey.KeyIdString()
	}
	sort.Strings(names)
	return names[0]
}

type verifier interface {
	Verify(armoredKeyRing string) (*openpgp.Entity, error)
}

// verifyAny tries the keys one by one: a keyring is read from one armor block.
func verifyAny(v verifier, keys []string) (*openpgp.Entity, error) {
	var last error
	for _, key := range keys {
		e, err := v.Verify(key)
		if err == nil {
			return e, nil
		}
		last = err
	}
	return nil, last
}

// verifySignature accepts a signed annotated tag of tagNames that points at
// the commit, or a signed commit. The name in the signed tag must be the name of
// the reference: who may push but has no key can put an old signed tag under a
// new name. It returns who signed, and what: "commit" or "tag <name>".
func verifySignature(repo *git.Repository, commit *object.Commit, tagNames, keys []string) (signer, signed string, err error) {
	var renamed string
	for _, tagName := range tagNames {
		if ref, err := repo.Tag(tagName); err == nil {
			if tag, err := repo.TagObject(ref.Hash()); err == nil && tag.Target == commit.Hash && tag.Signature != "" {
				if tag.Name != tagName {
					renamed = fmt.Sprintf("; the tag %s is a signed tag with the name %q", tagName, tag.Name)
					continue
				}
				if e, err := verifyAny(tag, keys); err == nil {
					return signerName(e), "tag " + tagName, nil
				}
			}
		}
	}
	if commit.Signature == "" {
		return "", "", fmt.Errorf("commit %s has no signature%s", commit.Hash, renamed)
	}
	e, err := verifyAny(commit, keys)
	if err != nil {
		// Not "key: <error>": the log would read it as a credential.
		return "", "", fmt.Errorf("commit %s is not signed by any trusted key (%w)%s", commit.Hash, err, renamed)
	}
	return signerName(e), "commit", nil
}
