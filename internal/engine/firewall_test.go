// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"regexp"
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

// Two nodes whose interfaces have one address are one source.
func TestAllocMigrateFirewallSameAddress(t *testing.T) {
	plan := loadPlan(t, allocMigratePlan)
	plan.Network.InterfacePrefix = "eth"
	r := NewRunner(plan, nil)
	r.allocMigrateAddrs = map[string]string{"c-01": "10.1.0.11", "c-02": "10.1.0.11"}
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
	out := captureStdout(t, func() { r.resolveAllocMigrateAddresses(ts) })
	if n := strings.Count(out, "[WARN]"); n != 1 || !strings.Contains(out, "10.1.0.13") {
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
	plan := loadPlan(t, allocMigrateVPNPlan)
	r := NewRunner(plan, nil)
	ts := migTargets(plan, nil) // no interface answers: nothing is read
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

func TestPickInterfaceAddress(t *testing.T) {
	line := func(dev, cidr string) string {
		return "3: " + dev + "    inet " + cidr + " brd 10.255.255.255 scope global " + dev + "\\       valid_lft forever preferred_lft forever\n"
	}
	tests := []struct {
		name   string
		out    string
		re     string
		byName bool
		want   string
	}{
		// GetInterfaceIP sorts +size: the smaller netmask (the /24) first.
		{"two addresses, the /24 first", line("wg0", "10.8.0.5/32") + line("wg0", "10.8.0.2/24"), "wg0", true, "10.8.0.2"},
		{"same size, ip order", line("wg0", "10.8.0.2/24") + line("wg0", "10.9.0.2/24"), "wg0", true, "10.8.0.2"},
		{"link-local first is skipped", line("wg0", "169.254.3.4/16") + line("wg0", "10.8.0.2/24"), "wg0", true, "10.8.0.2"},
		{"only link-local", line("wg0", "169.254.3.4/16"), "wg0", true, ""},
		{"unanchored name: wg0 and wg01", line("wg01", "10.9.0.2/24") + line("wg0", "10.8.0.2/24"), "wg0", true, "10.9.0.2"},
		{"other interface", line("eth0", "10.1.0.2/24"), "wg0", true, ""},
		// Prefix and suffix templates: the first match, no filter or sort.
		{"prefix, first match", line("lo", "127.0.0.1/8") + line("wg1", "10.8.0.2/24") + line("wg2", "10.8.0.3/24"), "^wg", false, "10.8.0.2"},
		{"prefix, no sort", line("wg1", "10.8.0.2/32") + line("wg1", "10.8.1.2/24"), "^wg", false, "10.8.0.2"},
	}
	for _, tt := range tests {
		got, ok := pickInterfaceAddress(tt.out, regexp.MustCompile(tt.re), tt.byName)
		if tt.want == "" && ok || tt.want != "" && (!ok || got.String() != tt.want) {
			t.Errorf("%s: got %v %t, want %q", tt.name, got, ok, tt.want)
		}
	}
}

func TestAllocMigrateSkipsReadWithMigrateCIDRs(t *testing.T) {
	plan := loadPlan(t, allocMigrateVPNPlan)
	plan.Tuning.Firewall = &config.FirewallConfig{MigrateCIDRs: map[string][]string{"dc1": {"10.8.0.0/24"}}}
	r := NewRunner(plan, nil)
	ts := migTargets(plan, nil)
	ts[3].err = errors.New("ssh: no route to host")
	out := captureStdout(t, func() { r.resolveAllocMigrateAddresses(ts) })
	if out != "" || len(r.allocMigrateAddrs) != 0 || len(r.allocMigrateUnreached) != 0 {
		t.Fatalf("dc1 has migrate_cidrs, nothing is read: %q %v %v", out, r.allocMigrateAddrs, r.allocMigrateUnreached)
	}
}
