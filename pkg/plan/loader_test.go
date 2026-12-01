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
