// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

func testVault(t *testing.T) *crypto.Vault {
	t.Helper()
	_, key, err := crypto.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	vault, err := crypto.NewVault(key)
	if err != nil {
		t.Fatal(err)
	}
	return vault
}

// testPlan is a plan whose directory is a new temporary directory.
func testPlan(t *testing.T) *config.DeploymentPlan {
	t.Helper()
	const yaml = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
inventory:
  masters:
    - host: 10.0.0.1
      hostname: s1
`
	p, err := config.Parse([]byte(yaml), config.FormatYAML, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func readString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A secret stored in plain text before there was a master key is encrypted
// in place when an apply reads it with one: the management token, the gossip
// key, the installed nodes, the generated values, not only the CA key
// (review 2026-11-28 S7).
func TestReadSecretEncryptsAPlainSecretWithAMasterKey(t *testing.T) {
	plan := testPlan(t)
	plainStore, err := Open(plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	path := plainStore.Path("management-token")
	if plain, err := plainStore.WriteSecret(path, "tok-123"); err != nil || !plain {
		t.Fatalf("plain=%t err=%v", plain, err)
	}

	s, err := Open(plan, testVault(t))
	if err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.ReadSecret(path)
	if err != nil || !ok || got != "tok-123" {
		t.Fatalf("ReadSecret = %q, %t, %v", got, ok, err)
	}
	if raw := readString(t, path); !strings.HasPrefix(raw, crypto.EncryptedPrefix) || strings.Contains(raw, "tok-123") {
		t.Fatalf("the secret is still in plain text: %q", raw)
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v, %v; want 0600", fi.Mode().Perm(), err)
		}
	}
	if got, ok, err := s.ReadSecret(path); err != nil || !ok || got != "tok-123" {
		t.Fatalf("second read = %q, %t, %v", got, ok, err)
	}

	// The installed nodes go through the same path.
	inst, err := plainStore.LoadInstalled("eu")
	if err != nil {
		t.Fatal(err)
	}
	inst.Record(&config.NodeConfig{Host: "10.0.0.5", Hostname: "w5"}, config.RoleClient, "v0.2.0", nil)
	if err := plainStore.SaveInstalled(inst); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadInstalled("eu"); err != nil {
		t.Fatal(err)
	}
	if raw := readString(t, s.Path("nodes-eu.json")); !strings.HasPrefix(raw, crypto.EncryptedPrefix) {
		t.Fatalf("nodes-eu.json is still in plain text: %q", raw)
	}
}

// Commands that change nothing (plan, pki issue-*) never rewrite a file.
func TestReadSecretReadOnlyStoreDoesNotRewrite(t *testing.T) {
	plan := testPlan(t)
	path := filepath.Join(plan.BaseDir(), config.StateDirName, "management-token")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("tok-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok, err := OpenReadOnly(plan, testVault(t)).ReadSecret(path)
	if err != nil || !ok || got != "tok-123" {
		t.Fatalf("ReadSecret = %q, %t, %v", got, ok, err)
	}
	if raw := readString(t, path); raw != "tok-123\n" {
		t.Fatalf("a read-only store rewrote the file: %q", raw)
	}
}

// A file the user named in the plan (consul.token_file, ca_key_path) is
// decrypted when it is encrypted and never rewritten.
func TestReadUserSecretDoesNotRewrite(t *testing.T) {
	plan := testPlan(t)
	vault := testVault(t)
	s, err := Open(plan, vault)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(plan.BaseDir(), "consul.token")
	if err := os.WriteFile(path, []byte("consul-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.ReadUserSecret(path)
	if err != nil || !ok || got != "consul-tok" {
		t.Fatalf("ReadUserSecret = %q, %t, %v", got, ok, err)
	}
	if raw := readString(t, path); raw != "consul-tok\n" {
		t.Fatalf("the user's file was rewritten: %q", raw)
	}

	enc, err := vault.Encrypt("consul-tok")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(enc), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := s.ReadUserSecret(path); err != nil || !ok || got != "consul-tok" {
		t.Fatalf("encrypted: %q, %t, %v", got, ok, err)
	}
	if _, ok, err := s.ReadUserSecret(filepath.Join(plan.BaseDir(), "missing")); err != nil || ok {
		t.Fatalf("missing file: ok=%t err=%v", ok, err)
	}
}
