// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package fedverify_test

import (
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/rigger/sign"

	"github.com/bacanoo-io/norca-deployer/internal/fedverify"
)

// The digest of the tests; Verify fails before it would compare it.
const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// Verify refuses before it reads the envelope when the trusted keys are no
// keys, and refuses an envelope that is no package. (The packages that read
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
		keys     []string
		want     string
	}{
		"no trusted key":       {envelope: []byte("x"), want: "no trusted key"},
		"a key that is no key": {envelope: []byte("x"), keys: []string{string(pub), "not a key"}, want: "federation.trusted_keys[1]"},
		"no package":           {envelope: []byte("not a tar"), keys: []string{string(pub)}, want: "invalid federation package"},
	} {
		t.Run(name, func(t *testing.T) {
			files, err := fedverify.Verify(t.Context(), tc.envelope, 1, 2, digest, tc.keys)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("files %v, err %v; want an error with %q", files, err, tc.want)
			}
		})
	}
}
