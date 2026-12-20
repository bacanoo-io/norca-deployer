// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const allocMigratePlan = `
metadata: {name: prod, region: eu, datacenter: dc1}
release: {version: v0.2.0}
security:
  tls_enabled: true
inventory:
  masters:
    - host: 10.0.0.1
  clients:
    - host: 10.1.0.11
      hostname: c-01
    - host: 10.1.0.12
      hostname: c-02
      cluster_address: 10.1.1.12
    - host: 10.2.0.21
      hostname: c-03
      datacenter: dc2
`

// migrateExtra returns the extra rule of the direct migration port, if any.
func migrateExtra(spec firewall.Spec, port string) *firewall.Extra {
	for i := range spec.Extra {
		if spec.Extra[i].Port == port {
			return &spec.Extra[i]
		}
	}
	return nil
}

func TestAllocMigrateFirewall(t *testing.T) {
	plan := loadPlan(t, allocMigratePlan)
	r := NewRunner(plan, nil)
	ts := migTargets(plan, nil) // master, c-01, c-02, c-03

	got := migrateExtra(r.firewallSpec(ts[1]), "4651")
	if got == nil || got.Proto != "tcp" || !slices.Equal(got.Sources, []string{"10.1.0.11/32", "10.1.1.12/32"}) {
		t.Fatalf("dc1 client: %+v", got)
	}
	if got := migrateExtra(r.firewallSpec(ts[2]), "4651"); got == nil || !slices.Equal(got.Sources, []string{"10.1.0.11/32", "10.1.1.12/32"}) {
		t.Fatalf("second dc1 client: %+v", got)
	}
	if got := migrateExtra(r.firewallSpec(ts[3]), "4651"); got == nil || !slices.Equal(got.Sources, []string{"10.2.0.21/32"}) {
		t.Fatalf("dc2 client: %+v", got)
	}
	// A server-only master has no client, so no rule.
	if got := migrateExtra(r.firewallSpec(ts[0]), "4651"); got != nil {
		t.Fatalf("server-only master: %+v", got)
	}

	// migrate_cidrs of a datacenter replace its sources.
	plan.Tuning.Firewall = &config.FirewallConfig{MigrateCIDRs: map[string][]string{"dc1": {"10.1.0.0/24"}}}
	got = migrateExtra(r.firewallSpec(ts[1]), "4651")
	if got == nil || !slices.Equal(got.Sources, []string{"10.1.0.0/24"}) {
		t.Fatalf("with migrate_cidrs: %+v", got)
	}
	if got := migrateExtra(r.firewallSpec(ts[3]), "4651"); got == nil || !slices.Equal(got.Sources, []string{"10.2.0.21/32"}) {
		t.Fatalf("other datacenter keeps its own: %+v", got)
	}

	// A configured port is the one opened.
	plan.Network.Ports.AllocMigrate = 4700
	if got := migrateExtra(r.firewallSpec(ts[1]), "4700"); got == nil {
		t.Fatal("port 4700 not opened")
	}
	if got := migrateExtra(r.firewallSpec(ts[1]), "4651"); got != nil {
		t.Fatalf("default port still opened: %+v", got)
	}
}

func TestAllocMigrateFirewallMasterWithClient(t *testing.T) {
	plan := loadPlan(t, strings.Replace(allocMigratePlan, "    - host: 10.0.0.1\n", "    - host: 10.0.0.1\n      client_settings: {}\n", 1))
	r := NewRunner(plan, nil)
	ts := migTargets(plan, nil)
	got := migrateExtra(r.firewallSpec(ts[0]), "4651")
	want := []string{"10.0.0.1/32", "10.1.0.11/32", "10.1.1.12/32"}
	if got == nil || !slices.Equal(got.Sources, want) {
		t.Fatalf("master with a client: %+v", got)
	}
}

func TestAllocMigrateFirewallUnresolvedAddress(t *testing.T) {
	plan := loadPlan(t, allocMigratePlan)
	plan.Network.InterfacePrefix = "eth"
	r := NewRunner(plan, nil)
	ts := migTargets(plan, nil)
	spec, warnings := r.firewallSpecWarnings(ts[1])
	// Addresses are interface templates: no source, so no rule (empty
	// sources would mean any).
	if got := migrateExtra(spec, "4651"); got != nil {
		t.Fatalf("rule without sources: %+v", got)
	}
	if len(warnings) == 0 || !strings.Contains(strings.Join(warnings, "\n"), "migrate_cidrs") {
		t.Fatalf("warnings %q", warnings)
	}
	// migrate_cidrs makes the rule possible again.
	plan.Tuning.Firewall = &config.FirewallConfig{MigrateCIDRs: map[string][]string{"dc1": {"10.1.0.0/16"}}}
	spec, warnings = r.firewallSpecWarnings(ts[1])
	if got := migrateExtra(spec, "4651"); got == nil || !slices.Equal(got.Sources, []string{"10.1.0.0/16"}) || len(warnings) != 0 {
		t.Fatalf("with migrate_cidrs: %+v, warnings %q", got, warnings)
	}
}
