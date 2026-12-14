// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/state"
)

// With a master key, apply encrypts the deployer's own secrets that are still
// in plain text when it reads them, but a file the user named in the plan,
// such as consul.token_file, stays as it is.
func TestApplyEncryptsOwnPlainSecretsOnly(t *testing.T) {
	plan := strings.Replace(bootstrapPlan, "release:", "consul: {token_file: consul.token}\nrelease:", 1)
	r, _, _ := bootstrapRunner(t, plan)
	tokenPath := filepath.Join(r.plan.BaseDir(), "consul.token")
	if err := os.WriteFile(tokenPath, []byte("consul-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The installed nodes of an apply without a master key.
	inst, err := r.store.LoadInstalled("eu")
	if err != nil {
		t.Fatal(err)
	}
	inst.Record(&r.plan.Inventory.Masters[0], "master", "v0.2.0", nil)
	if err := r.store.SaveInstalled(inst); err != nil {
		t.Fatal(err)
	}

	r.vault = testVault(t)
	if r.store, err = state.Open(r.plan, r.vault); err != nil {
		t.Fatal(err)
	}
	if err := r.resolveConsulToken(); err != nil {
		t.Fatal(err)
	}
	if r.consulToken != "consul-secret" {
		t.Fatalf("consul token %q", r.consulToken)
	}
	if got := readFile(t, tokenPath); got != "consul-secret\n" {
		t.Fatalf("the consul token file named in the plan was rewritten: %q", got)
	}

	if err := r.loadInventory(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, r.store.Path("nodes-eu.json")); !strings.HasPrefix(got, crypto.EncryptedPrefix) {
		t.Fatalf("nodes-eu.json is still in plain text with a master key:\n%s", got)
	}
}
