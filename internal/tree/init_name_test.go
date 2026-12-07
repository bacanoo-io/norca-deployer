// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Init refuses a name the manifest would refuse, before it writes
// anything: every command failed on the workbook it made
// (doc/errors.md 4.12).
func TestInit_RefusesABadName(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "Cluster_Config")

	written, err := Init(dir, "Cluster_Config")
	if err == nil || !strings.Contains(err.Error(), `"Cluster_Config"`) || !strings.Contains(err.Error(), "--name") {
		t.Fatalf("err = %v", err)
	}
	if len(written) != 0 {
		t.Fatalf("wrote %v", written)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the directory was made: %v", err)
	}
}
