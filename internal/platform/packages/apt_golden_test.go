// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package packages

import (
	"os"
	"path/filepath"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The steps of apt as the SSH executor runs them, against a golden file: with
// and without update_cache, a held package, a local file and the packages of
// the libvirt block.
func TestAptStepsGolden(t *testing.T) {
	file := filepath.Join(t.TempDir(), "one.deb")
	if err := os.WriteFile(file, []byte("one 1.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var got string
	for _, updates := range []bool{true, false} {
		hp := testHostPackages()
		hp.UpdateCache = &updates
		hp.Apt.Install = append(hp.Apt.Install, config.HostPackage{Name: "agent", Hold: true}, config.HostPackage{Name: "one", File: file},
			config.HostPackage{Name: "qemu"}, config.HostPackage{Name: "lock"})
		steps, err := Apt{}.Steps(Select(hp.Apt, testNode, false), Context{Plan: &config.DeploymentPlan{HostPackages: hp}, Arch: "amd64",
			Added: []string{"qemu", "lock"}, Optional: []string{"lock"}, Candidates: []Candidate{{"qemu", "main"}, {"agent", ""}}})
		if err != nil {
			t.Fatal(err)
		}
		got += dumpSSH(steps)
	}
	golden(t, "apt_steps_ssh.golden", got)
}
