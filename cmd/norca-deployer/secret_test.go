// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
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

func TestSecretCreateKey(t *testing.T) {
	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", "")
	t.Chdir(t.TempDir())
	if code, stdout, stderr := execute(t, "secret", "create-key"); code != exitOK || !strings.Contains(stdout, "[OK]") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	first, err := os.ReadFile(".norca-deployer.key")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := crypto.ResolveMasterKey("", ""); err != nil {
		t.Fatalf("the new key does not parse: %v", err)
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(".norca-deployer.key"); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %v, %v; want 0600", fi.Mode().Perm(), err)
		}
	}

	code, _, stderr := execute(t, "secret", "create-key")
	if code != exitError || !strings.Contains(stderr, "already exists") {
		t.Fatalf("second create-key: code=%d stderr=%q", code, stderr)
	}
	if again, err := os.ReadFile(".norca-deployer.key"); err != nil || string(again) != string(first) {
		t.Fatalf("the existing key was changed: %q, %v", again, err)
	}
}

// The key file is created only when nothing is at its name: a symlink there
// (even one to a file that does not exist yet) is not followed, so the key
// does not land somewhere else (review 2026-11-28 S8.12: os.Stat, then
// os.WriteFile).
func TestSecretCreateKeyDoesNotFollowASymlink(t *testing.T) {
	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", "")
	dir := t.TempDir()
	t.Chdir(dir)
	target := filepath.Join(dir, "elsewhere.key")
	if err := os.Symlink(target, ".norca-deployer.key"); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	code, _, stderr := execute(t, "secret", "create-key")
	if code != exitError || !strings.Contains(stderr, "already exists") {
		t.Fatalf("code=%d stderr=%q, want the existing-key error", code, stderr)
	}
	if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the key was written through the symlink to %s (%v)", target, err)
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
