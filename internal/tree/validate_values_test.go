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
	s := &Stack{Name: "platform", Values: map[string]any{"workbook_secret_1": "s3cr3t", "workbook_kv_1": "plain"}}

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
	for _, name := range []string{"workbook_secret_1", "workbook_kv_1"} {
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
