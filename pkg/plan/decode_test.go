// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"strings"
	"testing"
)

// decodeTarget is a document of another format that holds a type of the
// plan with an UnmarshalYAML of its own, as the startup configuration of a
// workbook holds a GitOps binding.
type decodeTarget struct {
	Name    string          `yaml:"name"`
	Binding *GitOpsBinding  `yaml:"binding"`
	Notes   []decodeSubItem `yaml:"notes"`
}

type decodeSubItem struct {
	Text string `yaml:"text"`
}

// An unknown key is an error at every depth, also below a type whose
// UnmarshalYAML decodes with a decoder of its own (KnownFields of the outer
// decoder does not reach there).
func TestDecodeIntoRefusesUnknownKeys(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		key  string
	}{
		{"top level", "nme: x\n", "nme"},
		{"list item", "notes:\n  - txt: a\n", "txt"},
		{"below a binding", "binding:\n  name: a\n  forgejo:\n    url: u\n    tag: v1\n", "tag"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var target decodeTarget
			err := DecodeInto([]byte(tt.doc), FormatYAML, &target)
			if err == nil || !strings.Contains(err.Error(), `unknown key "`+tt.key+`"`) {
				t.Fatalf("got %v, want unknown key %q", err, tt.key)
			}
		})
	}

	var target decodeTarget
	if err := DecodeInto([]byte("name: x\nbinding:\n  name: a\n  forgejo: {url: u}\nnotes: [{text: t}]\n"), FormatYAML, &target); err != nil {
		t.Fatal(err)
	}
	if target.Binding.Forgejo.URL != "u" || target.Notes[0].Text != "t" {
		t.Fatalf("decoded %+v", target)
	}
	if err := DecodeInto(nil, FormatYAML, &target); err != nil {
		t.Fatalf("an empty document: %v", err)
	}
}

// labelledTarget has labelled blocks, as the startup configuration of a
// workbook has region "eu-1" { ... }.
type labelledTarget struct {
	Regions []labelledRegion `yaml:"region"`
}

type labelledRegion struct {
	Name      string            `yaml:"name"`
	Address   string            `yaml:"address"`
	Placement *decodeSubItem    `yaml:"placement"`
	Values    map[string]string `yaml:"values"`
}

func (labelledRegion) LabelledBlock() {}

// The label of a LabelledBlock may be the name of one of its keys.
func TestDecodeIntoLabelsThatAreKeyNames(t *testing.T) {
	for _, label := range []string{"eu-1", "name", "address", "placement", "values"} {
		t.Run(label, func(t *testing.T) {
			var target labelledTarget
			doc := "region \"" + label + "\" {\n  address = \"https://n.example:4646\"\n  placement {\n    text = \"t\"\n  }\n}\n"
			if err := DecodeInto([]byte(doc), FormatHCL, &target); err != nil {
				t.Fatal(err)
			}
			if len(target.Regions) != 1 || target.Regions[0].Name != label || target.Regions[0].Address == "" || target.Regions[0].Placement.Text != "t" {
				t.Fatalf("got %+v", target.Regions)
			}
		})
	}

	// Unlabelled, with a block whose keys are not keys of a region.
	var target labelledTarget
	if err := DecodeInto([]byte("region {\n  name = \"eu\"\n  placement {\n    text = \"t\"\n  }\n}\n"), FormatHCL, &target); err != nil {
		t.Fatal(err)
	}
	if len(target.Regions) != 1 || target.Regions[0].Name != "eu" {
		t.Fatalf("got %+v", target.Regions)
	}
}

// Unquoted, !enc:..., !generate:... and the other value forms are YAML
// tags, whose value YAML reads as empty: such a value is refused with the
// path of its key, and the quoted value is taken.
func TestUnquotedTaggedValuesAreRefused(t *testing.T) {
	head := "inventory:\n  masters:\n    - host: 10.0.0.1\n"
	tests := []struct {
		name, plan, at string
	}{
		{"gossip key", head + "security:\n  gossip_encryption_key: !enc:v1:aes-gcm:AAAA\n", "security.gossip_encryption_key (line 5)"},
		{"ssh password", "inventory:\n  masters:\n    - host: 10.0.0.1\n      connection:\n        ssh_user: deploy\n        ssh_password: !enc:v1:aes-gcm:BBBB\n",
			"inventory.masters[0].connection.ssh_password (line 6)"},
		{"generated secret", head + "secrets:\n  bootstrap:\n    - path: a/b\n      items:\n        password: !generate:pw\n",
			"secrets.bootstrap[0].items.password (line 8)"},
		{"free-form value", head + "gitops:\n  enabled: false\n  bindings:\n    - name: a\n      values:\n        seed: !nkey-seed:app\n",
			"gitops.bindings[0].values.seed (line 9)"},
		{"file value", head + "gitops:\n  enabled: false\n  notifications:\n    - name: n\n      url: !file:hook.txt\n",
			"gitops.notifications[0].url (line 8)"},
		{"in a list", head + "gitops:\n  enabled: false\n  bindings:\n    - name: a\n      verify:\n        public_keys:\n          - !file:key.asc\n",
			"gitops.bindings[0].verify.public_keys[0] (line 10)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.plan), FormatYAML, "")
			if err == nil || !strings.Contains(err.Error(), tt.at) || !strings.Contains(err.Error(), "quote the value") {
				t.Fatalf("got %v, want an error at %s", err, tt.at)
			}
		})
	}

	p, err := Parse([]byte(head+"security:\n  gossip_encryption_key: \"!enc:v1:aes-gcm:AAAA\"\n"), FormatYAML, "")
	if err != nil {
		t.Fatal(err)
	}
	if p.Security.GossipEncryptionKey != "!enc:v1:aes-gcm:AAAA" {
		t.Fatalf("quoted value read as %q", p.Security.GossipEncryptionKey)
	}

	// The standard tags of YAML stay.
	if _, err := Parse([]byte(head+"metadata:\n  name: !!str 123\n"), FormatYAML, ""); err != nil {
		t.Fatal(err)
	}

	var target decodeTarget
	if err := DecodeInto([]byte("name: !enc:v1:aes-gcm:AAAA\n"), FormatYAML, &target); err == nil || !strings.Contains(err.Error(), "quote the value") {
		t.Fatalf("DecodeInto: %v", err)
	}
}

// A JSON plan takes the escapes of JSON: "\/" is "/", which the YAML
// decoder it goes through does not know (doc/errors.md 3.9). An escaped
// backslash before a slash stays a backslash.
func TestParseJSONEscapes(t *testing.T) {
	src := `{"metadata": {"name": "a\/b", "region": "global"}, "inventory": {"masters": [{"host": "10.0.0.1", "hostname": "s\\/1"}]}}`
	for _, load := range []func() (string, string, error){
		func() (string, string, error) {
			p, err := Parse([]byte(src), FormatJSON, "")
			if err != nil {
				return "", "", err
			}
			return p.Metadata.Name, p.Inventory.Masters[0].Hostname, nil
		},
		func() (string, string, error) {
			var p DeploymentPlan
			err := DecodeInto([]byte(src), FormatJSON, &p)
			if err != nil || len(p.Inventory.Masters) == 0 {
				return "", "", err
			}
			return p.Metadata.Name, p.Inventory.Masters[0].Hostname, nil
		},
	} {
		name, host, err := load()
		if err != nil || name != "a/b" || host != `s\/1` {
			t.Fatalf("name %q, hostname %q, %v", name, host, err)
		}
	}
}

// credentials_file was taken and used nowhere: a plan that sets it is
// refused, not left to think its credentials are read (doc/errors.md 3.9).
func TestCredentialsFileIsNoKey(t *testing.T) {
	src := "inventory:\n  masters:\n    - host: 10.0.0.1\ncredentials_file: ./secrets/credentials.enc.yaml\n"
	if _, err := Parse([]byte(src), FormatYAML, ""); err == nil || !strings.Contains(err.Error(), "credentials_file") {
		t.Fatalf("err = %v", err)
	}
}
