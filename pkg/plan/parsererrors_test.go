// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	hclparser "github.com/hashicorp/hcl/hcl/parser"
	"github.com/hashicorp/hcl/hcl/token"
	"gopkg.in/yaml.v3"
)

// secretMark is in every secret of these plans, and must be in no error.
const secretMark = "Zq7"

// The errors of the parsers have the text of the file in them, which is a
// password when only one sign is missing. The deployer shows the place and the
// reason.
func TestParse_MistakeShowsNoText(t *testing.T) {
	hclPlan := func(connection string) string {
		return "inventory {\n  masters {\n    host = \"10.0.0.1\"\n    connection {\n      " + connection + "\n    }\n  }\n}\n"
	}
	yamlPlan := func(connection string) string {
		return "inventory:\n  masters:\n    - host: 10.0.0.1\n      connection: " + connection + "\n"
	}
	jsonPlan := func(connection string) string {
		return "{\"inventory\": {\"masters\": [\n{\"host\": \"10.0.0.1\",\n\"connection\": {" + connection + "}}]}}\n"
	}
	const (
		noSign   = "a key without = or { after it"
		notShown = "(not shown: it can have a value in it)"
	)

	for _, tt := range []struct {
		name, src string
		format    Format
		wants     []string
	}{
		{"no equals sign", hclPlan(`ssh_password "Zq7 p"`), FormatHCL, []string{"At 6:5: " + noSign}},
		{"no equals sign in a list", hclPlan(`jump = [1, { a "Zq7 p" }]`), FormatHCL, []string{"At 5:30: " + noSign, "Missing key/value separator; Expected an equals sign"}},
		{"no equals sign in a list of lists", hclPlan(`jump = [[{ a "Zq7 p" }]]`), FormatHCL, []string{"At 5:28: " + noSign}},
		{"no quotes in a list of blocks", hclPlan(`jump = [{ a = Zq7 }]`), FormatHCL, []string{"At 5:21: a value without quotes"}},
		{"keyword of a template", hclPlan(`ssh_password = "%{Zq7}"`) + "client_defaults {\n  extra {\n    a = 1\n  }\n}\n", FormatHCL,
			[]string{"plan:5,25-28: Invalid template control keyword"}},
		{"text for a number", hclPlan(`ssh_port = "Zq7"`), FormatHCL, []string{"connection.ssh_port: expected a number, not a text"}},
		// The line of the decoder is one of the YAML that HCL becomes, and not of the file.
		{"number too large", hclPlan(`ssh_port = 9.007e30`), FormatHCL, []string{"yaml: unmarshal errors:\n  cannot unmarshal !!float into int"}},
		{"list for a text", hclPlan(`ssh_password = ["Zq7"]`), FormatHCL, []string{"inventory.masters[0].connection.ssh_password: expected a text, not a list"}},
		{"block for a text", hclPlan(`ssh_password { a = "Zq7" }`), FormatHCL, []string{"inventory.masters[0].connection.ssh_password: expected a text, not a block"}},
		{"blocks for a number", hclPlan("ssh_port { a = \"Zq7\" }\nssh_port { a = 1 }"), FormatHCL, []string{"connection.ssh_port: expected a number, not a block"}},
		{"label of variables", "variables \"a Zq7\" {\n}\n" + hclPlan(""), FormatHCL, []string{"variables (line 1): " + notShown}},
		{"block in a list of texts", hclPlan("}\nclient_settings {\n  drivers = [{ a = \"Zq7\" }]"), FormatHCL, []string{"client_settings.drivers[0]: expected a text, not a block"}},
		{"list for true", hclPlan(`become = ["Zq7"]`), FormatHCL, []string{"connection.become: expected true or false, not a list"}},
		{"text for true", "gitops {\n  enabled = \"Zq7\"\n}\n", FormatHCL, []string{"gitops.enabled: expected true or false, not a text"}},
		{"number for true", "gitops {\n  enabled = 9007\n}\n", FormatHCL, []string{"gitops.enabled: expected true or false, not a number"}},
		{"number for a text", hclPlan(`ssh_password = 9007`), FormatHCL, []string{"connection.ssh_password: quote the value: "}},
		{"key with a value given twice", hclPlan("\"a Zq7\" = 1\n\"a Zq7\" = 2"), FormatHCL, []string{"inventory.masters.connection.?: given 2 times (lines 5 and 6)"}},
		{"value as a key", hclPlan(`"Zq7 p" = 1`), FormatHCL, []string{"connection: unknown key " + notShown}},
		{"value in the name of a variable", "variables {\n  \"pw Zq7\" = 1\n}\n", FormatHCL, []string{"variables (line 2): " + notShown + " is not the name of a variable"}},

		{"json: no quotes", jsonPlan(`"ssh_password": Zq7`), FormatHCL, []string{"invalid HCL syntax: At 3:34: illegal char"}},
		{"json: after an empty line", "\n" + jsonPlan(`"ssh_password": Zq7`), FormatHCL, []string{"invalid HCL syntax: At 4:34: illegal char"}},
		{"json: block for a text", jsonPlan(`"ssh_password": {"a": "Zq7"}`), FormatHCL, []string{"connection.ssh_password: expected a text, not a block"}},
		{"json: no quotes around a word", jsonPlan(`"a": trueZq7`), FormatHCL, []string{"invalid HCL syntax: "}},
		{"json: number for a text", jsonPlan(`"ssh_password": 9007`), FormatHCL, []string{"connection.ssh_password: quote the value: "}},

		{"yaml: no colon", yamlPlan("{ssh_password Zq7 p}"), FormatYAML, []string{"connection (line 4): unknown key " + notShown}},
		{"yaml: no space", yamlPlan("{ssh_password:Zq7}"), FormatYAML, []string{"connection (line 4): unknown key " + notShown}},
		{"yaml: key of a block without a value", yamlPlan("\n        ssh_pasword:"), FormatYAML, []string{`connection (line 5): unknown key "ssh_pasword"`}},
		{"yaml: query in a uri", "host_packages: {apt: {repositories: [{name: a, uri: \"http://h/x?key=Zq7\", suite: ./, key: \"-----BEGIN PGP PUBLIC KEY BLOCK-----\", " +
			"auth: {username: u, password: p}}]}}\n" + yamlPlan("{}"), FormatYAML, []string{"credentials need an https repository (uri (not shown"}},
		{"yaml: query in a baseurl", "host_packages: {dnf: {repositories: [{name: a, baseurl: \"http://h/x?key=Zq7\", key: \"-----BEGIN PGP PUBLIC KEY BLOCK-----\", " +
			"auth: {username: u, password: p}}]}}\n" + yamlPlan("{}"), FormatYAML, []string{"credentials need an https repository (baseurl (not shown"}},
		{"yaml: stack of one word and more", "rigger: {stack: \"stacks/a Zq7\"}\n" + yamlPlan("{}"), FormatYAML, []string{"rigger: stack is the text of a stack.hcl, and " + notShown}},
		{"yaml: comma for a colon", yamlPlan("{ssh_password, Zq7}"), FormatYAML, []string{"connection (line 4): unknown key " + notShown}},
		{"yaml: text with a comma and no quotes", yamlPlan("{ssh_password: a, Zq7}"), FormatYAML, []string{"connection (line 4): unknown key " + notShown}},
		{"yaml: unknown key with a null", yamlPlan("{ssh_pasword: null}"), FormatYAML, []string{`connection (line 4): unknown key "ssh_pasword"`}},
		{"yaml: no colon in a block", yamlPlan("\n        ssh_password Zq7\n        ssh_user: a"), FormatYAML, []string{"line 6: mapping values are not allowed in this context"}},
		{"yaml: star", yamlPlan("{ssh_password: *Zq7}"), FormatYAML, []string{"line 4: a value begins with * and has no quotes"}},
		{"yaml: star twice", yamlPlan("{ssh_password: *Zq7, ssh_user: *Zq7}"), FormatYAML, []string{"yaml: a value begins with * and has no quotes"}},
		{"yaml: anchor in itself", "gitops: {bindings: [{name: a, values: &Zq7 {a: *Zq7}}]}\n", FormatYAML, []string{"an anchor contains itself"}},
		{"yaml: text for a number", yamlPlan("{ssh_port: Zq7}"), FormatYAML, []string{"line 4: cannot unmarshal !!str into int"}},
		{"yaml: text for a number with a word of the error", yamlPlan("{ssh_port: a into Zq7}"), FormatYAML, []string{"line 4: cannot unmarshal !!str into int"}},
		{"yaml: number with a tag", yamlPlan("{ssh_port: !!int Zq7}"), FormatYAML, []string{"cannot decode a value as !!int"}},
		{"yaml: tag", yamlPlan("{ssh_port: !!Zq7 a}"), FormatYAML, []string{"line 4: cannot unmarshal a value into int"}},
		{"yaml: key twice", "metadata: {name: a}\nscripts: [{env: {a Zq7: 1, a Zq7: 2}}]\n", FormatYAML, []string{"line 2: mapping key " + notShown + " already defined at line 2"}},
		{"yaml: value as the name of a variable", "variables: {pw Zq7}\n", FormatYAML, []string{"variables (line 1): " + notShown + " is not the name of a variable"}},
		{"yaml: comma for a colon after a variable", "variables: {pw: a, Zq7}\n", FormatYAML, []string{"variables.? (line 1): the variable has no value"}},
		{"json: list that ends too early", "{\"variables\": {\"pw\": [\"a\"], \"Zq7\"}}", FormatJSON, []string{"variables.? (line 1): the variable has no value"}},
		{"yaml: path with a value", "scripts: [{env: {a Zq7: [1]}}]\n", FormatYAML, []string{"cannot unmarshal !!seq into string"}},
		{"yaml: text for a block", yamlPlan("Zq7"), FormatYAML, []string{"line 4: cannot unmarshal !!str into plan.ConnectionConfig"}},
		{"yaml: text for the block of a workbook", "gitops: {bindings: [{name: a, workbook: Zq7}]}\n", FormatYAML, []string{"(line 1): workbook is a block"}},

		{"yaml: star in a second document", yamlPlan("{ssh_password: a}") + "---\na: *Zq7\n", FormatYAML, []string{"line 6: a value begins with * and has no quotes"}},

		{"json: comma for a colon in json", jsonPlan(`"ssh_password", "Zq7"`), FormatJSON, []string{"connection (line 3): unknown key " + notShown}},
		{"json: no colon in json", jsonPlan(`"ssh_password" "Zq7"`), FormatJSON, []string{"line 2: did not find expected ',' or '}'"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.src), tt.format, "")
			if err == nil {
				t.Fatal("no error")
			}
			for _, want := range tt.wants {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the error %q does not have %q", err, want)
				}
			}
			if strings.HasPrefix(tt.name, "json") && strings.Contains(err.Error(), "HCL2") {
				t.Errorf("the error says why JSON is no HCL2: %v", err)
			}
			if strings.Contains(err.Error(), secretMark) || strings.Contains(err.Error(), "9007") {
				t.Errorf("the error shows the text: %v", err)
			}
		})
	}
}

// The files of an inventory and of a workbook have the same errors. A file of
// HCL has no line in an error of the decoder, which reads what HCL becomes.
func TestDecode_MistakeShowsNoText(t *testing.T) {
	check := func(err error, want string) {
		t.Helper()
		if err == nil || !strings.HasSuffix(err.Error(), want) || strings.Contains(err.Error(), secretMark) {
			t.Errorf("the error is %v, want %q", err, want)
		}
	}

	for name, src := range map[string]string{
		"a.yaml": "masters: [{host: 10.0.0.1, connection: {ssh_port: Zq7}}]\n",
		"a.hcl":  "masters {\n  connection {\n    ssh_port = 1e30\n  }\n}\n",
	} {
		_, err := loadDir(t, map[string]string{"inventory/us-east/m.yaml": "masters: [{host: 10.0.0.9}]\n", "inventory/us-east/" + name: src})
		want := "a.yaml: yaml: unmarshal errors:\n  line 1: cannot unmarshal !!str into int"
		if name == "a.hcl" {
			want = "a.hcl: yaml: unmarshal errors:\n  cannot unmarshal !!float into int"
		}
		check(err, want)
	}

	var target struct {
		Name string `yaml:"name"`
		Port int    `yaml:"port"`
	}
	check(DecodeInto([]byte("port: Zq7\n"), FormatYAML, &target), "yaml: unmarshal errors:\n  line 1: cannot unmarshal !!str into int")
	check(DecodeInto([]byte("port = 1e30\n"), FormatHCL, &target), "yaml: unmarshal errors:\n  cannot unmarshal !!float into int")

	doc, err := parseYAML([]byte("port: Zq7\n"))
	if err != nil {
		t.Fatal(err)
	}
	check(decodeMerged(resolveNode(doc), &target), "yaml: unmarshal errors:\n  line 1: cannot unmarshal !!str into int")
}

// A reason that is in no list can have a text of the file. A new version of a
// library can bring one.
func TestParserErrors_UnknownReason(t *testing.T) {
	place := token.Pos{Line: 5, Column: 3}

	for _, tt := range []struct {
		got  error
		want string
	}{
		{hclError(errors.New("a Zq7"), true), unknownReason},
		{hclError(&hclparser.PosError{Pos: place, Err: errors.New("a Zq7")}, true), "At 5:3: " + unknownReason},
		{hclError(errors.New("illegal char: Z"), true), "illegal char"},
		{hclError(errors.New("key 'a <<A\nZq7\nA' expected start of object ('{') or assignment ('=')"), true), "a key without = or { after it"},
		{yamlError(errors.New("yaml: a Zq7"), nil), "yaml: " + unknownReason},
		{yamlError(errors.New("yaml: line 3: a Zq7"), nil), "yaml: line 3: " + unknownReason},
		{yamlError(&yaml.TypeError{Errors: []string{"line 3: a Zq7"}}, nil), "yaml: unmarshal errors:\n  line 3: " + unknownReason},
		{yamlError(errors.New("yaml: cannot decode !!str `Zq7` as a !!float"), nil), "yaml: cannot decode a value as !!float"},
		{yamlError(errors.New("yaml: cannot decode !!str `Zq7` as a !!zq"), nil), "yaml: " + unknownReason},
		{yamlError(errors.New("rigger: our own error"), nil), "rigger: our own error"},
		{checkToken(token.Token{Type: token.NUMBER, Text: "0x9007", Pos: place}), "<nil>"},
		{checkToken(token.Token{Type: token.NUMBER, Text: "0y9007", Pos: place}), "At 5:3: the number has a form that HCL does not know"},
	} {
		if got := fmt.Sprint(tt.got); got != tt.want {
			t.Errorf("the error is %q, want %q", got, tt.want)
		}
	}
}

func TestShownName(t *testing.T) {
	for name, want := range map[string]string{
		"ssh_password": `"ssh_password"`, "a/b.c-1": `"a/b.c-1"`, "<<": `"<<"`, "": `""`, "a b": notShown, "a:b": notShown, "é": notShown,
		strings.Repeat("a", 64): `"` + strings.Repeat("a", 64) + `"`, strings.Repeat("a", 65): notShown,
	} {
		if got := shownName(name); got != want {
			t.Errorf("%q: got %s, want %s", name, got, want)
		}
	}
}

// The names that a map of a plan has are the ones of the user, and a value is a
// part of one when the sign between them is missing.
func TestParse_WrongNameShowsNoValue(t *testing.T) {
	const head = "inventory: {masters: [{host: 10.0.0.1}], clients: [{host: 10.0.0.2, client_settings: {meta: {%s}}}]}\nscripts: [{name: a, phase: post_install, inline: b, env: {%s}}]\n"

	for _, tt := range []struct{ meta, env, want string }{
		{"a:Zq7", "", "meta key (not shown: it can have a value in it) must be"},
		{"a$: Zq7", "", "meta key (not shown: it can have a value in it) must be"},
		{"", "A Zq7", "invalid environment variable name (not shown: it can have a value in it)"},
		{"", "1A: Zq7", `invalid environment variable name "1A"`},
	} {
		_, err := Parse(fmt.Appendf(nil, head, tt.meta, tt.env), FormatYAML, "")
		if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), secretMark) {
			t.Errorf("meta %q, env %q: the error is %v, want %q", tt.meta, tt.env, err, tt.want)
		}
	}
}

// Each sign of a plan is taken out once, and some are put in at each place. No
// error shows a secret, whatever the parsers make of the rest.
func TestParse_BrokenPlanShowsNoSecret(t *testing.T) {
	const hclPlan = `variables {
  host = "10.0.0.1"
  pw   = "Zq7 v"
  net  = ["Zq7w", 5]
}
metadata { name = "a-${var.host}" }
inventory {
  masters {
    host = "${var.host}"
    connection {
      ssh_password = "Zq7p"
      ssh_port     = 22
    }
  }
  clients = [{ host = "10.0.0.2", client_settings = { meta = { a = "Zq7m" } } }]
}
scripts {
  name   = "a"
  inline = "echo Zq7i"
  phase  = "post_install"
  env    = { A = "${var.pw}", B = "Zq7 e" }
}
`

	plans := []struct {
		name, src string
		format    Format
	}{
		{"hcl", hclPlan, FormatHCL},
		{"hcl with a block of text", hclPlan + "client_defaults {\n  extra {\n    a = \"${ var.host }\"\n    b { c = \"Zq7s\" }\n  }\n}\n", FormatHCL},
		{"yaml", `variables:
  host: 10.0.0.1
  pw: "Zq7 v"
  net: [Zq7w, 5]
metadata: {name: "a-${var.host}"}
inventory:
  masters:
    - host: ${var.host}
      connection:
        ssh_password: Zq7p
        ssh_port: 22
  clients: [{host: 10.0.0.2, client_settings: {meta: {a: Zq7m}}}]
scripts:
  - name: a
    inline: |
      echo Zq7i
    phase: post_install
    env: {A: "${var.pw}", B: 'Zq7 e'}
`, FormatYAML},
		{"json", `{
  "variables": {"host": "10.0.0.1", "pw": "Zq7 v", "net": ["Zq7w", 5]},
  "metadata": {"name": "a-${var.host}"},
  "inventory": {
    "masters": [{"host": "${var.host}", "connection": {"ssh_password": "Zq7p", "ssh_port": 22}}],
    "clients": [{"host": "10.0.0.2", "client_settings": {"meta": {"a": "Zq7m"}}}]
  },
  "scripts": [{"name": "a", "inline": "echo Zq7i", "phase": "post_install", "env": {"A": "${var.pw}", "B": "Zq7 e"}}]
}
`, FormatJSON},
	}
	plans = append(plans, plans[3])
	plans[4].name, plans[4].format = "json in a file of hcl", FormatHCL

	for _, tt := range plans {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if _, err := Parse([]byte(tt.src), tt.format, ""); err != nil {
				t.Fatal(err)
			}

			shown := 0
			for i := range len(tt.src) {
				for _, broken := range []string{
					tt.src[:i] + tt.src[i+1:],
					tt.src[:i] + "\"" + tt.src[i:],
					tt.src[:i] + "*" + tt.src[i+1:],
				} {
					_, err := Parse([]byte(broken), tt.format, "")
					if err == nil || !strings.Contains(err.Error(), secretMark) {
						continue
					}
					if shown++; shown <= 5 {
						t.Errorf("the error shows a secret: %v", err)
					}
				}
			}
			if shown > 5 {
				t.Errorf("%d errors show a secret", shown)
			}
		})
	}
}

// A URL is in an error only when nothing in it can belong to a login.
func TestShownURL(t *testing.T) {
	for url, shown := range map[string]bool{
		"":                             true,
		"not-a-url":                    true,
		"ftp://h.example/x":            true,
		"https:/h.example/deb":         true,
		"https://h.example:8080/a/{b}": true,
		"https://ci@h.example/x":       false,
		"https://ci:Zq7@h.example/x":   false,
		"https://ci:Zq7":               false,
		"https://h.example/%zz":        false,
		"https://h.example/x?key=Zq7":  false,
		"https://h.example/x y":        false,
	} {
		if got := shownURL(url); (got == strconv.Quote(url)) != shown {
			t.Errorf("shownURL(%q) = %s", url, got)
		}
	}
}

// HCL has true and false without quotes, and a text takes them as they are.
func TestParse_HCLTrueForAText(t *testing.T) {
	p, err := Parse([]byte("inventory {\n  masters {\n    host = \"10.0.0.1\"\n    client_settings {\n      meta {\n        gpu = true\n      }\n    }\n  }\n}\n"), FormatHCL, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Inventory.Masters[0].ClientSettings.Meta["gpu"]; got != "true" {
		t.Errorf("gpu = %q", got)
	}
}
