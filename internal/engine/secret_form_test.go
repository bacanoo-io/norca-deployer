// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"strings"
	"testing"
)

// A value that starts like an encrypted one but is not in the form the
// vault decrypts is an error, not a credential used as written
// (doc/errors.md 3.9).
func TestResolveSecretRefusesAnotherEncryptedForm(t *testing.T) {
	for _, v := range []string{"!enc:v1:AAAA", " !enc:v2:aes-gcm:AAAA"} {
		if got, err := resolveSecretWith(nil, v); err == nil || !strings.Contains(err.Error(), "!enc:") {
			t.Errorf("%q: got %q, %v", v, got, err)
		}
	}
	if got, err := resolveSecretWith(nil, "plain"); err != nil || got != "plain" {
		t.Fatalf("plain: %q, %v", got, err)
	}
}
