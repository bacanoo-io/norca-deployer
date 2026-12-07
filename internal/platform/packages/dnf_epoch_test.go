// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package packages

import (
	"os/exec"
	"strings"
	"testing"
)

// dnf_expect logs the version a package is installed at, with an epoch
// other than 0 too (doc/errors.md 7.4); the epoch 0 is left out.
func TestDnfExpectLogsTheVersion(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}

	for versions, want := range map[string]string{
		"0:1.0-1":          "package p 1.0-1",
		"2:1.0-1":          "package p 2:1.0-1",
		"2:1.1-1\n2:1.0-1": "package p 2:1.1-1",
	} {
		script := "set -eu\ndie() { echo \"die $*\"; exit 1; }\nlog() { echo \"$*\"; }\n" + dnfFunctions +
			"\nrpm_versions() { printf '%s\n' '" + versions + "'; }\ndnf_expect p ''\n"
		out, err := exec.Command("sh", "-c", script).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != want {
			t.Errorf("%q: %q, %v; want %q", versions, out, err, want)
		}
	}
}
