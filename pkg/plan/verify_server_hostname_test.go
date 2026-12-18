// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import "testing"

// verify_server_hostname is on unless the plan turns it off: with it off,
// any certificate of the cluster CA is accepted as a server's.
func TestVerifiesServerHostname(t *testing.T) {
	cases := []struct {
		name   string
		format Format
		src    string
		want   bool
	}{
		{"unset, YAML", FormatYAML, "security:\n  tls_enabled: true\n", true},
		{"unset, HCL", FormatHCL, "security {\n  tls_enabled = true\n}\n", true},
		{"no security section", FormatYAML, "metadata:\n  name: x\n", true},
		{"true, YAML", FormatYAML, "security:\n  verify_server_hostname: true\n", true},
		{"false, YAML", FormatYAML, "security:\n  verify_server_hostname: false\n", false},
		{"true, HCL", FormatHCL, "security {\n  verify_server_hostname = true\n}\n", true},
		{"false, HCL", FormatHCL, "security {\n  verify_server_hostname = false\n}\n", false},
		{"false, JSON", FormatJSON, `{"security": {"verify_server_hostname": false}}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &DeploymentPlan{}
			var err error
			if tc.format == FormatHCL {
				err = decodeHCL([]byte(tc.src), "", p)
			} else {
				err = decodeYAML([]byte(tc.src), p)
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := p.Security.VerifiesServerHostname(); got != tc.want {
				t.Fatalf("VerifiesServerHostname() = %v, want %v", got, tc.want)
			}
		})
	}
}
