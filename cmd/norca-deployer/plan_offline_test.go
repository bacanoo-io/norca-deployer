// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// copyFile copies a file of the tests, and makes the directory for it.
func copyFile(t *testing.T, from, to string) {
	t.Helper()
	data, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// goldenPlans are the plans whose output was recorded with the program of the commit
// 79c1c88, in which plan did not read the nodes yet.
func goldenPlans(t *testing.T) map[string]string {
	t.Helper()
	dir := t.TempDir()
	copyFile(t, "testdata/plan/all.yaml", filepath.Join(dir, "all.yaml"))
	copyFile(t, "testdata/plan/all.nodes-eu.json", filepath.Join(dir, config.StateDirName, "nodes-eu.json"))
	return map[string]string{
		"all":       filepath.Join(dir, "all.yaml"),
		"small":     "testdata/plan/small.yaml",
		"inventory": "testdata/plan/inventory/eu/cluster.hcl",
	}
}

// plan --offline prints byte for byte what plan printed before it read the nodes. The
// golden files are that output: do not make them again with this program. The plans tell the
// addresses of their nodes, so none is on a network card (TestOffline_Addresses).
func TestPlanOffline_Golden(t *testing.T) {
	for name, path := range goldenPlans(t) {
		for _, format := range []string{formatText, formatJSON} {
			t.Run(name+"/"+format, func(t *testing.T) {
				want, err := os.ReadFile(filepath.Join("testdata", "plan", name+"."+format+".golden"))
				if err != nil {
					t.Fatal(err)
				}
				code, out, stderr := execute(t, "plan", "--offline", "-c", path, "-o", format)
				if code != exitOK || stderr != "" || out != string(want) {
					t.Errorf("exit code %d, stderr %q, output:\n%s\nwant:\n%s", code, stderr, out, want)
				}
			})
		}
	}
}
