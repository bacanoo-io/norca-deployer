// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const keysPlanHead = "inventory:\n  masters:\n    - host: 10.0.0.1\n"

// An unknown key is an error at every depth of a YAML or JSON plan, as
// configuration.md says: below a type with an UnmarshalYAML of its own too,
// whose node.Decode builds a decoder that would drop it.
func TestUnknownKeysAreRefused(t *testing.T) {
	binding := "gitops:\n  enabled: true\n  bindings:\n    - name: a\n      forgejo:\n        url: https://f/o/r.git\n"
	tests := []struct {
		name   string
		format Format
		plan   string
		key    string
		at     string
	}{
		{"security", FormatYAML, keysPlanHead + "security:\n  tls_enable: true\n", "tls_enable", "security"},
		{"tuning", FormatYAML, keysPlanHead + "tuning:\n  apply_firewal_rules: true\n", "apply_firewal_rules", "tuning"},
		{"top level", FormatYAML, keysPlanHead + "inventroy: {}\n", "inventroy", "plan"},
		{"connection of a master", FormatYAML, "inventory:\n  masters:\n    - host: 10.0.0.1\n      connection:\n        ssh_usr: x\n",
			"ssh_usr", "inventory.masters[0].connection"},
		{"below a binding", FormatYAML, keysPlanHead + binding + "        tag: v1.2.3\n" + "      policy: {mode: plan-only}\n",
			"tag", "gitops.bindings[0].forgejo"},
		{"webhook of a binding", FormatYAML, keysPlanHead + binding + "      policy: {mode: plan-only}\n      webhook:\n        secret_key: s\n        filter_branch: [main]\n",
			"filter_branch", "gitops.bindings[0].webhook"},
		{"below client settings", FormatYAML, "inventory:\n  masters:\n    - host: 10.0.0.1\n  clients:\n    - host: 10.0.0.2\n      client_settings:\n        reserved:\n          cpus: 2\n",
			"cpus", "inventory.clients[0].client_settings.reserved"},
		{"json", FormatJSON, `{"inventory":{"masters":[{"host":"10.0.0.1"}]},"network":{"ports":{"htp":1}}}`, "htp", "network.ports"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.plan), tt.format, "")
			if err == nil || !strings.Contains(err.Error(), `unknown key "`+tt.key+`"`) || !strings.Contains(err.Error(), tt.at) {
				t.Fatalf("got %v, want unknown key %q at %s", err, tt.key, tt.at)
			}
		})
	}

	// The keys the types have are taken.
	ok := keysPlanHead + "security:\n  tls_enabled: false\n" + binding + "      policy: {mode: plan-only}\n      webhook: {secret_key: s, filter_branches: [main]}\n" +
		"      verify: {public_keys: [KEY]}\n"
	if _, err := Parse([]byte(ok), FormatYAML, ""); err != nil {
		t.Fatal(err)
	}
}

// Every type that reads its mapping itself (an UnmarshalYAML) refuses a
// key it does not have: the walk of the plan leaves the keys of such a
// type to it.
func TestCustomUnmarshalersRefuseUnknownKeys(t *testing.T) {
	unmarshaler := reflect.TypeFor[yaml.Unmarshaler]()
	seen := map[reflect.Type]bool{}
	var visit func(typ reflect.Type)
	visit = func(typ reflect.Type) {
		for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice || typ.Kind() == reflect.Map {
			typ = typ.Elem()
		}
		if typ.Kind() != reflect.Struct || seen[typ] {
			return
		}
		seen[typ] = true
		if reflect.PointerTo(typ).Implements(unmarshaler) {
			v := reflect.New(typ)
			err := yaml.Unmarshal([]byte("no_such_key_x: 1\n"), v.Interface())
			if err == nil || !strings.Contains(err.Error(), `unknown key "no_such_key_x"`) {
				t.Errorf("%s: an unknown key gives %v", typ, err)
			}
		}
		for f := range typ.Fields() {
			if f.IsExported() {
				visit(f.Type)
			}
		}
	}
	visit(reflect.TypeFor[DeploymentPlan]())
	if len(seen) < 20 {
		t.Fatalf("visited only %d types", len(seen))
	}
}

// A merge key (<<) adds the keys of an anchor to a mapping: a type that
// checks its own keys takes it, and refuses an unknown key it brings.
func TestMergeKeys(t *testing.T) {
	head := "inventory:\n  masters:\n    - host: 10.0.0.1\n      connection: &conn {ssh_user: u}\n  clients:\n    - host: 10.0.0.2\n"
	repos := "host_packages:\n  apt:\n    repositories:\n" +
		"      - &base {name: internal, uri: https://apt.example.com/debian, suite: bookworm, components: [main], key_file: repo.asc}\n"
	tests := []struct {
		name, body, err string
	}{
		{"apt repository", head + repos + "      - <<: *base\n        name: second\n", ""},
		{"apt repository, list of anchors", head + repos + "      - <<: [*base]\n        name: second\n", ""},
		{"apt repository, unknown merged key", head + repos + "      - <<: *conn\n", `unknown key "ssh_user"`},
		{"client settings", head + "      client_settings: &cs\n        node_class: x\n    - host: 10.0.0.3\n      client_settings:\n        <<: *cs\n", ""},
		{"client settings, unknown merged key", head + "      client_settings:\n        <<: *conn\n", `unknown key "ssh_user"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := loadBody(t, "p.yaml", tt.body)
			if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Fatalf("got %v, want %q", err, tt.err)
			}
		})
	}
}
