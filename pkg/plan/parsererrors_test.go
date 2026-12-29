// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"fmt"
	"strings"
	"testing"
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
		{"no equals sign in a list", hclPlan(`jump = [1, { a "Zq7 p" }]`), FormatHCL, []string{"At 5:30: " + noSign}},
		{"no equals sign in a list of lists", hclPlan(`jump = [[{ a "Zq7 p" }]]`), FormatHCL, []string{"At 5:28: " + noSign}},
		{"no quotes in a list of blocks", hclPlan(`jump = [{ a = Zq7 }]`), FormatHCL, []string{"At 5:21: a value without quotes"}},
		{"keyword of a template", hclPlan(`ssh_password = "%{Zq7}"`) + "client_defaults {\n  extra {\n    a = 1\n  }\n}\n", FormatHCL,
			[]string{"plan:5,25-28: Invalid template control keyword"}},
		{"text for a number", hclPlan(`ssh_port = "Zq7"`), FormatHCL, []string{"connection.ssh_port: expected a number, not a text"}},
		// The line of the decoder is one of the YAML that HCL becomes, and not of the file.
		{"list for a text", hclPlan(`ssh_password = ["Zq7"]`), FormatHCL, []string{"yaml: unmarshal errors:\n  cannot unmarshal !!seq into string"}},
		{"text for true", "gitops {\n  enabled = \"Zq7\"\n}\n", FormatHCL, []string{"gitops.enabled: expected true or false, not a text"}},
		{"number for true", "gitops {\n  enabled = 9007\n}\n", FormatHCL, []string{"gitops.enabled: expected true or false, not a number"}},
		{"number for a text", hclPlan(`ssh_password = 9007`), FormatHCL, []string{"connection.ssh_password: quote the value: "}},
		{"key with a value given twice", hclPlan("\"a Zq7\" = 1\n\"a Zq7\" = 2"), FormatHCL, []string{"inventory.masters.connection.?: given 2 times (lines 5 and 6)"}},
		{"value as a key", hclPlan(`"Zq7 p" = 1`), FormatHCL, []string{"connection: unknown key " + notShown}},
		{"value in the name of a variable", "variables {\n  \"pw Zq7\" = 1\n}\n", FormatHCL, []string{"variables (line 2): " + notShown + " is not the name of a variable"}},

		{"json: no quotes", jsonPlan(`"ssh_password": Zq7`), FormatHCL, []string{"At 3:34: illegal char"}},
		{"json: no quotes around a word", jsonPlan(`"a": trueZq7`), FormatHCL, []string{"invalid HCL syntax: "}},
		{"json: number for a text", jsonPlan(`"ssh_password": 9007`), FormatHCL, []string{"connection.ssh_password: quote the value: "}},

		{"yaml: no colon", yamlPlan("{ssh_password Zq7 p}"), FormatYAML, []string{"connection (line 4): unknown key " + notShown}},
		{"yaml: no space", yamlPlan("{ssh_password:Zq7}"), FormatYAML, []string{"connection (line 4): unknown key " + notShown}},
		{"yaml: comma for a colon", yamlPlan("{ssh_password, Zq7}"), FormatYAML, []string{"connection (line 4): unknown key " + notShown}},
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
		{"yaml: path with a value", "scripts: [{env: {a Zq7: [1]}}]\n", FormatYAML, []string{"cannot unmarshal !!seq into string"}},
		{"yaml: text for a block", yamlPlan("Zq7"), FormatYAML, []string{"line 4: cannot unmarshal !!str into plan.ConnectionConfig"}},
		{"yaml: text for the block of a workbook", "gitops: {bindings: [{name: a, workbook: Zq7}]}\n", FormatYAML, []string{"(line 1): workbook is a block"}},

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
			if strings.Contains(err.Error(), secretMark) || strings.Contains(err.Error(), "9007") {
				t.Errorf("the error shows the text: %v", err)
			}
		})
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
