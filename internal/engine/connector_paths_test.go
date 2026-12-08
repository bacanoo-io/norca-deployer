// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// ssh_key_path and known_hosts_file are relative to the plan, as its other
// paths, not to the working directory (doc/errors.md 3.8). The node is not
// reached (port 1): what counts is that the files were found.
func TestCreateConnectorReadsThePathsOfThePlan(t *testing.T) {
	dir := t.TempDir()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "id_ed25519"), pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "known_hosts"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	src := "inventory:\n  masters:\n    - host: 127.0.0.1\n      connection:\n        ssh_port: 1\n        ssh_key_path: id_ed25519\n" +
		"        host_key_checking: strict\n        known_hosts_file: known_hosts\n"
	path := filepath.Join(dir, "plan.yaml")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	plan, err := config.LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())

	_, err = NewRunner(plan, nil).createConnector(&plan.Inventory.Masters[0])
	if err == nil {
		t.Fatal("connected to port 1")
	}
	for _, bad := range []string{"failed to read private key file", "known_hosts", "no such file", "cannot find the file"} {
		if strings.Contains(err.Error(), bad) {
			t.Fatalf("a file of the plan was not found: %v", err)
		}
	}
}
