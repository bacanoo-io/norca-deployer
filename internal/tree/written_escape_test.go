// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/values"
)

// A value of a written stack that starts with @ is written @@: it is the
// text, no file and no secret (doc/errors.md 4.12).
func TestResolveForms_EscapedAt(t *testing.T) {
	t.Parallel()

	s := &Stack{}

	got, err := s.resolveForms(map[string]any{"schedule": "@@daily"}, &values.Resolver{})
	if err != nil {
		t.Fatal(err)
	}
	if v := got.(map[string]any)["schedule"]; v != "@daily" {
		t.Fatalf("schedule = %v", v)
	}
	if len(s.Sensitive) != 0 {
		t.Fatalf("sensitive %v", s.Sensitive)
	}
}
