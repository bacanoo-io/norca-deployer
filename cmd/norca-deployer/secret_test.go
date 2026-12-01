// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// A master key that was named but cannot be used stops the command; without
// the check the commands ran as if there were no key and wrote the secrets
// unencrypted (review 2026-11-28 S1).
func TestUnusableMasterKeyIsAnError(t *testing.T) {
	plan, err := filepath.Abs(exampleSingleNode)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		args     []string
		env      string
		inStderr string
	}{
		{"a malformed --secret-key", []string{"plan", "-c", plan, "--secret-key", "not-a-valid-key"}, "", "invalid format"},
		{"a missing --secret-key-file", []string{"plan", "-c", plan, "--secret-key-file", "typo.key"}, "", "typo.key"},
		{"a malformed environment variable", []string{"plan", "-c", plan}, "not-a-valid-key", "invalid format"},
		{"pki issue-intermediate", []string{"pki", "issue-intermediate", "-c", plan, "--name", "mesh", "--secret-key", "not-a-valid-key"}, "", "invalid format"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("NORCA_DEPLOYER_SECRET_KEY", tt.env)
			t.Chdir(t.TempDir())
			code, _, stderr := execute(t, tt.args...)
			if code != exitError {
				t.Fatalf("exit code = %d, want %d (stderr: %q)", code, exitError, stderr)
			}
			if !strings.Contains(stderr, "master key") || !strings.Contains(stderr, tt.inStderr) {
				t.Fatalf("stderr = %q, want the master key and %q in it", stderr, tt.inStderr)
			}
		})
	}
}

// The resolver of the GitOps and workbook commands reports an unusable key
// at the first encrypted value instead of "no master key is available".
func TestSecretResolverUnusableMasterKey(t *testing.T) {
	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", "")
	t.Chdir(t.TempDir())
	old := secretKey
	secretKey = "not-a-valid-key"
	t.Cleanup(func() { secretKey = old })

	resolve := secretResolver()
	if got, err := resolve("plain"); err != nil || got != "plain" {
		t.Fatalf("a plain value: %q, %v", got, err)
	}
	_, err := resolve("!enc:v1:aes-gcm:AAAA")
	if err == nil || !strings.Contains(err.Error(), "master key") || !strings.Contains(err.Error(), "invalid format") {
		t.Fatalf("err = %v, want the error of the master key", err)
	}
}

// Without any source of the key the commands still run, unencrypted.
func TestNoMasterKeyIsNotAnError(t *testing.T) {
	plan, err := filepath.Abs(exampleSingleNode)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", "")
	t.Chdir(t.TempDir())
	if code, _, stderr := execute(t, "plan", "-c", plan); code != exitOK {
		t.Fatalf("exit code = %d (stderr: %q)", code, stderr)
	}
}
