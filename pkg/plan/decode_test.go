// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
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

// The libraries panic at some texts when they read the values, HCL with the text
// in the message. Such a text is found before, with its place, and is not shown.
func TestLoadFromFile_TextsThatPanic(t *testing.T) {
	const (
		master = "inventory:\n  masters: [{host: 10.0.0.1}]\n"
		key    = "a key is a list or a block"
		escape = "the text has an escape that HCL does not know"
		number = "the number is out of range"
	)
	check := func(t *testing.T, err error, wants ...string) {
		t.Helper()
		if err == nil {
			t.Fatal("no error")
		}
		for _, want := range wants {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the error %q does not have %q", err, want)
			}
		}
		if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "99999") {
			t.Errorf("the error shows the text: %v", err)
		}
	}

	for _, tt := range []struct {
		name, file, src string
		wants           []string
	}{
		{"list as a key beside a merge", "p.yaml", master + "<<: {}\n[]: hunter2\n", []string{"plan (line 4): " + key}},
		{"mapping as a key beside a merge", "p.yaml", master + "network: {<<: {}, {a: hunter2}: 1}\n", []string{"network (line 3): " + key}},
		{"alias of a list as a key", "p.yaml", master + "network: {<<: {}, ports: &a [hunter2], *a : 1}\n", []string{"network (line 3): " + key}},
		{"list as a key in json", "p.json", `{"inventory": {"masters": [{"host": "10.0.0.1"}]}, <<: {}, []: "hunter2"}`, []string{"plan (line 1): " + key}},
		{"escape in a value", "p.hcl", planHeadHCL + "metadata {\n  name = \"hunter2\\400\"\n}\n", []string{"At 13:10: " + escape}},
		{"escape in a list", "p.hcl", planHeadHCL + "network {\n  a = [1, \"hunter2\\400\"]\n}\n", []string{"At 13:11: " + escape}},
		{"escape in a key", "p.hcl", planHeadHCL + "metadata {\n  \"hunter2\\400\" = 1\n}\n", []string{"At 13:3: " + escape}},
		{"escape in a label", "p.hcl", planHeadHCL + "metadata \"hunter2\\400\" {\n}\n", []string{"At 12:10: " + escape}},
		{"escape in a file of json", "p.hcl", `{"metadata": {"name": "hunter2\ud800"}, "a": "\u12"}`, []string{"invalid HCL syntax: "}},
		{"number", "p.hcl", planHeadHCL + "network {\n  a = 99999999999999999999\n}\n", []string{"At 13:7: " + number}},
		{"number with a fraction", "p.hcl", planHeadHCL + "network {\n  a = 99999e9999\n}\n", []string{"At 13:7: " + number}},
		{"number in a file of json", "p.hcl", `{"network": {"a": 99999999999999999999}}`, []string{"invalid HCL syntax: " + number}},
		{"escape in the settings of a client", "p.yaml", "inventory:\n  masters: [{host: 10.0.0.1, client_settings: {extra: '\"hunter2\\400\" = 1'}}]\n",
			[]string{"10.0.0.1: extra: At 1:1: " + escape}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := LoadFromFile(planFile(t, tt.file, tt.src))
			check(t, err, tt.wants...)
		})
	}

	for name, src := range map[string]string{
		"us-east/a.yaml": "masters: [{host: 10.0.0.1, client_settings: {meta: {<<: {}, []: hunter2}}}]\n",
		"us-east/a.hcl":  "masters {\n  host = \"hunter2\\400\"\n}\n",
		"defaults.hcl":   "node {\n  host = \"hunter2\\400\"\n}\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadDir(t, map[string]string{"inventory/us-east/m.yaml": "masters: [{host: 10.0.0.9}]\n", "inventory/" + name: src})
			want := "At 2:10: " + escape
			if name == "us-east/a.yaml" {
				want = "masters[0].client_settings.meta (line 1): " + key
			}
			check(t, err, "inventory/"+name+": ", want)
		})
	}

	check(t, DecodeInto([]byte("name = \"hunter2\\400\"\n"), FormatHCL, &decodeTarget{}), "At 1:8: "+escape)
	check(t, DecodeInto([]byte("binding: {values: {<<: {}, []: hunter2}}\n"), FormatYAML, &decodeTarget{}), "binding.values (line 1): "+key)
}

// faultyKey has a fault of our own code in its UnmarshalYAML.
type faultyKey struct{ next *faultyKey }

func (k *faultyKey) UnmarshalYAML(*yaml.Node) error {
	k.next.next = k

	return nil
}

// A panic of a library that reads a file is an error, which shows nothing of the
// file. A panic of our own code stays one, with the stack that names its place.
func TestGuarded(t *testing.T) {
	var none map[string]int

	for name, tt := range map[string]struct {
		call func() error
		want string
	}{
		"no error":           {func() error { return nil }, ""},
		"error":              {func() error { return errors.New("a") }, "a"},
		"text":               {func() error { panic("hunter2") }, "the parser fails and does not say where"},
		"error of a library": {func() error { panic(errors.New("hunter2")) }, "the parser fails and does not say where"},
		"runtime":            {func() error { none["hunter2"]++; return nil }, "the parser fails and does not say where: assignment to entry in nil map"},
	} {
		got := ""
		if err := guarded(tt.call); err != nil {
			got = err.Error()
		}
		if got != tt.want {
			t.Errorf("%s: the error is %q, want %q", name, got, tt.want)
		}
	}

	var target struct {
		Key faultyKey `yaml:"key"`
	}
	defer func() {
		if recover() == nil {
			t.Error("a fault of our own code is hidden")
		}
	}()
	err := DecodeInto([]byte("key: 1\n"), FormatYAML, &target)
	t.Errorf("a fault of our own code is an error of the file: %v", err)
}

// credentials_file was taken and used nowhere: a plan that sets it is
// refused, not left to think its credentials are read (doc/errors.md 3.9).
func TestCredentialsFileIsNoKey(t *testing.T) {
	src := "inventory:\n  masters:\n    - host: 10.0.0.1\ncredentials_file: ./secrets/credentials.enc.yaml\n"
	if _, err := Parse([]byte(src), FormatYAML, ""); err == nil || !strings.Contains(err.Error(), "credentials_file") {
		t.Fatalf("err = %v", err)
	}
}
