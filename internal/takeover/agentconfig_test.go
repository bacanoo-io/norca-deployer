// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// caseFiles are the files of a case in testdata/agent, in the order in which the
// agent reads them.
func caseFiles(t *testing.T, dir string) []ConfigFile {
	t.Helper()
	args := []string{"files"}
	if list, err := os.ReadFile(filepath.Join(dir, "args")); err == nil {
		args = strings.Fields(string(list))
	}
	var res []ConfigFile
	add := func(name string) {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		res = append(res, ConfigFile{Path: name, Data: data})
	}
	for _, a := range args {
		entries, err := os.ReadDir(filepath.Join(dir, a))
		if err != nil {
			add(a)
			continue
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		// The directory gives them in no order that the agent knows.
		slices.Reverse(names)
		for _, n := range configNames(names) {
			add(a + "/" + n)
		}
	}
	return res
}

// TestParseAgentConfig_AsTheAgent compares the tree with what the agent itself
// has after it read the same files. testdata/gen/main.go asked it.
func TestParseAgentConfig_AsTheAgent(t *testing.T) {
	dirs, err := filepath.Glob(filepath.Join("testdata", "agent", "*"))
	if err != nil || len(dirs) < 7 {
		t.Fatalf("%d cases: %v", len(dirs), err)
	}
	for _, dir := range dirs {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(dir, "want.json"))
			if err != nil {
				t.Fatal(err)
			}
			var want map[string]any
			if err := json.Unmarshal(data, &want); err != nil {
				t.Fatal(err)
			}
			tree, err := ParseAgentConfig(caseFiles(t, dir))
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range differences("", want, plain(t, tree)) {
				t.Error(d)
			}
		})
	}
}

// plain is a tree as the values of Go. The blocks with a label become a list for
// each label, as in want.json.
func plain(t *testing.T, n *yaml.Node) any {
	t.Helper()
	switch n.Kind {
	case yaml.MappingNode:
		res := map[string]any{}
		for i := 0; i < len(n.Content); i += 2 {
			key, v := n.Content[i].Value, plain(t, n.Content[i+1])
			if old, ok := res[key]; ok {
				list, isList := old.([]any)
				if !isList {
					list = []any{old}
				}
				res[key] = append(list, v)
				continue
			}
			res[key] = v
		}
		return res
	case yaml.SequenceNode:
		var res []any
		for _, c := range n.Content {
			res = append(res, plain(t, c))
		}
		return res
	}
	var v any
	if err := n.Decode(&v); err != nil {
		t.Fatalf("line %d: %v", n.Line, err)
	}
	return v
}

// differences compares two trees. A zero that the agent does not say is the same
// as no value.
func differences(at string, want, got any) []string {
	if list, ok := want.([]any); ok && len(list) == 1 {
		if _, ok := list[0].(map[string]any); ok {
			want = list[0]
		} else if list[0] == nil {
			want = nil
		}
	}
	w, wantMap := want.(map[string]any)
	g, gotMap := got.(map[string]any)
	switch {
	case wantMap && (gotMap || got == nil), gotMap && want == nil:
		var res []string
		for k, v := range w {
			res = append(res, differences(at+"."+k, v, g[k])...)
		}
		for k, v := range g {
			if _, ok := w[k]; !ok {
				res = append(res, differences(at+"."+k, nil, v)...)
			}
		}
		return res
	}
	wl, wantList := want.([]any)
	gl, gotList := got.([]any)
	if wantList && gotList && len(wl) == len(gl) {
		var res []string
		for i := range wl {
			res = append(res, differences(fmt.Sprintf("%s[%d]", at, i), wl[i], gl[i])...)
		}
		return res
	}
	if want == nil && (got == false || got == "" || got == 0 || got == 0.0 || got == nil || gotList && len(gl) == 0) {
		return nil
	}
	ws, gs := fmt.Sprint(want), fmt.Sprint(got)
	if d, err := time.ParseDuration(gs); err == nil {
		if wd, err := time.ParseDuration(ws); err == nil && d == wd {
			return nil
		}
	}
	if ws == gs && !(wantList != gotList) {
		return nil
	}
	return []string{fmt.Sprintf("%s: the agent has %v, the tree has %v", strings.TrimPrefix(at, "."), want, got)}
}

func at(t *testing.T, n *yaml.Node, path ...string) *yaml.Node {
	t.Helper()
	for _, p := range path {
		if n = child(n, p); n == nil {
			t.Fatalf("no %s in the tree", strings.Join(path, "."))
		}
	}
	return n
}

func TestParseAgentConfig_PlaceOfAValue(t *testing.T) {
	tree, err := ParseAgentConfig([]ConfigFile{
		{Path: "/etc/norca/a.hcl", Data: []byte("region = \"eu\"\r\nclient {\r\n  meta { rack = \"r1\" }\r\n  servers = [\r\n    \"one\"\r\n  ]\r\n}\r\n")},
		{Path: "/etc/norca/b.json", Data: []byte("{\n\t\"client\": {\n\t\t\"meta\": {\"zone\": \"z\"},\n\t\t\"servers\": [\"two\"]\n\t}\n}\n")},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		node *yaml.Node
		file string
		line int
	}{
		{at(t, tree, "region"), "/etc/norca/a.hcl", 1},
		{at(t, tree, "client", "meta", "rack"), "/etc/norca/a.hcl", 3},
		{at(t, tree, "client", "meta", "zone"), "/etc/norca/b.json", 3},
		{at(t, tree, "client", "servers").Content[0], "/etc/norca/a.hcl", 5},
		{at(t, tree, "client", "servers").Content[1], "/etc/norca/b.json", 4},
	} {
		if file, line := placeOf(tt.node); file != tt.file || line != tt.line {
			t.Errorf("%s is at %s:%d, want %s:%d", tt.node.Value, file, line, tt.file, tt.line)
		}
	}
}

// A key that this program does not know stays in the tree, so that it can be
// reported: the agent can be newer.
func TestParseAgentConfig_UnknownKey(t *testing.T) {
	tree, err := ParseAgentConfig([]ConfigFile{{Path: "a.hcl", Data: []byte(`
server {
  enabled = true
  brand_new { depth = 3 }
}
top_secret = ["x"]
`)}})
	if err != nil {
		t.Fatal(err)
	}
	if v := at(t, tree, "server", "brand_new", "depth").Value; v != "3" {
		t.Errorf("depth is %q", v)
	}
	if v := at(t, tree, "top_secret").Content; len(v) != 1 || v[0].Value != "x" {
		t.Errorf("top_secret is %v", v)
	}
}

func TestParseAgentConfig_Refused(t *testing.T) {
	for name, tt := range map[string]struct{ file, text, want string }{
		"no HCL":                   {"a.hcl", "region = \n = \"hunter2\"", "a.hcl"},
		"no JSON":                  {"a.json", "{\n\"region\": \"hunter2\",,\n}", "a.json:2"},
		"text for a number":        {"a.hcl", "\nserver {\n  bootstrap_expect = \"hunter2\"\n}", "a.hcl:3: server.bootstrap_expect is no whole number"},
		"text for true":            {"a.hcl", "server { enabled = \"hunter2\" }", "a.hcl:1: server.enabled is neither true nor false"},
		"text for a block":         {"a.hcl", "server = \"hunter2\"", "a.hcl:1: server is no block"},
		"block for a text":         {"a.hcl", "region { a = \"hunter2\" }", "a.hcl:1: region is no text"},
		"text for a list":          {"a.hcl", "client { servers = \"hunter2\" }", "a.hcl:1: client.servers is no list"},
		"a block twice":            {"a.hcl", "server { enabled = true }\nserver { encrypt = \"hunter2\" }", "a.hcl:2: server is there twice"},
		"a value twice":            {"a.hcl", "region = \"a\"\nregion = \"hunter2\"", "a.hcl:2: region is there twice"},
		"too deep":                 {"a.hcl", strings.Repeat("a {", 5000), "a.hcl: more than 50 blocks in each other"},
		"too deep in JSON":         {"a.json", strings.Repeat(`{"a":`, 5000), "a.json: more than 50 blocks in each other"},
		"a list in JSON is no key": {"a.json", `["hunter2"]`, "a.json:1"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseAgentConfig([]ConfigFile{{Path: tt.file, Data: []byte(tt.text)}})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want %q", err, tt.want)
			}
			if strings.Contains(err.Error(), "hunter2") {
				t.Errorf("the error has a value of the file: %v", err)
			}
		})
	}
}

// Such a block is inside of one that a later file replaces, in the agent of today.
func TestMerge_LabelsOfTheLastFile(t *testing.T) {
	r := reader{file: "a.hcl"}
	k := &agentKey{keys: map[string]*agentKey{"seal": {name: "seal", kind: "labeled", rule: "list", keys: map[string]*agentKey{}}}}
	parse := func(text string) *yaml.Node {
		raw, err := r.parse([]byte(text))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	res := parse(`seal "a" {}`)
	merge(res, parse(`seal "b" {}`), k)
	if got := at(t, res, "seal"); len(got.Content) != 2 || got.Content[0].Value != "b" {
		t.Errorf("%d blocks", len(got.Content)/2)
	}
}

func TestParseAgentConfig_Nothing(t *testing.T) {
	for _, files := range [][]ConfigFile{nil, {{Path: "a.hcl"}}, {{Path: "a.hcl", Data: []byte("# nothing\n")}}} {
		tree, err := ParseAgentConfig(files)
		if err != nil || tree.Kind != yaml.MappingNode || len(tree.Content) != 0 {
			t.Errorf("%v: %v, %v", files, tree, err)
		}
	}
}

func TestConfigNames(t *testing.T) {
	got := configNames([]string{"b.json", "a.hcl", "B.hcl", "a.hcl~", ".#a.hcl", "#a.hcl#", "a.txt", ".hidden.hcl"})
	if want := []string{".hidden.hcl", "B.hcl", "a.hcl", "b.json"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
