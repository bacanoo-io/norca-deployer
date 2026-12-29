// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The firewall summary of plan says how bridge mode is limited: by the
// nftables table on nodes with nft, not by the route rules ufw shows; with
// any source there is nothing to say. Without open_ephemeral_ports it says who
// reaches the ports of the allocations all the same.
func TestPrintFirewallBridgeMode(t *testing.T) {
	tests := []struct {
		name  string
		fw    *config.FirewallConfig
		close bool // without open_ephemeral_ports
		want  []string
		never []string
	}{
		{
			name: "default_deny, and no open ports", close: true,
			fw: &config.FirewallConfig{ClusterCIDRs: []string{"10.77.0.0/16"}, DefaultDeny: true},
			want: []string{"  Bridge mode:   only the sources of extra_ports, by the nftables table inet norca on nodes with nft " +
				"(not filtered without nft)\n"},
			never: []string{"Allocations:"},
		},
		{
			name: "no default_deny, and no open ports", close: true,
			fw: &config.FirewallConfig{ClusterCIDRs: []string{"10.77.0.0/16"}},
			want: []string{"  Bridge mode:   ANY source, also on nodes whose ufw or firewalld denies incoming traffic " +
				"(set default_deny)\n"},
			never: []string{"Allocations:"},
		},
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
			plan.Tuning.ApplyFirewallRules, plan.Tuning.OpenEphemeralPorts, plan.Tuning.Firewall = true, !tt.close, tt.fw
			var out bytes.Buffer
			printFirewall(&out, plan, asItIs)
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

// Every node of an inventory directory is shown with its file, in the text
// and in the JSON. A node of the plan has no source.
func TestPlanShowsTheSourceOfTheNodes(t *testing.T) {
	root := t.TempDir()
	for name, text := range map[string]string{
		"us-east/cluster.hcl": "metadata {\n  region = \"us-east\"\n}\ninventory {\n  dir = \"../inventory\"\n}\n",
		"inventory/us-east/nodes.yaml": "masters: [{host: 10.0.0.1, hostname: s1}]\nclients: [{host: 10.0.0.2, hostname: w1}]\n" +
			"decommission:\n  - {host: 10.0.0.9, hostname: w9, role: client, connection: {ssh_user: root}}\n  - {hostname: w8}\n",
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	plan := filepath.Join(root, "us-east", "cluster.hcl")
	const file = "../inventory/us-east/nodes.yaml: "

	code, out, stderr := execute(t, "plan", "--offline", "-c", plan)
	if code != exitOK {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	status := out[strings.Index(out, "Node Status"):]
	for node, entry := range map[string]string{"s1": "masters[0]", "w1": "clients[0]", "w9": "decommission[0]", "w8": "decommission[1]"} {
		found := false
		for line := range strings.Lines(status) {
			found = found || strings.HasPrefix(line, "  - "+node+" ") && strings.HasSuffix(line, " ("+file+entry+")\n")
		}
		if !found {
			t.Errorf("no line of %s with %s in:\n%s", node, file+entry, status)
		}
	}

	code, out, stderr = execute(t, "plan", "--offline", "-c", plan, "-o", "json")
	if code != exitOK {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	var res planResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Masters) != 1 || res.Masters[0].Source != file+"masters[0]" || len(res.Clients) != 1 || res.Clients[0].Source != file+"clients[0]" {
		t.Errorf("masters %+v, clients %+v", res.Masters, res.Clients)
	}
	var got []string
	for _, n := range res.Nodes {
		got = append(got, n.Key+" "+n.Source)
	}
	want := []string{"s1 " + file + "masters[0]", "w1 " + file + "clients[0]", "w9 " + file + "decommission[0]", "w8 " + file + "decommission[1]"}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}

	code, out, stderr = execute(t, "plan", "--offline", "-c", exampleSingleNode, "-o", "json")
	if code != exitOK || strings.Contains(out, `"source": ""`) || strings.Count(out, `"source"`) != 1 { // the one of the release
		t.Errorf("a plan with its nodes in it (exit code %d, %s):\n%s", code, stderr, out)
	}
}

// The programs are listed with their source, without the query of a URL,
// which can have a token.
func TestPlanShowsThePrograms(t *testing.T) {
	plan := filepath.Join(t.TempDir(), "cluster.yaml")
	text := `
metadata: {region: eu}
programs:
  - {name: tool, url: "https://example.com/tool-{arch}?token=hunter2", checksum_sha256: ` + strings.Repeat("a", 64) + `, roles: [client]}
  - {name: local, file: cluster.yaml}
inventory:
  masters: [{host: 10.0.0.1, hostname: s1}]
`
	if err := os.WriteFile(plan, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := execute(t, "plan", "--offline", "-c", plan)
	if code != exitOK {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	want := "Programs (2):\n  - tool: https://example.com/tool-{arch} (roles: client)\n  - local: cluster.yaml (all nodes)\n"
	if !strings.Contains(out, want) || strings.Contains(out, "hunter2") {
		t.Errorf("no %q in:\n%s", want, out)
	}
}
