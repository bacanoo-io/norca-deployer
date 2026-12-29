// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/hcl"
	"gopkg.in/yaml.v3"
)

// readVariables reads the variables block of a plan as the plan is read.
func readVariables(t *testing.T, format Format, src string) (*variables, error) {
	t.Helper()
	if format == FormatHCL {
		file, err := hcl.ParseString(src)
		if err != nil {
			t.Fatal(err)
		}
		return variablesOfHCL(file)
	}
	doc, err := parseYAML([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	return variablesOf(doc)
}

func mustReadVariables(t *testing.T, format Format, src string) *variables {
	t.Helper()
	v, err := readVariables(t, format, src)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// shownNode is a value with its type: "10.8.0.0/24"!!str, or a list of them.
func shownNode(n *yaml.Node) string {
	if n == nil {
		return "nothing"
	}
	if n.Kind == yaml.SequenceNode {
		var items []string
		for _, item := range n.Content {
			items = append(items, shownNode(item))
		}
		return "[" + strings.Join(items, " ") + "]"
	}
	return fmt.Sprintf("%q%s", n.Value, n.ShortTag())
}

const replaceVariablesHCL = `
variables {
  net     = "10.8.0.0/24"
  domain  = "example.com"
  empty   = ""
  port    = 4222
  version = 1.10
  mode    = 0755
  on      = true
  off     = false
  nets    = ["192.0.2.0/24", 8, true]
  none    = []
  _a-1    = "odd name"
}
`

func TestVariables_Replace(t *testing.T) {
	vars := mustReadVariables(t, FormatHCL, replaceVariablesHCL)
	tests := []struct {
		name, text string
		inList     bool
		want       string // the value with its type, "" for a text that stays as it is
		err        []string
	}{
		{name: "text without a reference", text: "10.0.0.0/8"},
		{name: "empty text", text: ""},
		{name: "text", text: "${var.net}", want: `"10.8.0.0/24"!!str`},
		{name: "empty value", text: "${var.empty}", want: `""!!str`},
		{name: "number", text: "${var.port}", want: `"4222"!!int`},
		{name: "number with a fraction", text: "${var.version}", want: `"1.10"!!float`},
		{name: "true", text: "${var.on}", want: `"true"!!bool`},
		{name: "false", text: "${var.off}", want: `"false"!!bool`},
		{name: "list", text: "${var.nets}", want: `["192.0.2.0/24"!!str "8"!!int "true"!!bool]`},
		{name: "empty list", text: "${var.none}", want: `[]`},
		{name: "name with all characters", text: "${var._a-1}", want: `"odd name"!!str`},
		{name: "text in a list", text: "${var.net}", inList: true, want: `"10.8.0.0/24"!!str`},

		{name: "in a longer text", text: "db.${var.domain}:5432", want: `"db.example.com:5432"!!str`},
		{name: "at the start", text: "${var.domain}.", want: `"example.com."!!str`},
		{name: "line end after it", text: "${var.net}\n", want: `"10.8.0.0/24\n"!!str`},
		{name: "two references", text: "${var.domain}:${var.port}", want: `"example.com:4222"!!str`},
		{name: "the same reference twice", text: "${var.port}${var.port}", want: `"42224222"!!str`},
		// HCL reads them as 1.1 and 493.
		{name: "written fraction in a text", text: "v${var.version}", want: `"v1.10"!!str`},
		{name: "written mode in a text", text: "mode=${var.mode}", want: `"mode=0755"!!str`},

		{name: "escaped", text: "$${var.net}", want: `"${var.net}"!!str`},
		{name: "escaped beside a reference", text: "$${var.net}=${var.net}", want: `"${var.net}=10.8.0.0/24"!!str`},
		{name: "reference beside an escaped one", text: "${var.net}=$${var.net}", want: `"10.8.0.0/24=${var.net}"!!str`},
		{name: "dollar before an escaped one", text: "$$${var.net}", want: `"$${var.net}"!!str`},
		{name: "escaped unknown name", text: "$${var.nobody}", want: `"${var.nobody}"!!str`},
		// Without this a text could not have these forms at all.
		{name: "escaped wrong reference", text: "$${var.tags[0]} $${ var.x }", want: `"${var.tags[0]} ${ var.x }"!!str`},

		{name: "other word", text: "${region}"},
		{name: "other escaped word", text: "$${node.datacenter}"},
		{name: "shell variable", text: "${var}"},
		{name: "shell default", text: "${var:-x}"},
		{name: "shell array", text: "${var[0]}"},
		{name: "longer first word", text: "${variable.x} ${my.var.x} ${var_x.y}"},
		{name: "no brace", text: "$var.net {var.net} var.net"},
		{name: "other forms beside a reference", text: "${region} $${node.class} ${var:-x} ${var.port}",
			want: `"${region} $${node.class} ${var:-x} 4222"!!str`},

		{name: "true in a longer text", text: "a${var.on}", err: []string{`"on"`, "true or false", "longer text"}},
		{name: "false in a longer text", text: "a${var.off}", err: []string{`"off"`, "true or false", "longer text"}},
		{name: "list in a longer text", text: "a${var.nets}", err: []string{`"nets"`, "a list", "longer text"}},
		{name: "list in a list", text: "${var.nets}", inList: true, err: []string{`"nets"`, "a list", `write "${var.nets}" in place of the whole list`}},
		{name: "unknown name", text: "x ${var.nett}", err: []string{`no variable "nett"`, `it has "_a-1", "domain", "empty"`}},
		{name: "name of another case", text: "${var.Net}", err: []string{`no variable "Net"`}},

		{name: "space in the name", text: "${var.a b}", err: []string{`"${var.a b}"`, "${var.name}"}},
		{name: "spaces", text: "${ var.net }", err: []string{`"${ var.net }"`, "${var.name}"}},
		{name: "space before the dot", text: "${var .net}", err: []string{`"${var .net}"`, "${var.name}"}},
		{name: "space after the name", text: "${var.net }", err: []string{`"${var.net }"`, "${var.name}"}},
		{name: "tab and line end", text: "${\t\nvar.net}", err: []string{"key: this is not a reference", "${var.name}"}},
		{name: "no name", text: "${var.}", err: []string{`"${var.}"`, "${var.name}"}},
		{name: "key below a name", text: "${var.net.y}", err: []string{`"${var.net.y}"`, "${var.name}"}},
		{name: "index", text: "${var.nets[0]}", err: []string{`"${var.nets[0]}"`, "${var.name}"}},
		{name: "digit first", text: "${var.1a}", err: []string{`"${var.1a}"`, "${var.name}"}},
		{name: "no end", text: "${var.net", err: []string{`"${var.net" is`, "${var.name}"}},
		{name: "no end before a reference", text: "${var.net ${var.port}", err: []string{`"${var.net" is`, "${var.name}"}},
		{name: "no end before words", text: "${var.net -p a.b [c]", err: []string{`"${var.net" is`}},
		{name: "end after another character", text: "${var.net:-a}", err: []string{`"${var.net" is`}},
		{name: "very long", text: "${var." + strings.Repeat("a", 50) + "[0]}", err: []string{`"${var.` + strings.Repeat("a", 40) + `" is`}},
		{name: "wrong after a right one", text: "${var.net} ${var.a b}", err: []string{`"${var.a b}"`}},
		{name: "wrong after an escaped one", text: "$${var.net} ${var.a b}", err: []string{`"${var.a b}"`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, changed, err := vars.replace(tt.text, "tuning.key", tt.inList)
			if len(tt.err) > 0 {
				if err == nil {
					t.Fatalf("got %s, want an error with %q", shownNode(got), tt.err)
				}
				for _, part := range append(tt.err, "tuning.key: ") {
					if !strings.Contains(err.Error(), part) {
						t.Errorf("the error %q does not have %q", err, part)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if changed != (tt.want != "") {
				t.Fatalf("changed is %v, got %s", changed, shownNode(got))
			}
			if changed && shownNode(got) != tt.want {
				t.Errorf("got %s, want %s", shownNode(got), tt.want)
			}
		})
	}
}

// Without the variables of a plan a text stays as it is, also one that is no
// right reference: the files that DecodeInto reads have a var. of their own.
func TestVariables_ReplaceWithoutVariables(t *testing.T) {
	var none *variables
	for _, text := range []string{"${var.net}", "$${var.net}", "${var.a b}"} {
		if got, changed, err := none.replace(text, "key", false); changed || err != nil {
			t.Errorf("%s: got %s, %v", text, shownNode(got), err)
		}
	}
	if got := none.unused(); got != nil {
		t.Errorf("unused names: %q", got)
	}
}

// A plan without variables answers an unknown name in another way than one
// that has some.
func TestVariables_ReplaceUnknownName(t *testing.T) {
	for src, want := range map[string]string{
		"metadata { name = \"a\" }":       "the plan has no variables block",
		"variables {}":                    "the variables block of the plan is empty",
		"variables {\n b = 1\n a = 2\n }": `it has "a", "b"`,
	} {
		_, _, err := mustReadVariables(t, FormatHCL, src).replace("${var.x}", "key", false)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), `no variable "x"`) {
			t.Errorf("%s: got %v, want %q", src, err, want)
		}
	}
}

// A place that changes what it got changes no other place.
func TestVariables_ReplaceGivesCopies(t *testing.T) {
	vars := mustReadVariables(t, FormatHCL, replaceVariablesHCL)
	for _, text := range []string{"${var.net}", "${var.nets}"} {
		first, _, err := vars.replace(text, "key", false)
		if err != nil {
			t.Fatal(err)
		}
		want := shownNode(first)
		first.Value, first.Line, first.Content = "changed", 7, nil
		second, _, err := vars.replace(text, "key", false)
		if err != nil {
			t.Fatal(err)
		}
		if got := shownNode(second); got != want {
			t.Errorf("%s: the second place got %s, want %s", text, got, want)
		}
	}
}

func TestVariables_Unused(t *testing.T) {
	vars := mustReadVariables(t, FormatYAML, "variables: {z: 1, b: 2, a: 3, c: 4, d: [5]}")
	for _, text := range []string{"${var.b}", "x${var.c}y", "${var.d}", "$${var.a}"} {
		if _, _, err := vars.replace(text, "key", false); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := vars.unused(), []string{"a", "z"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// shownVariables are the variables with their values and types.
func shownVariables(v *variables) map[string]string {
	res := map[string]string{}
	for name, value := range v.values {
		res[name] = shownNode(value)
	}
	return res
}

func TestVariablesOf(t *testing.T) {
	want := map[string]string{
		"text":  `"10.8.0.0/24"!!str`,
		"digit": `"22"!!str`,
		"int":   `"-5"!!int`,
		"frac":  `"1.10"!!float`,
		"exp":   `"1e3"!!float`,
		"on":    `"true"!!bool`,
		"off":   `"false"!!bool`,
		"list":  `["a"!!str "2.50"!!float "true"!!bool]`,
		"none":  `[]`,
		"enc":   `"!enc:v1:aes-gcm:AAAA"!!str`,
		"lines": `"\ta\nb\n"!!str`,
		"other": `"${region}"!!str`,
		// More digits than a number of a computer has.
		"long": `"99999999999999999999"!!float`,
	}
	for name, tt := range map[string]struct {
		format Format
		src    string
		more   map[string]string
	}{
		"yaml": {FormatYAML, `
variables:
  text: 10.8.0.0/24
  digit: "22"
  int: -5
  frac: 1.10
  exp: 1e3
  on: true
  off: false
  list: [a, 2.50, true]
  none: []
  enc: "!enc:v1:aes-gcm:AAAA"
  lines: "\ta\nb\n"
  other: ${region}
  long: 99999999999999999999
  mode: 0755
  date: 2026-01-02
  yes: yes
  tagged: !!str 123
  base: &base [x]
  alias: *base
metadata: {name: a}
`, map[string]string{
			"mode": `"0755"!!int`,
			// A date counts as a text.
			"date": `"2026-01-02"!!str`,
			"yes":  `"yes"!!str`, "tagged": `"123"!!str`,
			"base": `["x"!!str]`, "alias": `["x"!!str]`,
		}},
		"json": {FormatJSON, `{"metadata": {"name": "a"}, "variables": {"text": "10.8.0.0/24", "digit": "22", "int": -5, "frac": 1.10,
			"exp": 1e3, "on": true, "off": false, "list": ["a", 2.50, true], "none": [], "enc": "!enc:v1:aes-gcm:AAAA",
			"lines": "\ta\nb\n", "other": "${region}", "long": 99999999999999999999}}`, nil},
		"hcl": {FormatHCL, `
metadata {
  name = "a"
}
variables {
  text  = "10.8.0.0/24"
  digit = "22"
  int   = -5
  frac  = 1.10
  exp   = 1e3
  on    = true
  off   = false
  list  = ["a", 2.50, true]
  none  = []
  enc   = "!enc:v1:aes-gcm:AAAA"
  lines = <<EOT
	a
b
EOT
  other  = "${region}"
  long   = 99999999999999999999
  mode   = 0755
  "text2" = "quoted name"
}
`, map[string]string{"mode": `"0755"!!int`, "text2": `"quoted name"!!str`}},
		"hcl attribute": {FormatHCL, `variables = {
  text = "10.8.0.0/24", digit = "22", int = -5, frac = 1.10, exp = 1e3, on = true, off = false, list = ["a", 2.50, true]
  none = [], enc = "!enc:v1:aes-gcm:AAAA", lines = "\ta\nb\n", other = "${region}", long = 99999999999999999999
}`, nil},
		// The decoder of HCL reads a file that begins with { as JSON.
		"json in an hcl file": {FormatHCL, `{"variables": {"text": "10.8.0.0/24", "digit": "22", "int": -5, "frac": 1.10,
			"exp": 1e3, "on": true, "off": false, "list": ["a", 2.50], "none": [], "enc": "!enc:v1:aes-gcm:AAAA",
			"lines": "\ta\nb\n", "other": "${region}", "long": 99999999999999999999}}`, map[string]string{
			// The JSON of this library leaves true and false out of a list,
			// also in the other keys of a plan.
			"list": `["a"!!str "2.50"!!float]`,
		}},
	} {
		t.Run(name, func(t *testing.T) {
			want := maps.Clone(want)
			maps.Copy(want, tt.more)
			got := shownVariables(mustReadVariables(t, tt.format, tt.src))
			if !maps.Equal(got, want) {
				t.Errorf("got\n%v\nwant\n%v", got, want)
			}
		})
	}
}

// The keys of a merge (<<) count as in every mapping of YAML: an own key wins,
// then the first of the merged mappings.
func TestVariablesOf_MergeKeys(t *testing.T) {
	const src = `
inventory: &unused {}
first: &first {a: first, b: first, c: first}
second: &second {<<: {d: inner, e: inner}, b: second, d: second}
variables:
  <<: [*first, *second]
  a: own
`
	got := shownVariables(mustReadVariables(t, FormatYAML, src))
	want := map[string]string{
		"a": `"own"!!str`, "b": `"first"!!str`, "c": `"first"!!str`, "d": `"second"!!str`, "e": `"inner"!!str`,
	}
	if !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	// The block itself can come from a merge.
	got = shownVariables(mustReadVariables(t, FormatYAML, "x: &x {variables: {a: 1}}\n<<: *x\n"))
	if want := map[string]string{"a": `"1"!!int`}; !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestVariablesOf_NoBlock(t *testing.T) {
	for _, tt := range []struct {
		name     string
		format   Format
		src      string
		hasBlock bool
	}{
		{"hcl without a block", FormatHCL, "metadata {\n}\n", false},
		{"hcl with an empty block", FormatHCL, "variables {\n}\n", true},
		{"yaml without a block", FormatYAML, "metadata: {}\n", false},
		{"yaml with an empty block", FormatYAML, "variables: {}\n", true},
		{"yaml with the key only", FormatYAML, "variables:\n", true},
		{"yaml that is no mapping", FormatYAML, "- a\n", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v := mustReadVariables(t, tt.format, tt.src)
			if v == nil || len(v.values) != 0 || (v.values != nil) != tt.hasBlock {
				t.Errorf("got %#v", v)
			}
		})
	}
}

func TestVariablesOf_Errors(t *testing.T) {
	tests := []struct {
		name   string
		format Format
		src    string
		err    []string
	}{
		{"block, hcl", FormatHCL, "variables {\n  a = 1\n  net {\n    x = 1\n  }\n}", []string{"variables.net (line 3): ", "a block"}},
		{"block with a label, hcl", FormatHCL, "variables {\n  net \"x\" {\n  }\n}", []string{"variables.net (line 2): ", "a block"}},
		{"label, hcl", FormatHCL, "variables \"net\" {\n  a = 1\n}", []string{"variables.net (line 1): ", "a block"}},
		{"objects only, json in hcl", FormatHCL, `{"variables": {"net": {"x": 1}, "b": {}}}`, []string{"variables.net: ", "a block"}},
		{"list in a list, hcl", FormatHCL, "variables {\n  net = [\"a\", [\"b\"]]\n}", []string{"variables.net[1]: ", "a list in a list"}},
		{"block in a list, hcl", FormatHCL, "variables {\n  net = [{ a = 1 }]\n}", []string{"variables.net[0]: ", "a block"}},
		{"null, json in hcl", FormatHCL, `{"variables": {"net": null}}`, []string{"variables.net: ", "no value"}},
		{"other variable, hcl", FormatHCL, "variables {\n  net = \"${var.b}\"\n}", []string{"variables.net (line 2): ", "cannot use another variable"}},
		{"other variable in a list, hcl", FormatHCL, "variables {\n  net = [\"a\", \"x${var.b}\"]\n}", []string{"variables.net[1]: ", "cannot use another variable"}},
		{"wrong reference, hcl", FormatHCL, "variables {\n  net = \"${ var.b }\"\n}", []string{"variables.net (line 2): ", "cannot use another variable"}},
		{"escaped, hcl", FormatHCL, "variables {\n  net = \"$${var.b}\"\n}", []string{"variables.net (line 2): ", "cannot use another variable"}},
		{"name, hcl", FormatHCL, "variables {\n  a.b = 1\n}", []string{`"a.b"`, "a letter or _"}},
		{"two blocks, hcl", FormatHCL, "variables {\n  a = 1\n}\nvariables {\n  b = 1\n}", []string{"variables: block given 2 times"}},
		{"text, hcl", FormatHCL, "variables = \"a\"", []string{"variables: expected a block"}},
		{"list, hcl", FormatHCL, "variables = [\"a\"]", []string{"variables: expected a block"}},
		{"name twice, hcl", FormatHCL, "variables {\n  net = 1\n  net = 2\n}", []string{"variables.net: given 2 times (lines 2 and 3)"}},
		{"broken escape, hcl", FormatHCL, "variables {\n  net = \"\\400\"\n}", []string{"variables.net (line 2): "}},

		{"block, yaml", FormatYAML, "variables:\n  a: 1\n  net: {x: 1}\n", []string{"variables.net (line 3): ", "a block"}},
		{"list in a list, yaml", FormatYAML, "variables:\n  net:\n    - a\n    - [b]\n", []string{"variables.net[1] (line 4): ", "a list in a list"}},
		{"alias of a list in a list, yaml", FormatYAML, "variables:\n  a: &a [1]\n  net: [*a]\n", []string{"variables.net[0] (line 3): ", "a list in a list"}},
		{"block in a list, yaml", FormatYAML, "variables:\n  net: [{a: 1}]\n", []string{"variables.net[0] (line 2): ", "a block"}},
		{"null, yaml", FormatYAML, "variables:\n  net:\n", []string{"variables.net (line 2): ", "no value"}},
		{"written null, yaml", FormatYAML, "variables:\n  net: ~\n", []string{"variables.net (line 2): ", "no value"}},
		{"null in a list, yaml", FormatYAML, "variables:\n  net: [a, null]\n", []string{"variables.net[1] (line 2): ", "no value"}},
		{"null, json", FormatJSON, `{"variables": {"net": null}}`, []string{"variables.net (line 1): ", "no value"}},
		{"password that is a tag, yaml", FormatYAML, "variables:\n  net: !!s3cret\n", []string{"variables.net (line 2): the value has the tag of another format"}},
		{"other variable, yaml", FormatYAML, "variables:\n  net: \"x ${var.b}\"\n", []string{"variables.net (line 2): ", "cannot use another variable"}},
		{"name, yaml", FormatYAML, "variables:\n  1a: x\n", []string{`"1a"`, "a letter or _"}},
		{"name with a space, yaml", FormatYAML, "variables:\n  a b: x\n", []string{"variables (line 2): " + notShown, "a letter or _"}},
		{"name that is a list, yaml", FormatYAML, "variables:\n  ? [a]\n  : x\n", []string{"a letter or _"}},
		{"name twice, yaml", FormatYAML, "variables:\n  net: 1\n  net: 2\n", []string{"variables.net: given 2 times (lines 2 and 3)"}},
		{"merge twice, yaml", FormatYAML, "variables:\n  <<: {a: 1}\n  <<: {b: 1}\n", []string{"variables.<<: given 2 times (lines 2 and 3)"}},
		{"text, yaml", FormatYAML, "variables: a\n", []string{"variables (line 1): expected a block"}},
		{"list, yaml", FormatYAML, "variables: [a]\n", []string{"variables (line 1): expected a block"}},
		{"binary, yaml", FormatYAML, "variables:\n  net: !!binary aGk=\n", []string{"variables.net (line 2): ", "!!binary"}},
		{"no number, yaml", FormatYAML, "variables:\n  net: !!int abc\n", []string{"variables.net (line 2): ", "!!int"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, err := readVariables(t, tt.format, tt.src)
			if err == nil {
				t.Fatalf("got %v, want an error with %q", shownVariables(v), tt.err)
			}
			for _, part := range tt.err {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("the error %q does not have %q", err, part)
				}
			}
		})
	}
}

// A block that contains itself ends as a block, not in a loop.
func TestVariablesOf_OwnAnchor(t *testing.T) {
	for _, src := range []string{
		"variables: &v {a: *v}\n",
		"variables: &v {<<: *v, a: [*v]}\n",
	} {
		if _, err := readVariables(t, FormatYAML, src); err == nil || !strings.Contains(err.Error(), "variables.a") {
			t.Errorf("%s: %v", src, err)
		}
	}
}

// The values are not in any error: one of them can be a password.
func TestVariables_ErrorsShowNoValue(t *testing.T) {
	const secret = "hunter2"
	fails := func(what string, err error) {
		t.Helper()
		if err == nil {
			t.Errorf("%s: no error", what)
			return
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("%s: the error shows the value: %v", what, err)
		}
	}

	for format, declared := range map[Format][]string{
		FormatHCL: {
			"variables {\n  pw = \"hunter2 ${var.b}\"\n}",
			"variables {\n  pw = [\"hunter2\", [\"hunter2\"]]\n}",
			"variables {\n  pw = \"hunter2\\400\"\n}",
			"variables {\n  pw {\n    x = \"hunter2\"\n  }\n}",
			"variables = \"hunter2\"",
		},
		FormatYAML: {
			"variables:\n  pw: \"hunter2 ${var.b}\"\n",
			"variables:\n  pw: [hunter2, [hunter2]]\n",
			"variables:\n  pw: !!int hunter2\n",
			"variables:\n  pw: !!binary hunter2\n",
			"variables:\n  pw: !hunter2 x\n",
			"variables:\n  pw: {x: hunter2}\n",
			"variables: hunter2\n",
		},
		FormatJSON: {
			`{"variables": {"pw": ["hunter2", ["hunter2"]]}}`,
			`{"variables": "hunter2"}`,
		},
	} {
		for _, src := range declared {
			_, err := readVariables(t, format, src)
			fails(src, err)
		}
	}

	vars := mustReadVariables(t, FormatYAML, "variables: {pw: hunter2, pws: [hunter2]}")
	for _, text := range []string{
		"${var.other}", "${var.pw} ${var.other}", "${var.pw} ${var.pws}", "${var.pw} ${var.a b}", "${var.pw} ${ var.pw }",
		// What follows a wrong reference is part of a value that is
		// written here.
		"${var.a hunter2", "${var.a\nhunter2}", "${var.a " + strings.Repeat("x", 100) + "hunter2}",
	} {
		_, _, err := vars.replace(text, "key", false)
		fails(text, err)
	}
	_, _, err := vars.replace("${var.pws}", "key", true)
	fails("list in a list", err)
}
