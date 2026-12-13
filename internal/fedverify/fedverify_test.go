// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package fedverify_test

import (
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/rigger/sign"

	"github.com/bacanoo-io/norca-deployer/internal/fedverify"
)

// The digest of the tests; Verify fails before it would compare it. And the
// lineage of the config the package is checked for.
const (
	digest  = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	lineage = "6f1c0c1e-5a0b-4d0e-9d3a-0a1b2c3d4e5f"
)

// Verify refuses before it reads the envelope when the trusted keys are no
// keys or there is no lineage, and refuses an envelope that is no package. (The packages that read
// are tested with the runs of package gitops.)
func TestVerify_Refusals(t *testing.T) {
	key, err := sign.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	pub, err := sign.MarshalPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		envelope []byte
		lineage  string
		keys     []string
		want     string
	}{
		"no trusted key":       {envelope: []byte("x"), lineage: lineage, want: "no trusted key"},
		"a key that is no key": {envelope: []byte("x"), lineage: lineage, keys: []string{string(pub), "not a key"}, want: "federation.trusted_keys[1]"},
		"no lineage":           {envelope: []byte("x"), keys: []string{string(pub)}, want: "no lineage of the config"},
		"a lineage that is no id": {
			envelope: []byte("x"), lineage: strings.Repeat("x", 4096), keys: []string{string(pub)},
			want: "is no lineage of a config of a federation",
		},
		"a lineage in upper case": {
			envelope: []byte("x"), lineage: strings.ToUpper(lineage), keys: []string{string(pub)},
			want: "is no lineage of a config of a federation",
		},
		"no package": {envelope: []byte("not a tar"), lineage: lineage, keys: []string{string(pub)}, want: "invalid federation package"},
	} {
		t.Run(name, func(t *testing.T) {
			files, err := fedverify.Verify(t.Context(), tc.envelope, 1, 2, digest, tc.lineage, tc.keys)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("files %v, err %.300v; want an error with %q", files, err, tc.want)
			}

			// A refusal quotes no value at its full length.
			if len(err.Error()) > 400 {
				t.Errorf("the refusal has %d characters: %.200s...", len(err.Error()), err)
			}
		})
	}
}
