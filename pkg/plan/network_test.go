// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"strings"
	"testing"
)

// Every source list of tuning.firewall is checked: leafnode_cidrs goes into
// the firewall rules as a source like the others.
func TestFirewallSourceLists(t *testing.T) {
	for _, key := range []string{"cluster_cidrs", "api_cidrs", "leafnode_cidrs", "ephemeral_cidrs"} {
		t.Run(key, func(t *testing.T) {
			p := validPlan()
			p.Tuning.ApplyFirewallRules = true
			p.Tuning.Firewall = &FirewallConfig{}
			list := []string{"10.0.0.0/8", "not a cidr"}
			switch key {
			case "cluster_cidrs":
				p.Tuning.Firewall.ClusterCIDRs = list
			case "api_cidrs":
				p.Tuning.Firewall.APICIDRs = list
			case "leafnode_cidrs":
				p.Tuning.Firewall.LeafNodeCIDRs = list
			case "ephemeral_cidrs":
				p.Tuning.Firewall.EphemeralCIDRs = list
			}
			err := p.Validate()
			if err == nil || !strings.Contains(err.Error(), "tuning.firewall."+key+`: "not a cidr"`) {
				t.Fatalf("got %v", err)
			}
		})
	}
}
