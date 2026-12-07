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

// A written stack's own values (values/default.vars.hcl, the run's) are
// typed and may be checked by its validation rules: they keep their
// values, and only the variables the build made get a placeholder.
func TestRiggerValidateArgsKeepTheStacksOwnValues(t *testing.T) {
	dir := t.TempDir()
	s := &Stack{Name: "app", Values: map[string]any{"replicas": 3, "workbook_secret_1": "s3cr3t", "kv_value_1": "plain"},
		stackVars: []string{"workbook_secret_1"}, plainVars: []string{"kv_value_1"}}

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
	if strings.Contains(string(data), "replicas") || !strings.Contains(string(data), "workbook_secret_1") || !strings.Contains(string(data), "kv_value_1") {
		t.Fatalf("the values file:\n%s", data)
	}

	// No variable of the build: no values file.
	own := &Stack{Name: "own", Values: map[string]any{"replicas": 3}}
	if args, err := riggerValidateArgs(dir, own); err != nil || slices.Contains(args, "--values") {
		t.Fatalf("a stack of its own values only: %q, %v", args, err)
	}
}
