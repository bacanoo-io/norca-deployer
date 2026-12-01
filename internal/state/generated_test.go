// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"errors"
	"strings"
	"testing"
)

// Generated resolves the generated forms of a value: apply makes a value
// never made, gitops run and the daemon only read what apply made, and a
// value apply never made is an error that says to run it (review G1).
func TestStore_Generated(t *testing.T) {
	s := &Store{Dir: t.TempDir()}

	for _, form := range []string{"!generate:db", "!nkey-seed:bus", "!nkey-public:bus"} {
		if _, ok, err := s.Generated(form, false); !ok || !errors.Is(err, ErrNotGenerated) || !strings.Contains(err.Error(), "apply") {
			t.Fatalf("%s before apply: ok %v, %v", form, ok, err)
		}
	}

	made := map[string]string{}
	for _, form := range []string{"!generate:db", "!nkey-seed:bus", "!nkey-public:bus"} {
		v, ok, err := s.Generated(form, true)
		if !ok || err != nil || v == "" {
			t.Fatalf("%s by apply: %q, ok %v, %v", form, v, ok, err)
		}
		made[form] = v
	}
	if !strings.HasPrefix(made["!nkey-seed:bus"], "SU") || !strings.HasPrefix(made["!nkey-public:bus"], "U") {
		t.Fatalf("nkey %v", made)
	}
	for form, want := range made {
		if v, ok, err := s.Generated(form, false); !ok || err != nil || v != want {
			t.Fatalf("%s after apply: %q, ok %v, %v; want %q", form, v, ok, err, want)
		}
	}

	if v, ok, err := s.Generated("plain", false); ok || err != nil || v != "plain" {
		t.Fatalf("a plain value: %q, ok %v, %v", v, ok, err)
	}
	if _, ok, err := s.Generated("!generate:Bad Name", true); !ok || err == nil {
		t.Fatalf("a bad name: ok %v, %v", ok, err)
	}
}
