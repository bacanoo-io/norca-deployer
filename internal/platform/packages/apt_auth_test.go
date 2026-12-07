// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package packages

import (
	"strings"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// apt reads auth.conf as tokens split at whitespace, with no quoting: a
// decrypted password with a space or a line break would be cut or add a
// line of its own, so it is refused (doc/errors.md 7.4).
func TestAptPasswordOfOneToken(t *testing.T) {
	for _, password := range []string{"pa ss", "pa\tss", "p\nmachine evil.example.com"} {
		hp := testHostPackages()
		hp.Apt.Repositories[0].Auth = &config.RepositoryAuth{Username: "u", Password: "!enc:x"}
		resolve := func(string) (string, error) { return password, nil }

		_, err := Apt{}.Steps(Select(hp.Apt, testNode, false), Context{Plan: &config.DeploymentPlan{HostPackages: hp}, Arch: "amd64", Resolve: resolve})
		if err == nil || !strings.Contains(err.Error(), "auth.password") || strings.Contains(err.Error(), password) {
			t.Errorf("%q: err = %v", password, err)
		}
	}
}
