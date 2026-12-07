// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// rigger stack validate is given a value for each variable the build
// made (a resolved secret, a decrypted KV value): they have no default,
// and without a value the validation failed. The values are placeholders,
// never the secrets (doc/errors.md 4.3).
func TestRiggerValidateArgsGiveTheGeneratedVariables(t *testing.T) {
	dir := t.TempDir()
	s := &Stack{Name: "platform", Values: map[string]any{"workbook_secret_1": "s3cr3t", "kv_value_1": "plain"},
		stackVars: []string{"workbook_secret_1"}, plainVars: []string{"kv_value_1"}}

	args, err := riggerValidateArgs(dir, s)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.Index(args, "--values")
	if args[0] != "stack" || args[1] != "validate" || i < 0 || i+1 >= len(args) {
		t.Fatalf("args %q", args)
	}
	data, err := os.ReadFile(args[i+1])
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"workbook_secret_1", "kv_value_1"} {
		if !strings.Contains(string(data), name) {
			t.Errorf("no value for %s:\n%s", name, data)
		}
	}
	if strings.Contains(string(data), "s3cr3t") {
		t.Fatalf("a secret on disk:\n%s", data)
	}
	if filepath.Dir(args[i+1]) == filepath.Join(dir, s.Name) {
		t.Fatalf("the values file is in the stack directory: %s", args[i+1])
	}
}

// A written stack's variable without a default may get its value from
// the run (a binding's values): rigger stack validate is given the stack's
// own values as they are, typed, so that a missing value and a validation
// rule see what the servers will; a value a value form read (sensitive)
// is a placeholder, never the secret.
func TestRiggerValidateArgsGiveTheStacksOwnValues(t *testing.T) {
	dir := t.TempDir()
	s := &Stack{Name: "app",
		Values:    map[string]any{"replicas": 3, "image_tag": "1.2", "password": "s3cr3t", "workbook_secret_1": "other"},
		Sensitive: []string{"s3cr3t", "other"}, stackVars: []string{"workbook_secret_1"}}

	args, err := riggerValidateArgs(dir, s)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.Index(args, "--values")
	if i < 0 {
		t.Fatalf("args %q", args)
	}
	data, err := os.ReadFile(args[i+1])
	if err != nil {
		t.Fatal(err)
	}
	got := squash(string(data))
	for _, want := range []string{`replicas = 3`, `image_tag = "1.2"`, `password = "` + placeholderValue + `"`, `workbook_secret_1 = "` + placeholderValue + `"`} {
		if !strings.Contains(got, want) {
			t.Errorf("no %s in the values file:\n%s", want, data)
		}
	}
	if strings.Contains(string(data), "s3cr3t") || strings.Contains(string(data), "other") {
		t.Fatalf("a secret on disk:\n%s", data)
	}
}
