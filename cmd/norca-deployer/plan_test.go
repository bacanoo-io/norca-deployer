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

// plan says whether apply writes the configuration binding of a region of
// the regional mode; without trusted keys it warns what apply does about a
// Binding the region has, as federation.binding_without_keys says.
func TestPrintFederationBinding(t *testing.T) {
	fed := func(f config.Federation) *config.DeploymentPlan {
		f.Origin, f.Regions = "eu", []string{"eu", "us"}
		return &config.DeploymentPlan{Federation: &f}
	}
	tests := []struct {
		name string
		plan *config.DeploymentPlan
		want []string
	}{
		{name: "outside the mode", plan: &config.DeploymentPlan{}},
		{name: "trusted keys", plan: fed(config.Federation{TrustedKeys: []string{"a.pub", "b.pub"}}),
			want: []string{"Configuration Binding: norca-system/federation, 2 trusted keys, mode=apply\n"}},
		{name: "no keys", plan: fed(config.Federation{}),
			want: []string{"Configuration Binding: not written\n  [WARN] the plan gives no federation.trusted_keys", "apply goes on with a warning",
				"norca object delete -namespace norca-system gitops.norca.io/Binding federation"}},
		{name: "no keys, refuse", plan: fed(config.Federation{BindingWithoutKeys: config.BindingWithoutKeysRefuse}),
			want: []string{"[WARN]", "apply stops with an error"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			printFederationBinding(&out, tt.plan)
			if len(tt.want) == 0 && out.Len() != 0 {
				t.Fatalf("output %q", out.String())
			}
			for _, w := range tt.want {
				if !strings.Contains(out.String(), w) {
					t.Errorf("no %q in:\n%s", w, out.String())
				}
			}
		})
	}
}
