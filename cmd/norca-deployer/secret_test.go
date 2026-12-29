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
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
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
	if code, _, stderr := execute(t, "plan", "--offline", "-c", plan); code != exitOK {
		t.Fatalf("exit code = %d (stderr: %q)", code, stderr)
	}
}

// With --file the output is the encrypted content of the whole file and
// nothing else, so that it can be written to the file a plan names.
func TestSecretEncryptFile(t *testing.T) {
	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", strings.Repeat("ab", 32))
	t.Chdir(t.TempDir())
	const content = "-----BEGIN FAKE-----\n\"quoted\" $HOME \\\n-----END FAKE-----\n\n"
	if err := os.WriteFile("plain.pem", []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := execute(t, "secret", "encrypt", "--file", "plain.pem")
	if code != exitOK || stderr != "" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	if !strings.HasPrefix(stdout, crypto.EncryptedPrefix) || strings.Count(stdout, "\n") != 1 || !strings.HasSuffix(stdout, "\n") {
		t.Fatalf("stdout = %q, want one line with the encrypted value alone", stdout)
	}
	if err := os.WriteFile("plain.pem.enc", []byte(stdout), 0o600); err != nil {
		t.Fatal(err)
	}
	vault, err := vaultIfAvailable()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := vault.Decrypt(strings.TrimSpace(stdout)); err != nil || got != content {
		t.Fatalf("decrypted %q, %v; want %q", got, err, content)
	}
	// The file of a plan is read without the line breaks around it, encrypted
	// or not.
	for _, name := range []string{"plain.pem", "plain.pem.enc"} {
		got, ok, err := state.OpenReadOnly(&config.DeploymentPlan{}, vault).ReadUserSecret(name)
		if err != nil || !ok || got != strings.TrimSpace(content) {
			t.Fatalf("%s: read %q, %t, %v; want %q", name, got, ok, err, strings.TrimSpace(content))
		}
	}
}

// What the command was given is a secret, also when the command line is
// wrong: no error has it.
func TestSecretEncryptErrorsDoNotShowTheValue(t *testing.T) {
	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", strings.Repeat("ab", 32))
	t.Chdir(t.TempDir())
	if err := os.WriteFile("empty", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("some", []byte("tops3cret"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name     string
		args     []string
		code     int
		inStderr string
	}{
		{"a PEM without --", []string{"-----BEGIN tops3cret\n-----END"}, exitUsage, "--file"},
		{"a value that looks like a flag", []string{"--tops3cret"}, exitUsage, "after --"},
		{"a value that looks like short flags", []string{"-tops3cret"}, exitUsage, "after --"},
		{"more than one value", []string{"tops3cret", "tops3cret"}, exitUsage, "accepts 1 arg(s), received 2"},
		{"a value and a file", []string{"--file", "some", "tops3cret"}, exitUsage, "not both"},
		{"a value as the file", []string{"--file", "tops3cret"}, exitError, "file of --file"},
		{"an empty file", []string{"--file", "empty"}, exitError, "is empty"},
		{"a directory", []string{"--file", "."}, exitError, "file of --file"},
		{"no name of a file", []string{"--file", ""}, exitUsage, "--file needs"},
		{"nothing", nil, exitUsage, "accepts 1 arg(s), received 0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := execute(t, append([]string{"secret", "encrypt"}, tt.args...)...)
			if code != tt.code || !strings.Contains(stderr, tt.inStderr) {
				t.Errorf("code = %d, want %d; stderr = %q, want %q in it", code, tt.code, stderr, tt.inStderr)
			}
			if stdout != "" || strings.Contains(stderr, "ps3cret") {
				t.Errorf("stdout = %q, stderr = %q; want no output and no part of the value", stdout, stderr)
			}
		})
	}

	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", "")
	if code, stdout, stderr := execute(t, "secret", "encrypt", "--file", "some"); code != exitError || stdout != "" ||
		!strings.Contains(stderr, "master encryption key not found") || strings.Contains(stderr, "ps3cret") {
		t.Errorf("without a master key: code = %d, stdout = %q, stderr = %q", code, stdout, stderr)
	}
}

// Only the token may be on the standard output: a user gives it to NORCA_TOKEN.
func TestSecretShowToken(t *testing.T) {
	const token = "0c5a1f2e-8f55-4b0c-9d2c-2f6e8a7b9c10"
	key, _, err := crypto.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := crypto.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := crypto.ResolveMasterKey(key, "")
	if err != nil {
		t.Fatal(err)
	}
	vault, err := crypto.NewVault(raw)
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := vault.Encrypt(token)
	if err != nil {
		t.Fatal(err)
	}
	const acl = "security: {acl: {enabled: true}}\n"

	for _, tt := range []struct {
		name, security, file, content, key string
		inStderr                           string // "" for a token on stdout
	}{
		{"encrypted", acl, "management-token-global", encrypted, key, ""},
		{"in plain text", acl, "management-token-global", token + "\n", "", ""},
		{"in plain text with a master key", acl, "management-token-global", token + "\n", key, ""},
		{"a file of the plan", "security: {acl: {enabled: true, management_token_output: .norca-deployer/own}}\n", "own", encrypted, key, ""},
		{"no master key", acl, "management-token-global", encrypted, "", "no master key is available"},
		{"another master key", acl, "management-token-global", encrypted, other, "management-token-global: decryption failed (bad key or corrupted data)"},
		{"no file", acl, "", "", key, "management-token-global has no token"},
		{"an empty file", acl, "management-token-global", "\n", key, "management-token-global has no token"},
		{"no ACLs", "", "management-token-global", encrypted, key, "security.acl.enabled"},
		{"ACLs that are off", "security: {acl: {enabled: false}}\n", "management-token-global", encrypted, key, "security.acl.enabled"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("NORCA_DEPLOYER_SECRET_KEY", tt.key)
			dir := t.TempDir()
			t.Chdir(dir)
			if err := os.WriteFile("plan.yaml", []byte("inventory: {masters: [{host: 10.1.0.11}]}\n"+tt.security), 0o600); err != nil {
				t.Fatal(err)
			}
			if tt.file != "" {
				if err := os.Mkdir(".norca-deployer", 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(".norca-deployer", tt.file), []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			code, stdout, stderr := execute(t, "secret", "show-token", "-c", "plan.yaml")
			switch {
			case tt.inStderr == "":
				if code != 0 || stdout != token+"\n" || stderr != "" {
					t.Errorf("exit code %d, stdout %q, stderr %q", code, stdout, stderr)
				}
			case code != exitError || stdout != "" || !strings.Contains(stderr, tt.inStderr) || strings.Contains(stderr, encrypted):
				t.Errorf("exit code %d, stdout %q, stderr %q, want %q in it", code, stdout, stderr, tt.inStderr)
			}

			// The command only reads.
			if tt.file != "" {
				if data, err := os.ReadFile(filepath.Join(".norca-deployer", tt.file)); err != nil || string(data) != tt.content {
					t.Errorf("the file has %q now, %v", data, err)
				}
			} else if _, err := os.Stat(".norca-deployer"); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the command made the directory of the state: %v", err)
			}
		})
	}
}
