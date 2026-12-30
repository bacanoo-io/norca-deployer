// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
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

// Two nodes with one address are one source.
func TestAllocMigrateFirewallSameAddress(t *testing.T) {
	plan := loadPlan(t, strings.Replace(allocMigratePlan, "cluster_address: 10.1.1.12", "cluster_interface: docker0", 1))
	r := NewRunner(plan, nil)
	for i := range plan.Inventory.Clients {
		if n := &plan.Inventory.Clients[i]; n.ClusterInterface != "" {
			n.FoundAddress = "10.1.0.11" // an apply stops here, and a plan shows the rules all the same
		}
	}
	got := migrateExtra(r.firewallSpec(migTargets(plan, nil)[1]), "4651")
	if got == nil || !slices.Equal(got.Sources, []string{"10.1.0.11/32"}) {
		t.Fatalf("got %+v", got)
	}
}

// The nodes of a run that only reads share the lines of nftables that were read.
func TestFirewallSpec_NFTLines(t *testing.T) {
	plan := loadPlan(t, allocMigratePlan)
	r := NewRunner(plan, nil)
	node := migTargets(plan, nil)[1]
	if r.firewallSpec(node).NFTLines != nil {
		t.Error("an apply compares no lines")
	}
	r.reading = &reading{}
	if r.firewallSpec(node).NFTLines != &r.reading.nftLines {
		t.Error("the lines are not those of the run")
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
	plan := loadPlan(t, strings.NewReplacer("inventory:\n", "network: {bind_address: 0.0.0.0}\ninventory:\n",
		"host: 10.1.0.11", "host: client-1", "cluster_address: 10.1.1.12", "cluster_address: client-2").Replace(allocMigratePlan))
	r := NewRunner(plan, nil)
	ts := migTargets(plan, nil)
	spec, warnings := r.firewallSpecWarnings(ts[1])
	// Addresses are names: no source, so no rule (empty sources would mean
	// any).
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

// default_deny that ufw refuses is an error of the node, and the warnings of the other
// rules come before it: they can say why.
func TestConfigureFirewall_DenyRefused(t *testing.T) {
	plan := loadPlan(t, allocMigratePlan)
	plan.Tuning.ApplyFirewallRules, plan.Tuning.Firewall = true, &config.FirewallConfig{DefaultDeny: true, ExtraPorts: []config.FirewallPort{{Port: "9100", Roles: []string{config.RoleMaster}}}}
	r := NewRunner(plan, nil)
	node := migTargets(plan, nil)[0]
	conn := connector.NewFakeConnector()
	conn.Handler = func(cmd string) (string, error, bool) {
		switch {
		case strings.HasPrefix(cmd, "command -v ufw >/dev/null && ufw status"):
			return "Status: active", nil, true
		case strings.HasPrefix(cmd, "ufw allow 9100/tcp"), cmd == "ufw default deny incoming":
			return "ERROR: no lock", errors.New("exit status 1"), true
		}
		return "", nil, true
	}
	node.conn = conn
	var err error
	out := captureStdout(t, func() { err = r.configureFirewall(node) })
	if err == nil || err.Error() != "firewall: default_deny: ufw default deny incoming: ERROR: no lock" {
		t.Errorf("err %v", err)
	}
	if strings.Count(out, "[WARN]") != 1 || !strings.Contains(out, "[WARN] [10.0.0.1] firewall (ufw): ufw allow 9100/tcp") {
		t.Errorf("output:\n%s", out)
	}
}

const allocMigrateVPNPlan = `
metadata: {name: prod, region: eu, datacenter: dc1}
release: {version: v0.2.0}
security:
  tls_enabled: true
network:
  interface_prefix: wg
tuning:
  apply_firewall_rules: true
inventory:
  masters:
    - host: 10.0.0.1
  clients:
    - host: 10.1.0.11
      hostname: c-01
    - host: 10.1.0.12
      hostname: c-02
    - host: 10.1.0.13
      hostname: c-03
    - host: 10.2.0.21
      hostname: c-04
      datacenter: dc2
`

func TestAllocMigrateFirewallInterfaceAddresses(t *testing.T) {
	plan := loadPlan(t, allocMigrateVPNPlan)
	r := NewRunner(plan, nil)
	addrs := map[string]map[string][]string{
		"10.1.0.11": {"eth0": {"10.1.0.11/24"}, "wg0": {"10.8.0.2/24"}},
		"10.1.0.12": {"eth0": {"10.1.0.12/24"}, "wg0": {"10.8.0.3/24"}},
		"10.2.0.21": {"wg0": {"10.9.0.2/24"}},
	}
	ts := migTargets(plan, addrs) // master, c-01, c-02, c-03, c-04
	// c-03 is not reached.
	ts[3].err = errors.New("ssh: no route to host")
	ts[3].conn = nil
	out := captureStdout(t, func() {
		if err := r.resolveAddresses(nil, ts); err != nil {
			t.Error(err)
		}
	})
	if n := strings.Count(out, "[WARN] firewall"); n != 1 || !strings.Contains(out, "[WARN] firewall: 10.1.0.13 not reached") {
		t.Fatalf("pre-pass output (want one warning naming 10.1.0.13):\n%s", out)
	}
	// The node that gets the allocation opens the connection, and its peers have the rule.
	if !strings.Contains(out, "a migration to them uses the relay") {
		t.Errorf("the warning has the wrong direction:\n%s", out)
	}
	var warnings []string
	for _, i := range []int{1, 2, 4} {
		spec, w := r.firewallSpecWarnings(ts[i])
		warnings = append(warnings, w...)
		want := []string{"10.8.0.2/32", "10.8.0.3/32"}
		if i == 4 {
			want = []string{"10.9.0.2/32"}
		}
		if got := migrateExtra(spec, "4651"); got == nil || !slices.Equal(got.Sources, want) {
			t.Fatalf("node %d: %+v, want %v", i, got, want)
		}
	}
	if len(warnings) != 0 {
		t.Fatalf("the unreached node is named by the pre-pass only: %q", warnings)
	}
}

func TestAllocMigrateFirewallWarnsOncePerDatacenter(t *testing.T) {
	plan := loadPlan(t, strings.NewReplacer("  interface_prefix: wg\n", "  bind_address: 0.0.0.0\n", "host: 10.", "host: node-10.").Replace(allocMigrateVPNPlan))
	r := NewRunner(plan, nil)
	ts := migTargets(plan, nil) // no node has an IP address
	var all []string
	for _, i := range []int{1, 2, 3, 4} {
		_, w := r.firewallSpecWarnings(ts[i])
		all = append(all, w...)
	}
	// dc1: one "no IP address" and one "not opened"; dc2: the same.
	if len(all) != 4 {
		t.Fatalf("warnings %q", all)
	}
}

// Without a rule that needs the address nobody hears that a node was not read.
func TestResolveAddresses_NoRuleNeedsThem(t *testing.T) {
	for name, change := range map[string]func(*config.TuningConfig){
		"migrate_cidrs": func(c *config.TuningConfig) {
			c.Firewall = &config.FirewallConfig{MigrateCIDRs: map[string][]string{"dc1": {"10.8.0.0/24"}}}
		},
		"no firewall rules": func(c *config.TuningConfig) { c.ApplyFirewallRules = false },
	} {
		plan := loadPlan(t, allocMigrateVPNPlan)
		change(&plan.Tuning)
		r := NewRunner(plan, nil)
		ts := migTargets(plan, nil)
		ts[3].err = errors.New("ssh: no route to host")
		out := captureStdout(t, func() {
			if err := r.resolveAddresses(nil, ts[3:4]); err != nil {
				t.Error(err)
			}
		})
		if out != "" || !r.addrs.unknown["c-03"] {
			t.Errorf("%s: %q, unknown %v", name, out, r.addrs.unknown)
		}
	}
}
