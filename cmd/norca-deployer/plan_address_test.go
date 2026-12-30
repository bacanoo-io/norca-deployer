// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/engine"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// onCard gives a node the network card wg0 with an address, "" for no address.
func (h *fakeNode) onCard(addr string) {
	h.set(func(cmd string) (string, uint32, bool) {
		if cmd != "ip -4 -o addr show" {
			return "", 0, false
		}
		out := "1: lo    inet 127.0.0.1/8 scope host lo\n"
		if addr != "" {
			out += "2: wg0    inet " + addr + "/24 scope global wg0\n"
		}
		return out, 0, true
	})
}

// cardCluster is a cluster of a server and clients after an apply, with their addresses on wg0.
func cardCluster(t *testing.T, clients int) *fakeCluster {
	t.Helper()
	extra := map[string]string{"s1": "      cluster_interface: wg0\n"}
	for i := range clients {
		extra[fmt.Sprintf("c%d", i+1)] = extra["s1"]
	}
	c := newFakeCluster(t, readHead, clients, extra)
	c.nodes["s1"].onCard("10.8.0.1")
	for i := range clients {
		c.nodes[fmt.Sprintf("c%d", i+1)].onCard(fmt.Sprintf("10.8.0.1%d", i+1))
	}
	c.apply()
	return c
}

func TestPlan_Addresses(t *testing.T) {
	c := cardCluster(t, 2)
	code, stdout, stderr := c.readPlan("--detailed-exitcode")
	const same = "\nAddresses in the cluster:\n  s1   10.8.0.1 (wg0)\n  c1   10.8.0.11 (wg0)\n  c2   10.8.0.12 (wg0)\n\nNodes (3):\n"
	if code != exitOK || stderr != "" || !strings.Contains(stdout, same) || strings.Contains(stdout, "read at apply") {
		t.Errorf("after an apply: exit code %d, stderr %q, want %q in\n%s", code, stderr, same, stdout)
	}

	c.nodes["s1"].onCard("10.8.0.2")
	c.nodes["c1"].onCard("10.8.0.13")
	code, stdout, stderr = c.readPlan("--detailed-exitcode")
	const moved = "\nAddresses in the cluster:\n  s1   10.8.0.2 (wg0), and 10.8.0.1 before: the server lists of all nodes change\n" +
		"  c1   10.8.0.13 (wg0), and 10.8.0.11 before\n  c2   10.8.0.12 (wg0)\n"
	if code != exitChanges || !strings.Contains(stdout, moved) || !strings.Contains(stderr, "[WARN] the server s1 had the address 10.8.0.1 before") {
		t.Errorf("other addresses: exit code %d, stderr %q, no %q in\n%s", code, stderr, moved, stdout)
	}
	_, stdout, _ = c.readPlan("-o", "json")
	var got []nodeStatus
	for _, n := range readDocument(t, stdout).Nodes {
		got = append(got, nodeStatus{Key: n.Key, Address: n.Address, AddressFrom: n.AddressFrom, AddressBefore: n.AddressBefore})
	}
	if want := []nodeStatus{{Key: "s1", Address: "10.8.0.2", AddressFrom: "wg0", AddressBefore: "10.8.0.1"},
		{Key: "c1", Address: "10.8.0.13", AddressFrom: "wg0", AddressBefore: "10.8.0.11"}, {Key: "c2", Address: "10.8.0.12", AddressFrom: "wg0"}}; !slices.Equal(got, want) {
		t.Errorf("the document has %+v, want %+v", got, want)
	}
	for _, key := range []string{`"address": "10.8.0.2"`, `"address_from": "wg0"`, `"address_before": "10.8.0.1"`} {
		if !strings.Contains(stdout, key) {
			t.Errorf("no %s in\n%s", key, stdout)
		}
	}

	c.nodes["c1"].onCard("")
	code, stdout, _ = c.readPlan("--detailed-exitcode")
	if code != exitBlocked || !strings.Contains(stdout, "  c1   not known (wg0, but it has no address there)\n") ||
		!strings.Contains(stdout, "\nAn apply stops:\n  ! the addresses of these nodes in the cluster cannot be used (nothing was changed):\n     - c1: it has no network card wg0") {
		t.Errorf("a card that is not there: exit code %d\n%s", code, stdout)
	}
}

// With a range, plan shows the card that has the address.
func TestPlan_AddressByNetwork(t *testing.T) {
	const key = "      cluster_network: 10.8.0.0/16\n"
	c := newFakeCluster(t, readHead, 1, map[string]string{"s1": key, "c1": key})
	c.nodes["s1"].onCard("10.8.0.1")
	c.nodes["c1"].onCard("10.8.0.11")
	c.apply()
	code, stdout, stderr := c.readPlan("--detailed-exitcode")
	if want := "\nAddresses in the cluster:\n  s1   10.8.0.1 (wg0)\n  c1   10.8.0.11 (wg0)\n\n"; code != exitOK || !strings.Contains(stdout, want) {
		t.Errorf("exit code %d, stderr %q, want %q in\n%s", code, stderr, want, stdout)
	}
	c.nodes["c1"].onCard("10.9.0.11")
	code, stdout, _ = c.readPlan("--detailed-exitcode")
	if code != exitBlocked || !strings.Contains(stdout, "  c1   not known (10.8.0.0/16, but no single card has an address there)\n") ||
		!strings.Contains(stdout, "     - c1: it has no address in 10.8.0.0/16. It has wg0 (10.9.0.11)") {
		t.Errorf("no address in the range: exit code %d\n%s", code, stdout)
	}
}

// A region can have ten thousand clients. The addresses that changed are always there.
func TestPlanText_ManyAddresses(t *testing.T) {
	r := &planReading{}
	for i := range 30 {
		n := engine.NodePlan{Key: fmt.Sprintf("c%d", i), Role: config.RoleClient, Address: fmt.Sprintf("10.8.0.%d", i), AddressFrom: "wg0"}
		if i == 25 {
			n.AddressBefore = "10.8.1.25"
		}
		r.Nodes = append(r.Nodes, n)
	}
	text := func(full bool) string {
		var b strings.Builder
		planText{w: &b, full: full}.write(r)
		section, _, _ := strings.Cut(b.String(), "\n\nNodes (")
		return section
	}
	got := text(false)
	if n := strings.Count(got, " (wg0)"); n != manyLines || !strings.Contains(got, "\n  c25   10.8.0.25 (wg0), and 10.8.1.25 before\n") ||
		!strings.HasSuffix(got, "\n  ... and 10 more (--full shows them)") {
		t.Errorf("%d addresses in\n%s", n, got)
	}
	if got := text(true); strings.Count(got, " (wg0)") != 30 || strings.Contains(got, "--full") {
		t.Errorf("--full:\n%s", got)
	}
}

const cardsPlan = `
metadata: {name: prod, region: eu}
network: {interface_suffix: vpn}
inventory:
  masters:
    - {host: 10.0.0.1, hostname: s1, cluster_interface: wg0}
    - {host: 10.0.0.2, hostname: s2, cluster_address: 10.8.0.2}
    - {host: 10.0.0.3, hostname: s3, cluster_network: 10.8.0.0/16}
  clients:
    - {host: 10.0.0.4, hostname: c1, client_settings: {node_pool: gpu}}
`

// What connects to nothing cannot know an address on a card, and says so.
func TestOffline_Addresses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.yaml")
	if err := os.WriteFile(path, []byte(cardsPlan), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := execute(t, "plan", "--offline", "-c", path)
	for _, want := range []string{"\n  - s1 (10.0.0.1, linux, mode: ssh), address: wg0, read at apply\n", "\n  - s2 (10.0.0.2, linux, mode: ssh)\n",
		"\n  - s3 (10.0.0.3, linux, mode: ssh), address: 10.8.0.0/16, read at apply\n",
		"\n  - c1 (10.0.0.4, linux, mode: ssh), address: *vpn, read at apply [dc=dc1 pool=gpu]\n"} {
		if code != exitOK || !strings.Contains(stdout, want) {
			t.Errorf("exit code %d, stderr %q, no %q in\n%s", code, stderr, want, stdout)
		}
	}

	type node struct {
		Key         string  `json:"key"`
		Address     *string `json:"address"`
		AddressFrom string  `json:"address_from"`
	}
	var res struct {
		Nodes     []node `json:"nodes"`
		Addresses []node `json:"addresses"`
	}
	read := func(args ...string) {
		t.Helper()
		res.Nodes, res.Addresses = nil, nil
		if _, stdout, _ = execute(t, append(args, "-c", path, "-o", "json")...); json.Unmarshal([]byte(stdout), &res) != nil {
			t.Errorf("no JSON:\n%s", stdout)
		}
	}
	s1, s3, c1 := node{"s1", nil, "wg0, read at apply"}, node{"s3", nil, "10.8.0.0/16, read at apply"}, node{"c1", nil, "*vpn, read at apply"}
	if read("plan", "--offline"); !slices.Equal(res.Nodes, []node{s1, {Key: "s2"}, s3, c1}) {
		t.Errorf("plan --offline: %+v", res.Nodes)
	}
	if read("validate"); !slices.Equal(res.Addresses, []node{s1, s3, c1}) {
		t.Errorf("validate: %+v", res.Addresses)
	}
}

// The sample of init names one card, once.
func TestInit_Card(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.yaml")
	if code, _, stderr := execute(t, "init", "-c", path); code != exitOK {
		t.Fatalf("exit code %d, %s", code, stderr)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if text := string(data); strings.Count(text, "wg") != 1 || !strings.Contains(text, "cluster_interface: wg0\n") {
		t.Errorf("the sample:\n%s", text)
	}
	if code, _, stderr := execute(t, "validate", "-c", path); code != exitOK || stderr != "" {
		t.Errorf("exit code %d, %s", code, stderr)
	}
}

// plan names the range for all nodes in place of the names of the cards.
func TestPlanOffline_ClusterNetwork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.yaml")
	const plan = "metadata: {name: prod, region: eu}\nrelease: {version: v0.2.0}\nnetwork: {cluster_network: 10.8.0.0/16}\ninventory:\n  masters:\n    - {host: 10.0.0.1, hostname: s1}\n"
	if err := os.WriteFile(path, []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := execute(t, "plan", "--offline", "-c", path)
	if code != exitOK || !strings.Contains(stdout, "\nCluster Network: 10.8.0.0/16\n") || strings.Contains(stdout, "Interface Match") ||
		!strings.Contains(stdout, "address: 10.8.0.0/16, read at apply") {
		t.Errorf("exit code %d, stderr %q\n%s", code, stderr, stdout)
	}
}
