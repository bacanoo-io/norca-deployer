// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// A plan is one YAML document: the documents after the first were dropped
// without a word.
func TestParseRefusesSeveralDocuments(t *testing.T) {
	head := "inventory:\n  masters:\n    - host: 10.0.0.1\n"
	for name, data := range map[string]string{
		"a second document":           head + "---\nsecurity:\n  tls_enabled: true\n",
		"an empty second document":    head + "---\n",
		"a broken second document":    head + "---\n[\n",
		"the second plan of the file": head + "---\n" + head,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(data), FormatYAML, "")
			if err == nil || !strings.Contains(err.Error(), "one YAML document") && !strings.Contains(err.Error(), "line 5") {
				t.Fatalf("got %v", err)
			}
		})
	}

	for name, data := range map[string]string{
		"one document":                head,
		"one document with a start":   "---\n" + head,
		"one document with an end":    head + "...\n",
		"comments after the document": head + "# the end\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(data), FormatYAML, ""); err != nil {
				t.Fatal(err)
			}
		})
	}

	var target decodeTarget
	if err := DecodeInto([]byte("name: a\n---\nname: b\n"), FormatYAML, &target); err == nil || !strings.Contains(err.Error(), "one YAML document") {
		t.Fatalf("DecodeInto of two documents: %v", err)
	}
}

// A plan with a federation block is refused, in every format and whatever
// the block holds, naming the block: every region is its own cluster, and
// no plan joins the servers of another region.
func TestParseRefusesFederation(t *testing.T) {
	t.Parallel()

	const want = "federation is no longer supported: every region is its own cluster; remove the federation block"
	if errFederationBlock.Error() != want {
		t.Fatalf("the message is %q, want %q", errFederationBlock, want)
	}

	head := "inventory:\n  masters:\n    - host: 10.0.0.1\n"
	hclHead := "inventory {\n  masters {\n    host = \"10.0.0.1\"\n  }\n}\n"

	for name, tc := range map[string]struct {
		format Format
		data   string
	}{
		"yaml join":            {FormatYAML, head + "federation:\n  join: [10.1.0.5, us.example:4648]\n"},
		"yaml empty":           {FormatYAML, head + "federation: {}\n"},
		"yaml null":            {FormatYAML, head + "federation:\n"},
		"yaml unknown key":     {FormatYAML, head + "federation:\n  authoritative_region: eu\n"},
		"yaml before the rest": {FormatYAML, "federation: {join: [10.1.0.5]}\n" + head},
		"json":                 {FormatJSON, `{"inventory": {"masters": [{"host": "10.0.0.1"}]}, "federation": {"join": ["10.1.0.5"]}}`},
		"hcl join":             {FormatHCL, hclHead + "federation {\n  join = [\"10.1.0.5\"]\n}\n"},
		"hcl empty":            {FormatHCL, hclHead + "federation {}\n"},
		"hcl unknown key":      {FormatHCL, hclHead + "federation {\n  replication_token_file = \"t\"\n}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := Parse([]byte(tc.data), tc.format, "")
			if !errors.Is(err, errFederationBlock) {
				t.Fatalf("got %v, want %q", err, want)
			}
		})
	}
}

// Every client gets the default drivers when neither it nor
// client_defaults names any: the client of a server and a scaled node too,
// whose agent would otherwise fingerprint every driver.
func TestDefaultDrivers(t *testing.T) {
	defaults := []string{"docker", "exec"}
	tests := []struct {
		name           string
		plan           string
		master, scaled []string
	}{
		{"server with a client", "inventory:\n  masters:\n    - host: 10.0.0.1\n      client_settings: {}\n" +
			"node_scaling:\n  enabled: false\n", defaults, defaults},
		{"server and scaled node with their own drivers", "inventory:\n  masters:\n    - host: 10.0.0.1\n      client_settings: {drivers: [exec]}\n" +
			"node_scaling:\n  client: {drivers: [raw_exec]}\n", []string{"exec"}, []string{"raw_exec"}},
		{"client_defaults", "client_defaults: {drivers: [java]}\ninventory:\n  masters:\n    - host: 10.0.0.1\n      client_settings: {}\n" +
			"node_scaling:\n  client: {node_class: x}\n", []string{"java"}, []string{"java"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := Parse([]byte(tt.plan), FormatYAML, "")
			if err != nil {
				t.Fatal(err)
			}
			if got := p.Inventory.Masters[0].ClientSettings.Drivers; !slices.Equal(got, tt.master) {
				t.Errorf("drivers of the server = %v, want %v", got, tt.master)
			}
			// A scaled node takes node_scaling.client over client_defaults
			// (the engine's nodeScalingSettings).
			scaled := &ClientSettings{}
			if p.NodeScaling.Client != nil {
				scaled = p.NodeScaling.Client
			}
			if p.ClientDefaults != nil {
				scaled = MergeClientSettings(p.ClientDefaults, scaled)
			}
			if got := scaled.Drivers; !slices.Equal(got, tt.scaled) {
				t.Errorf("drivers of a scaled node = %v, want %v", got, tt.scaled)
			}
		})
	}

	// A server without client_settings runs no client.
	p, err := Parse([]byte("inventory:\n  masters:\n    - host: 10.0.0.1\n"), FormatYAML, "")
	if err != nil {
		t.Fatal(err)
	}
	if p.Inventory.Masters[0].ClientSettings != nil || p.NodeScaling != nil {
		t.Fatalf("a server without a client got %+v", p.Inventory.Masters[0].ClientSettings)
	}
}

// Plans of several regions in one directory keep a management token each:
// the region is in the default name of the token file. A file the plan
// names stays as it is.
func TestManagementTokenOutputIsPerRegion(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	parse := func(text string) *DeploymentPlan {
		t.Helper()
		p, err := Parse([]byte(text), FormatYAML, dir)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	plan := func(region, acl string) string {
		return "metadata:\n  name: shop\n  region: " + region + "\ninventory:\n  masters:\n    - host: 10.0.0.1\n" +
			"security:\n  acl:\n    enabled: true\n" + acl
	}

	eu := parse(plan("eu", "")).Security.ACL.ManagementTokenOutput
	us := parse(plan("us", "")).Security.ACL.ManagementTokenOutput
	if eu != StateDirName+"/management-token-eu" || us != StateDirName+"/management-token-us" {
		t.Fatalf("the token files are %q and %q", eu, us)
	}
	if got := parse(strings.Replace(plan("eu", ""), "metadata:\n  name: shop\n  region: eu\n", "", 1)).Security.ACL.ManagementTokenOutput; got != StateDirName+"/management-token-global" {
		t.Fatalf("a plan without a region keeps its token in %q", got)
	}
	if got := parse(plan("eu", "    management_token_output: tokens/root\n")).Security.ACL.ManagementTokenOutput; got != "tokens/root" {
		t.Fatalf("the named token file became %q", got)
	}
}
