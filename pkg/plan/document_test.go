// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// documentNodes is a document of the tests: a list of nodes, as a file of an
// inventory has it.
type documentNodes struct {
	Clients []NodeConfig `yaml:"clients"`
}

func readTestDocument(t *testing.T, format Format, data string) *yaml.Node {
	t.Helper()
	doc, err := readDocument([]byte(data), format, "nodes."+string(format), reflect.TypeFor[documentNodes](), nil)
	if err != nil {
		t.Fatalf("%s: %v", format, err)
	}
	return doc
}

func decodeTestDocument(t *testing.T, doc *yaml.Node) documentNodes {
	t.Helper()
	var res documentNodes
	if err := doc.Decode(&res); err != nil {
		t.Fatal(err)
	}
	return res
}

func TestReadDocument_SameKeysInEveryFormat(t *testing.T) {
	docs := map[Format]string{
		FormatHCL: `
clients {
  host = "10.0.0.2"
  connection {
    ssh_user = "deploy"
    ssh_port = 2222
    become   = true
  }
  client_settings {
    drivers = ["docker", "exec"]
    meta {
      rack = "r1"
      size = "10"
    }
    extra {
      max_kill_timeout = "60s"
    }
  }
}
`,
		FormatYAML: `
clients:
  - host: 10.0.0.2
    connection: {ssh_user: deploy, ssh_port: 2222, become: true}
    client_settings:
      drivers: [docker, exec]
      meta: {rack: r1, size: "10"}
      extra: |
        max_kill_timeout = "60s"
`,
		FormatJSON: `{"clients": [{"host": "10.0.0.2",
  "connection": {"ssh_user": "deploy", "ssh_port": 2222, "become": true},
  "client_settings": {"drivers": ["docker", "exec"], "meta": {"rack": "r1", "size": "10"},
    "extra": "max_kill_timeout = \"60s\"\n"}}]}`,
	}
	want := documentNodes{Clients: []NodeConfig{{
		Host:       "10.0.0.2",
		Connection: ConnectionConfig{SSHUser: "deploy", SSHPort: 2222, Become: true},
		ClientSettings: &ClientSettings{
			Drivers: []string{"docker", "exec"}, Meta: map[string]string{"rack": "r1", "size": "10"},
			Extra: "max_kill_timeout = \"60s\"\n",
		},
	}}}
	for format, data := range docs {
		t.Run(string(format), func(t *testing.T) {
			if got := decodeTestDocument(t, readTestDocument(t, format, data)); !reflect.DeepEqual(got, want) {
				t.Errorf("got  %+v\nwant %+v", got, want)
			}
		})
	}
}

func TestReadDocument_UnknownKey(t *testing.T) {
	tests := []struct {
		name   string
		format Format
		data   string
		want   []string
	}{
		{"hcl", FormatHCL, "clients {\n  connection {\n    ssh_usr = \"x\"\n  }\n}\n", []string{"f.x: clients[0].connection: ", `"ssh_usr"`}},
		{"yaml", FormatYAML, "clients:\n  - connection:\n      ssh_usr: x\n", []string{"f.x: clients[0].connection (line 3): ", `"ssh_usr"`}},
		{"json", FormatJSON, "{\"clients\": [{\"connection\": {\n\"ssh_usr\": \"x\"}}]}", []string{"f.x: clients[0].connection (line 2): ", `"ssh_usr"`}},
		// A key of the document itself: the error does not call it a plan.
		{"hcl, top level", FormatHCL, "client {\n  host = \"a\"\n}\n", []string{`f.x: unknown key "client"`, "clients"}},
		{"yaml, top level", FormatYAML, "clients: []\nclient: []\n", []string{`f.x: line 2: unknown key "client"`, "clients"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := readDocument([]byte(tt.data), tt.format, "f.x", reflect.TypeFor[documentNodes](), nil)
			if err == nil {
				t.Fatal("no error")
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q has no %q", err, w)
				}
			}
		})
	}
}

// What a plan refuses, a document refuses too, with the name of the file.
func TestReadDocument_Refuses(t *testing.T) {
	tests := []struct {
		name   string
		format Format
		data   string
		want   string
	}{
		{"hcl syntax", FormatHCL, "clients {\n", "f.x: "},
		{"repeated attribute", FormatHCL, "clients {\n  host = \"a\"\n  host = \"b\"\n}\n", "f.x: invalid HCL syntax: clients.host: given 2 times (lines 2 and 3)"},
		{"empty block of text", FormatHCL, "clients {\n  client_settings {\n    extra {\n    }\n  }\n}\n", "f.x:3: clients[0].client_settings.extra: the block is empty"},
		{"number for a text", FormatHCL, "clients {\n  hostname = 5\n}\n", "f.x: clients[0].hostname: quote the value"},
		{"repeated key", FormatYAML, "clients:\n  - host: a\n    host: b\n", `mapping key "host" already defined`},
		{"wrong form", FormatYAML, "clients:\n  - connection:\n      ssh_port: many\n", "line 3"},
		{"value read as a tag", FormatYAML, "clients:\n  - connection:\n      ssh_password: !enc:v1:x\n", "f.x: clients[0].connection.ssh_password (line 3)"},
		{"a list", FormatYAML, "- host: a\n", "f.x: line 1: expected keys"},
		{"two documents", FormatYAML, "clients: []\n---\nclients: []\n", "f.x: line 2: a second YAML document"},
		{"unknown format", Format("toml"), "", `unknown format "toml"`},
		{"an anchor in itself", FormatYAML, "clients:\n  - &a\n    <<: *a\n    host: x\n", "f.x: "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc, err := readDocument([]byte(tt.data), tt.format, "f.x", reflect.TypeFor[documentNodes](), nil)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, %v; want %q", doc, err, tt.want)
			}
		})
	}
}

// The merge keys and aliases are gone after the reading: a merge of two
// documents sees every key where it counts.
func TestReadDocument_MergeKeys(t *testing.T) {
	doc := readTestDocument(t, FormatYAML, `
clients:
  - &first
    host: a
    connection: &conn {ssh_user: one, ssh_port: 1, become: true}
    client_settings: {meta: &meta {rack: r1, zone: z1}}
  - <<: *first
    host: b
    connection:
      ssh_user: two
      <<: *conn
      become: false
  - host: c
    connection: *conn
    client_settings:
      meta:
        <<: [{rack: r9}, *meta]
`)
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		if n.Kind == yaml.AliasNode || n.Anchor != "" || n.ShortTag() == mergeTag {
			t.Errorf("line %d: an alias, an anchor or a merge key is left", n.Line)
		}
		for _, c := range n.Content {
			walk(c)
		}
	}
	walk(doc)

	got := decodeTestDocument(t, doc).Clients
	meta := map[string]string{"rack": "r1", "zone": "z1"}
	want := []NodeConfig{
		{Host: "a", Connection: ConnectionConfig{SSHUser: "one", SSHPort: 1, Become: true}, ClientSettings: &ClientSettings{Meta: meta}},
		{Host: "b", Connection: ConnectionConfig{SSHUser: "two", SSHPort: 1}, ClientSettings: &ClientSettings{Meta: meta}},
		{Host: "c", Connection: ConnectionConfig{SSHUser: "one", SSHPort: 1, Become: true},
			ClientSettings: &ClientSettings{Meta: map[string]string{"rack": "r9", "zone": "z1"}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestReadDocument_Empty(t *testing.T) {
	tests := []struct {
		name   string
		format Format
		data   string
	}{
		{"hcl", FormatHCL, ""},
		{"hcl, only comments", FormatHCL, "# nothing yet\n// clients {}\n"},
		{"yaml", FormatYAML, ""},
		{"yaml, only comments", FormatYAML, "# nothing yet\n# clients:\n"},
		{"yaml, only the start of a document", FormatYAML, "---\n"},
		{"yaml, null", FormatYAML, "null\n"},
		{"json", FormatJSON, ""},
		{"json object", FormatJSON, "{}\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc, err := readDocument([]byte(tt.data), tt.format, "f.x", reflect.TypeFor[documentNodes](), nil)
			if err != nil || doc != nil {
				t.Fatalf("got %+v, %v; want no document and no error", doc, err)
			}
		})
	}
}

func TestMergeDocuments(t *testing.T) {
	tests := []struct {
		name, base, over, want string
	}{
		{"false over true", "a: true", "a: false", "a: false"},
		{"0 over 5", "a: 5", "a: 0", "a: 0"},
		{"empty text over a text", "a: x", `a: ""`, `a: ""`},
		{"empty list over a list", "a: [x]", "a: []", "a: []"},
		{"map joined", "meta: {a: 1, b: 2}", "meta: {b: 3, c: 4}", "meta: {a: 1, b: 3, c: 4}"},
		{"every depth", "a: {b: {c: 1, d: 2}}", "a: {b: {d: 3}}", "a: {b: {c: 1, d: 3}}"},
		{"list replaced", "a: [1, 2, 3]", "a: [4]", "a: [4]"},
		{"empty map leaves the base", "a: {b: 1}", "a: {}", "a: {b: 1}"},
		{"null leaves the base", "a: {b: 1}", "a: null", "a: {b: 1}"},
		{"null over nothing", "a: 1", "b: null", "{a: 1, b: null}"},
		{"over null", "a: null", "a: {b: 1}", "a: {b: 1}"},
		{"another form replaces", "a: {b: 1}", "a: x", "a: x"},
	}
	read := func(t *testing.T, s string) *yaml.Node {
		t.Helper()
		var doc yaml.Node
		if err := yaml.Unmarshal([]byte(s), &doc); err != nil {
			t.Fatal(err)
		}
		return resolveNode(&doc)
	}
	value := func(t *testing.T, n *yaml.Node) any {
		t.Helper()
		var v any
		if err := n.Decode(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base, over := read(t, tt.base), read(t, tt.over)
			got := mergeDocuments(base, over)
			if g, w := value(t, got), value(t, read(t, tt.want)); !reflect.DeepEqual(g, w) {
				t.Errorf("got %v, want %v", g, w)
			}

			// A change of the result reaches neither argument.
			var spoil func(n *yaml.Node)
			spoil = func(n *yaml.Node) {
				n.Value = "spoiled"
				for _, c := range n.Content {
					spoil(c)
				}
				n.Content = nil
			}
			spoil(got)
			if g, w := value(t, base), value(t, read(t, tt.base)); !reflect.DeepEqual(g, w) {
				t.Errorf("the base is %v now, was %v", g, w)
			}
			if g, w := value(t, over), value(t, read(t, tt.over)); !reflect.DeepEqual(g, w) {
				t.Errorf("the document over it is %v now, was %v", g, w)
			}
		})
	}

	t.Run("no document", func(t *testing.T) {
		if got := mergeDocuments(nil, nil); got != nil {
			t.Errorf("nothing over nothing = %+v", got)
		}
		doc := read(t, "a: 1")
		for _, got := range []*yaml.Node{mergeDocuments(nil, doc), mergeDocuments(doc, nil)} {
			if got == doc || !reflect.DeepEqual(value(t, got), value(t, doc)) {
				t.Errorf("got %+v, want a copy", got)
			}
		}
	})
}

// Of an attribute given twice the last value counts in the HCL files of a
// workbook, and lists are joined: such a file loads. The plan and the
// files of the inventory refuse it.
func TestDecodeInto_RepeatedAttribute(t *testing.T) {
	var target decodeTarget
	src := "name = \"a\"\nname = \"b\"\nbinding {\n  name = \"c\"\n  name = \"d\"\n}\n" +
		"notes = [{ text = \"x\" }]\nnotes = [{ text = \"y\" }]\n"
	if err := DecodeInto([]byte(src), FormatHCL, &target); err != nil {
		t.Fatal(err)
	}
	if target.Name != "b" || target.Binding.Name != "d" {
		t.Errorf("name %q, binding.name %q, want the last values", target.Name, target.Binding.Name)
	}
	if want := []decodeSubItem{{"x"}, {"y"}}; !slices.Equal(target.Notes, want) {
		t.Errorf("notes %v, want %v", target.Notes, want)
	}
}
