// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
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

// A plan whose federation block names authoritative_region or
// replication_token_file is refused with the way to configure the regions,
// in every format, naming the key; the block with join alone is valid.
func TestPlan_AuthoritativeRegionRefused(t *testing.T) {
	t.Parallel()

	const why = "is no longer supported: every region is on its own; " +
		"configure the regions with one GitOps repository and regions/<region>.vars.hcl"
	head := "inventory:\n  masters:\n    - host: 10.0.0.1\n"
	hclHead := "inventory {\n  masters {\n    host = \"10.0.0.1\"\n  }\n}\n"

	for name, tc := range map[string]struct {
		format     Format
		data, want string
	}{
		"authoritative_region": {
			FormatYAML, head + "federation:\n  authoritative_region: eu\n  join: [10.1.0.5]\n",
			"federation.authoritative_region (line 5) " + why,
		},
		"replication_token_file": {
			FormatYAML, head + "federation:\n  join: [10.1.0.5]\n  replication_token_file: t\n",
			"federation.replication_token_file (line 6) " + why,
		},
		"authoritative_region of the own region": {
			FormatYAML, "metadata: {region: eu}\n" + head + "federation: {authoritative_region: eu}\n",
			"federation.authoritative_region (line 5) " + why,
		},
		"json": {
			FormatJSON, `{"inventory": {"masters": [{"host": "10.0.0.1"}]}, "federation": {"authoritative_region": "eu"}}`,
			"federation.authoritative_region (line 1) " + why,
		},
		"hcl": {
			FormatHCL, hclHead + "federation {\n  authoritative_region = \"eu\"\n}\n",
			"federation.authoritative_region " + why,
		},
		"hcl replication_token_file": {
			FormatHCL, hclHead + "federation {\n  join                   = [\"10.1.0.5\"]\n  replication_token_file = \"t\"\n}\n",
			"federation.replication_token_file " + why,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := Parse([]byte(tc.data), tc.format, "")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}

	for name, tc := range map[string]struct {
		format Format
		data   string
	}{
		"yaml": {FormatYAML, head + "federation:\n  join: [10.1.0.5, us.example:4648]\n"},
		"hcl":  {FormatHCL, hclHead + "federation {\n  join = [\"10.1.0.5\"]\n}\n"},
	} {
		t.Run("join alone in "+name, func(t *testing.T) {
			t.Parallel()

			p, err := Parse([]byte(tc.data), tc.format, "")
			if err != nil {
				t.Fatal(err)
			}
			if p.Federation == nil || len(p.Federation.Join) == 0 || p.Federation.Join[0] != "10.1.0.5" {
				t.Fatalf("federation %+v", p.Federation)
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
