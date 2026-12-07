// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package packages

import (
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A failed read of the repository metadata of dnf or apk is tried again on
// the next apply, although the files are in place already: the check is a
// stamp of the files, which the host computes and writes after a
// successful read, as apt has (doc/errors.md 7.2).
func TestRepositoryMetadataStamped(t *testing.T) {
	hpDnf := testDnfPackages()
	steps, err := Dnf{}.Steps(SelectDnf(hpDnf.Dnf, testNode, false), Context{Plan: &plan.DeploymentPlan{HostPackages: hpDnf}, Arch: "amd64",
		Resolve: func(v string) (string, error) { return strings.TrimPrefix(v, "!enc:"), nil }})
	if err != nil {
		t.Fatal(err)
	}
	dnf := stepNamed(t, steps, "dnf repository docker")

	hpApk := testApkPackages()
	steps, err = Apk{}.Steps(SelectApk(hpApk.Apk, testNode, false), Context{Plan: &plan.DeploymentPlan{HostPackages: hpApk}, Arch: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	apk := stepNamed(t, steps, "apk repositories")

	for _, tt := range []struct {
		name, check, apply, stamp string
	}{
		{"dnf", dnf.Check, dnf.Apply, DnfIndexDir + "/docker"},
		{"apk", apk.Check, apk.Apply, ApkIndexDir + "/repositories"},
	} {
		if !strings.Contains(tt.check, tt.stamp) || !strings.Contains(tt.check, "sha256sum") {
			t.Errorf("%s check %q: no stamp", tt.name, tt.check)
		}
		if !strings.Contains(tt.apply, "sha256sum >'"+tt.stamp+"'") {
			t.Errorf("%s apply writes no stamp:\n%s", tt.name, tt.apply)
		}
	}
}
