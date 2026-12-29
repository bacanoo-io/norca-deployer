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

// The libraries panic at some texts, HCL with the text in the message. Such a
// file is an error that names it and shows nothing of it.
func TestLoadFromFile_ParserPanics(t *testing.T) {
	const (
		master = "inventory:\n  masters: [{host: 10.0.0.1}]\n"
		listed = "<<: {}\n[]: hunter2\n"

		key    = "the reason can be a key that is a list"
		escape = "the reason can be an escape"
	)
	check := func(t *testing.T, err error, place, reason string) {
		t.Helper()
		switch {
		case err == nil:
			t.Error("no error")
		case !strings.Contains(err.Error(), place+"the parser fails") || !strings.Contains(err.Error(), reason):
			t.Errorf("the error %q does not have the place %q and %q", err, place, reason)
		case strings.Contains(err.Error(), "hunter2"):
			t.Errorf("the error shows the text: %v", err)
		}
	}

	for _, tt := range []struct{ name, file, src, place, reason string }{
		{"list as a key beside a merge", "p.yaml", master + listed, "p.yaml: ", key},
		{"mapping as a key beside a merge", "p.yaml", master + "<<: {}\n{a: hunter2}: 1\n", "p.yaml: ", key},
		{"list as a key in json", "p.json", `{"inventory": {"masters": [{"host": "10.0.0.1"}]}, <<: {}, []: "hunter2"}`, "p.json: ", key},
		{"escape in a value", "p.hcl", planHeadHCL + "metadata {\n  name = \"hunter2\\400\"\n}\n", "p.hcl: ", escape},
		{"escape in a key", "p.hcl", planHeadHCL + "metadata {\n  \"hunter2\\400\" = 1\n}\n", "p.hcl: ", escape},
		{"escape in the settings of a client", "p.yaml", "inventory:\n  masters: [{host: 10.0.0.1, client_settings: {extra: '\"hunter2\\400\" = 1'}}]\n", "10.0.0.1: extra: ", escape},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := LoadFromFile(planFile(t, tt.file, tt.src))
			check(t, err, tt.place, tt.reason)
		})
	}

	for name, src := range map[string]string{
		"us-east/a.yaml": "masters: [{host: 10.0.0.1, client_settings: {meta: {<<: {}, []: hunter2}}}]\n",
		"us-east/a.hcl":  "masters {\n  host = \"hunter2\\400\"\n}\n",
		"defaults.hcl":   "node {\n  connection {\n    ssh_password = \"hunter2\\400\"\n  }\n}\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadDir(t, map[string]string{"inventory/us-east/m.yaml": "masters: [{host: 10.0.0.9}]\n", "inventory/" + name: src})
			reason := escape
			if name == "us-east/a.yaml" {
				reason = key
			}
			check(t, err, "inventory/"+name+": ", reason)
		})
	}

	// A plan in memory has no file, and the callers of DecodeInto name theirs.
	_, err := Parse([]byte(master+listed), FormatYAML, "")
	check(t, err, "plan: ", key)
	check(t, DecodeInto([]byte("name = \"hunter2\\400\"\n"), FormatHCL, &decodeTarget{}), "", escape)
	check(t, DecodeInto([]byte("binding: {values: {<<: {}, []: hunter2}}\n"), FormatYAML, &decodeTarget{}), "", key)
}

// credentials_file was taken and used nowhere: a plan that sets it is
// refused, not left to think its credentials are read (doc/errors.md 3.9).
func TestCredentialsFileIsNoKey(t *testing.T) {
	src := "inventory:\n  masters:\n    - host: 10.0.0.1\ncredentials_file: ./secrets/credentials.enc.yaml\n"
	if _, err := Parse([]byte(src), FormatYAML, ""); err == nil || !strings.Contains(err.Error(), "credentials_file") {
		t.Fatalf("err = %v", err)
	}
}
