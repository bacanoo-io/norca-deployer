// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"strings"
	"testing"
)

func TestCRBStep(t *testing.T) {
	tests := []struct {
		name, id, version, arch string
		want, not               []string
	}{
		{name: "rocky 9", id: "rocky", version: "9.6", arch: "amd64",
			want: []string{"dnf config-manager --set-enabled crb", "dnf -y -q install dnf-plugins-core", "dnf config-manager setopt crb.enabled=1"},
			not:  []string{"subscription-manager"}},
		{name: "rhel 9.5", id: "rhel", version: "9.5", arch: "amd64",
			want: []string{"subscription-manager repos --enable codeready-builder-for-rhel-9-x86_64-rpms"},
			not:  []string{"--set-enabled crb"}},
		{name: "rhel 10 arm64", id: "rhel", version: "10.0", arch: "arm64",
			want: []string{"codeready-builder-for-rhel-10-aarch64-rpms"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := facts(tt.id, tt.version)
			f.Arch = tt.arch
			s := CRBStep(f)
			if !strings.Contains(s.Check, "dnf repolist --enabled") || !strings.Contains(s.Check, "crb|codeready-builder") {
				t.Errorf("check: %s", s.Check)
			}
			for _, w := range tt.want {
				if !strings.Contains(s.Apply, w) {
					t.Errorf("the apply lacks %q:\n%s", w, s.Apply)
				}
			}
			for _, w := range tt.not {
				if strings.Contains(s.Apply, w) {
					t.Errorf("the apply has %q:\n%s", w, s.Apply)
				}
			}
		})
	}
}
