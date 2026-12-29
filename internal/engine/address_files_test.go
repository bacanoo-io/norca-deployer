// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// cardPrefixPlan has nodes with three addresses each: that of the login, that of the card that
// network.interface_prefix names, and for s2 and c2 the one that the plan tells.
var cardPrefixPlan = strings.NewReplacer(
	"inventory:\n", "network: {interface_prefix: wg}\nhosts: {servers: true}\ntuning: {apply_firewall_rules: true}\ninventory:\n",
	"release: {version: v0.2.0}\nsecurity:\n", "release: {version: v0.2.0}\nsecurity:\n  tls_enabled: true\n",
	"    - {host: 10.0.0.1, hostname: s1}\n", "    - {host: 10.0.0.1, hostname: s1}\n"+
		"    - {host: 10.0.0.2, hostname: s2, cluster_address: 10.9.0.2, client_settings: {node_pool: infra}}\n",
	"    - {host: 10.0.0.4, hostname: c1}\n", "    - {host: 10.0.0.4, hostname: c1}\n"+
		"    - {host: 10.0.0.5, hostname: c2, cluster_address: 10.9.0.5}\n",
).Replace(clusterPlan)

// addressLineRe finds the lines with an address of cardPrefixPlan.
var addressLineRe = regexp.MustCompile(`\b10\.[089]\.0\.\d+\b|\{\{`)

// newCardNodes are the nodes of a plan before the first apply. The card wg0 of 10.0.0.N has the
// address 10.8.0.N. The peers of Raft are all servers.
func newCardNodes(t *testing.T, text string) (*readCluster, *clusterAPI) {
	t.Helper()
	c, f := newClusterRead(t, text)
	var peers []string
	for i := range c.plan.Inventory.Masters {
		peers = append(peers, fmt.Sprintf("%q", c.plan.Inventory.Masters[i].Hostname+":4647"))
	}
	for host, h := range c.hosts {
		readsAs(h, "wg0", "10.8.0"+host[strings.LastIndex(host, "."):])
		answerFirst(h, func(cmd string) (string, error, bool) {
			if strings.Contains(cmd, "/v1/operator/raft/configuration") {
				return allVote(c.plan), nil, true
			}
			return answer200 + "[" + strings.Join(peers, ",") + "]", nil, strings.Contains(cmd, "/v1/status/peers")
		})
	}
	return c, f
}

// Which address the nodes get in their files and commands from a plan with
// network.interface_prefix. testdata has every line with an address, which -update writes.
func TestApply_AddressesOfPrefix(t *testing.T) {
	c, f := newCardNodes(t, cardPrefixPlan)
	f.applies = true
	c.applyKeep(t)
	var got strings.Builder
	line := func(host, from, text string) {
		if addressLineRe.MatchString(text) {
			fmt.Fprintf(&got, "%s %s: %s\n", host, from, strings.TrimSpace(text))
		}
	}
	for _, host := range slices.Sorted(maps.Keys(c.hosts)) {
		h := c.hosts[host]
		for _, p := range slices.Sorted(maps.Keys(h.files)) {
			if p == "/etc/norca.d/tls/server.pem" {
				cert, err := parseCertificatePEM(h.files[p])
				if err != nil {
					t.Fatal(err)
				}
				fmt.Fprintf(&got, "%s %s: %v\n", host, p, cert.IPAddresses)
				continue
			}
			for text := range strings.Lines(string(h.files[p])) {
				line(host, p, text)
			}
		}
		for _, cmd := range h.cmds {
			first, _, _ := strings.Cut(cmd, "\n")
			for text := range strings.Lines(cmd) {
				line(host, "$ "+first, text)
			}
		}
	}
	file := filepath.Join("testdata", "addresses_of_prefix.golden")
	if *update {
		if err := os.WriteFile(file, []byte(got.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != string(want) {
		t.Errorf("the nodes get\n%s\nwant\n%s", got.String(), want)
	}
}
