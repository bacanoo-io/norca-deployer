// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"strings"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The firewall summary of plan says how bridge mode is limited: by the
// nftables table on nodes with nft, not by the route rules ufw shows; with
// any source there is nothing to say.
func TestPrintFirewallBridgeMode(t *testing.T) {
	tests := []struct {
		name  string
		fw    *config.FirewallConfig
		want  []string
		never []string
	}{
		{
			name: "default_deny",
			fw:   &config.FirewallConfig{ClusterCIDRs: []string{"10.77.0.0/16"}, DefaultDeny: true},
			want: []string{"  Allocations:   10.77.0.0/16\n", "  Bridge mode:   the same sources, by the nftables table inet norca on nodes with nft (not filtered without nft)\n"},
		},
		{
			name: "without default_deny",
			fw:   &config.FirewallConfig{EphemeralCIDRs: []string{"192.0.2.0/24"}},
			want: []string{"  Allocations:   192.0.2.0/24\n", "whose ufw or firewalld denies incoming traffic; not filtered elsewhere (set default_deny)"},
		},
		{
			name:  "any source",
			fw:    &config.FirewallConfig{DefaultDeny: true},
			want:  []string{"  Allocations:   ANY source\n"},
			never: []string{"Bridge mode"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := &config.DeploymentPlan{}
			plan.Tuning.ApplyFirewallRules, plan.Tuning.OpenEphemeralPorts, plan.Tuning.Firewall = true, true, tt.fw
			var out bytes.Buffer
			printFirewall(&out, plan)
			for _, w := range tt.want {
				if !strings.Contains(out.String(), w) {
					t.Errorf("no %q in:\n%s", w, out.String())
				}
			}
			for _, w := range tt.never {
				if strings.Contains(out.String(), w) {
					t.Errorf("%q in:\n%s", w, out.String())
				}
			}
		})
	}
}
