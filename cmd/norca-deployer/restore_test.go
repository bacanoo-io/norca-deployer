// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The flags come to the restore, which looks at them before it connects to a node.
func TestRestoreCommand(t *testing.T) {
	dir := t.TempDir()
	plan, identity := filepath.Join(dir, "cluster.yaml"), filepath.Join(dir, "identity.txt")
	for path, text := range map[string]string{identity: "x\n", plan: `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1, connection: {ssh_user: root}}
`} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for want, args := range map[string][]string{
		"--age-identity is missing":                           {"--backup", "latest"},
		"the plan has no backup section, so --from must name": {"--backup", "latest", "--age-identity", identity},
		"--backup is missing":                                 {"--from", "file:///srv/backups", "--age-identity", identity},
		"the plan has no node with this name":                 {"--accept-new-host-key", "s9", "--age-identity", identity},
		"--from has a login in it":                            {"--from", "s3://a:b@c/d", "--backup", "latest", "--age-identity", identity},
		"unknown command \"now\" for \"norca-d":               {"now"},
	} {
		code, _, stderr := execute(t, append([]string{"restore", "-c", plan}, args...)...)
		if code == 0 || !strings.Contains(stderr, want) {
			t.Errorf("%q: exit %d, %s", args, code, stderr)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".norca-deployer", "restore-eu.json")); len(left) != 0 {
		t.Error("a restore began")
	}
}
