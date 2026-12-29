// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// mustParse parses a plan that has to be right.
func mustParse(t *testing.T, format Format, src string) *DeploymentPlan {
	t.Helper()
	p, err := Parse([]byte(src), format, "")
	if err != nil {
		t.Fatalf("%s: %v", format, err)
	}
	return p
}

// samePlan compares two plans whole, with what is not exported.
func samePlan(t *testing.T, got, want *DeploymentPlan) {
	t.Helper()
	if reflect.DeepEqual(got, want) {
		return
	}
	for _, f := range diffFields(got, want) {
		g, w := reflect.ValueOf(got).Elem().FieldByName(f), reflect.ValueOf(want).Elem().FieldByName(f)
		t.Errorf("%s differs:\n%+v\nwant\n%+v", f, g.Interface(), w.Interface())
	}
	if !t.Failed() {
		t.Errorf("the plans differ in a field that is not exported:\n%+v\nwant\n%+v", got, want)
	}
}

// The same plan with variables and, in withoutVariables, without them. Each
// form of a value is at a place with a type and in the free values of a
// binding.
var withVariables = map[Format]string{
	FormatHCL: `
variables {
  name    = "prod"
  net     = "10.8.0.0/24"
  offices = ["192.0.2.0/24", "198.51.100.0/24"]
  port    = 4222
  ratio   = 1.10
  mode    = 0755
  on      = true
  off     = false
}
metadata {
  name = "${var.name}"
}
network {
  ports {
    http = "${var.port}"
  }
}
tuning {
  apply_sysctl         = "${var.on}"
  apply_firewall_rules = "${var.on}"
  open_ephemeral_ports = "${var.off}"
  firewall {
    cluster_cidrs = ["${var.net}"]
    api_cidrs     = "${var.offices}"
    extra_ports {
      port  = "${var.port}"
      cidrs = ["${var.net}", "10.9.0.0/24"]
    }
  }
}
scripts {
  name   = "setup-${var.name}"
  phase  = "post_install"
  inline = "echo ${var.net} $${var.net} ${region} ${var:-x} $${node.class}"
  env {
    NET  = "${var.net}"
    PORT = "${var.port}"
    MODE = "${var.mode}"
    ALL  = "${var.name}:${var.port}:${var.ratio}:${var.mode}"
  }
}
rigger {
  stack_dir = "stack"
  vars {
    net    = "${var.net}"
    server = "nats.${var.name}.example.com"
  }
  gitops {
    enabled = true
    binding "web" {
      values {
        net     = "${var.net}"
        count   = "${var.port}"
        ratio   = "${var.ratio}"
        on      = "${var.on}"
        offices = "${var.offices}"
        deep {
          text = "${var.name}.example.com"
          list = ["${var.net}", "${var.port}", "$${var.net}"]
          more {
            offices = "${var.offices}"
          }
        }
      }
      forgejo {
        url = "https://git.example.com/web.git"
      }
    }
  }
}
inventory {
  masters {
    host     = "10.8.0.1"
    hostname = "${var.name}-server-1"
    client_settings {
      meta {
        net = "${var.net}"
      }
    }
  }
}
`,
	FormatYAML: `
variables:
  name: prod
  net: 10.8.0.0/24
  offices: [192.0.2.0/24, 198.51.100.0/24]
  port: 4222
  ratio: 1.10
  mode: 0755
  on: true
  off: false
metadata: {name: "${var.name}"}
network: {ports: {http: "${var.port}"}}
tuning:
  apply_sysctl: "${var.on}"
  apply_firewall_rules: "${var.on}"
  open_ephemeral_ports: "${var.off}"
  firewall:
    cluster_cidrs: ["${var.net}"]
    api_cidrs: "${var.offices}"
    extra_ports:
      - port: "${var.port}"
        cidrs: ["${var.net}", 10.9.0.0/24]
scripts:
  - name: setup-${var.name}
    phase: post_install
    inline: echo ${var.net} $${var.net} ${region} ${var:-x} $${node.class}
    env:
      NET: "${var.net}"
      PORT: "${var.port}"
      MODE: "${var.mode}"
      ALL: "${var.name}:${var.port}:${var.ratio}:${var.mode}"
rigger:
  stack_dir: stack
  vars:
    net: "${var.net}"
    server: nats.${var.name}.example.com
  gitops:
    enabled: true
    binding:
      - name: web
        values:
          net: "${var.net}"
          count: "${var.port}"
          ratio: "${var.ratio}"
          on: "${var.on}"
          offices: "${var.offices}"
          deep:
            text: "${var.name}.example.com"
            list: ["${var.net}", "${var.port}", "$${var.net}"]
            more: {offices: "${var.offices}"}
        forgejo: {url: https://git.example.com/web.git}
inventory:
  masters:
    - host: 10.8.0.1
      hostname: "${var.name}-server-1"
      client_settings: {meta: {net: "${var.net}"}}
`,
	// JSON has no 0755.
	FormatJSON: `{
"variables": {"name": "prod", "net": "10.8.0.0/24", "offices": ["192.0.2.0/24", "198.51.100.0/24"], "port": 4222, "ratio": 1.10,
  "mode": "0755", "on": true, "off": false},
"metadata": {"name": "${var.name}"},
"network": {"ports": {"http": "${var.port}"}},
"tuning": {"apply_sysctl": "${var.on}", "apply_firewall_rules": "${var.on}", "open_ephemeral_ports": "${var.off}",
  "firewall": {"cluster_cidrs": ["${var.net}"], "api_cidrs": "${var.offices}",
    "extra_ports": [{"port": "${var.port}", "cidrs": ["${var.net}", "10.9.0.0\/24"]}]}},
"scripts": [{"name": "setup-${var.name}", "phase": "post_install",
  "inline": "echo ${var.net} $${var.net} ${region} ${var:-x} $${node.class}",
  "env": {"NET": "${var.net}", "PORT": "${var.port}", "MODE": "${var.mode}", "ALL": "${var.name}:${var.port}:${var.ratio}:${var.mode}"}}],
"rigger": {"stack_dir": "stack", "vars": {"net": "${var.net}", "server": "nats.${var.name}.example.com"},
  "gitops": {"enabled": true, "binding": [{"name": "web", "values": {
    "net": "${var.net}", "count": "${var.port}", "ratio": "${var.ratio}", "on": "${var.on}", "offices": "${var.offices}",
    "deep": {"text": "${var.name}.example.com", "list": ["${var.net}", "${var.port}", "$${var.net}"], "more": {"offices": "${var.offices}"}}},
    "forgejo": {"url": "https://git.example.com/web.git"}}]}},
"inventory": {"masters": [{"host": "10.8.0.1", "hostname": "${var.name}-server-1", "client_settings": {"meta": {"net": "${var.net}"}}}]}
}`,
}

const withoutVariables = `
metadata: {name: prod}
network: {ports: {http: 4222}}
tuning:
  apply_sysctl: true
  apply_firewall_rules: true
  open_ephemeral_ports: false
  firewall:
    cluster_cidrs: [10.8.0.0/24]
    api_cidrs: [192.0.2.0/24, 198.51.100.0/24]
    extra_ports:
      - port: "4222"
        cidrs: [10.8.0.0/24, 10.9.0.0/24]
scripts:
  - name: setup-prod
    phase: post_install
    inline: echo 10.8.0.0/24 ${var.net} ${region} ${var:-x} $${node.class}
    env: {NET: 10.8.0.0/24, PORT: "4222", MODE: "0755", ALL: "prod:4222:1.10:0755"}
rigger:
  stack_dir: stack
  vars: {net: 10.8.0.0/24, server: nats.prod.example.com}
  gitops:
    enabled: true
    binding:
      - name: web
        values:
          net: 10.8.0.0/24
          count: 4222
          ratio: 1.10
          on: true
          offices: [192.0.2.0/24, 198.51.100.0/24]
          deep:
            text: prod.example.com
            list: [10.8.0.0/24, 4222, "${var.net}"]
            more: {offices: [192.0.2.0/24, 198.51.100.0/24]}
        forgejo: {url: https://git.example.com/web.git}
inventory:
  masters:
    - host: 10.8.0.1
      hostname: prod-server-1
      client_settings: {meta: {net: 10.8.0.0/24}}
`

func TestParse_Variables(t *testing.T) {
	// The text $${var.net} stays in a plan without a block too: it is the
	// one way to write it.
	want := mustParse(t, FormatYAML, strings.NewReplacer(" ${var.net}", " $${var.net}", `"${var.net}"`, `"$${var.net}"`).Replace(withoutVariables))
	if got := want.Scripts[0].Inline; got != "echo 10.8.0.0/24 ${var.net} ${region} ${var:-x} $${node.class}" {
		t.Fatalf("inline is %q", got)
	}
	if want.Rigger.GitOps.Binding[0].Values["count"] != 4222 {
		t.Fatalf("values are %#v", want.Rigger.GitOps.Binding[0].Values)
	}
	for format, src := range withVariables {
		t.Run(string(format), func(t *testing.T) {
			samePlan(t, mustParse(t, format, src), want)
		})
	}

	// The decoder of HCL reads a file that begins with { as JSON.
	t.Run("json in an hcl file", func(t *testing.T) {
		samePlan(t, mustParse(t, FormatHCL, strings.ReplaceAll(withVariables[FormatJSON], `\/`, "/")), want)
	})
}

// contentHead is a plan with a variable that nothing may put into a text of
// another language.
const contentHead = `
variables {
  x = "wrong"
}
inventory {
  masters {
    host = "10.0.0.1"
    server_settings {
      %s
    }
    client_settings {
      %s
    }
  }
}
rigger {
  %s
}
security {
  acl {
    enabled = true
    policies {
      name = "p"
      %s
    }
  }
}
`

func TestParse_VariablesContentKeys(t *testing.T) {
	const (
		extra = "a = \"${var.x}\"\n"
		stack = "module \"m\" {\n  source = \"global/m\"\n  a      = \"${var.x}\"\n  b      = \"${ var.y }\"\n  c      = \"$${var.x}\"\n}\n"
		rules = "node_pool \"p\" {\n  policy = \"${var.x}\"\n}\n"
	)
	block := func(key, body string) string { return key + " {\n" + body + "}" }
	heredoc := func(key, body string) string { return key + " = <<EOT\n" + body + "EOT" }
	indent := func(s string) string {
		return "        " + strings.ReplaceAll(strings.TrimSuffix(s, "\n"), "\n", "\n        ") + "\n"
	}

	for name, tt := range map[string]struct {
		format Format
		src    string
	}{
		"hcl blocks": {FormatHCL, fmt.Sprintf(contentHead,
			block("extra", extra), block("extra", extra), block("stack", stack), block("rules", rules))},
		"hcl texts": {FormatHCL, fmt.Sprintf(contentHead,
			heredoc("extra", extra), heredoc("extra", extra), heredoc("stack", stack), heredoc("rules", rules))},
		"yaml": {FormatYAML, "variables: {x: wrong}\n" +
			"inventory:\n  masters:\n    - host: 10.0.0.1\n      server_settings:\n       extra: |\n" + indent(extra) +
			"      client_settings:\n       extra: |\n" + indent(extra) +
			"rigger:\n  stack: |\n" + indent(stack) +
			"security:\n  acl:\n    enabled: true\n    policies:\n    - name: p\n      rules: |\n" + indent(rules)},
	} {
		t.Run(name, func(t *testing.T) {
			p := mustParse(t, tt.format, tt.src)
			m := p.Inventory.Masters[0]
			for _, c := range []struct{ key, got, want string }{
				{"server_settings.extra", m.ServerSettings.Extra, extra},
				{"client_settings.extra", m.ClientSettings.Extra, extra},
				{"rigger.stack", p.Rigger.Stack, stack},
				{"rules", p.Security.ACL.Policies[0].Rules, rules},
			} {
				if c.got != c.want {
					t.Errorf("%s is %q, want %q", c.key, c.got, c.want)
				}
			}
		})
	}
}

// A text of another language and an ordinary one can be the same anchor: only
// the ordinary one changes, wherever the anchor is.
func TestParse_VariablesContentKeysAnchor(t *testing.T) {
	const master = "inventory:\n  masters:\n    - host: 10.0.0.1\n      server_settings: {extra: %s}\n"
	const script = "scripts:\n  - {name: a, phase: post_install, inline: %s}\n"
	const vars = "variables: {x: one}\n"
	for name, src := range map[string]string{
		"anchor at the content key": vars + fmt.Sprintf(master, `&t "a = ${var.x}"`) + fmt.Sprintf(script, "*t"),
		"alias at the content key":  vars + fmt.Sprintf(script, `&t "a = ${var.x}"`) + fmt.Sprintf(master, "*t"),
	} {
		t.Run(name, func(t *testing.T) {
			p := mustParse(t, FormatYAML, src)
			if got := p.Inventory.Masters[0].ServerSettings.Extra; got != "a = ${var.x}" {
				t.Errorf("extra is %q", got)
			}
			if got := p.Scripts[0].Inline; got != "a = one" {
				t.Errorf("inline is %q", got)
			}
		})
	}
}

// The same for a mapping with the key extra: in the settings of an agent it is
// a text of another language, and in the environment of a script a name.
func TestParse_VariablesAnchorOfTwoTypes(t *testing.T) {
	const master = "inventory: {masters: [{host: 10.0.0.1, server_settings: %s}]}\n"
	const script = "scripts: [{name: a, phase: post_install, inline: \"true\", env: %s}]\n"
	const vars, anchor = "variables: {x: one}\n", `&m {extra: "a = ${var.x}"}`
	for name, src := range map[string]string{
		"settings first": vars + fmt.Sprintf(master, anchor) + fmt.Sprintf(script, "*m"),
		"script first":   vars + fmt.Sprintf(script, anchor) + fmt.Sprintf(master, "*m"),
	} {
		t.Run(name, func(t *testing.T) {
			p := mustParse(t, FormatYAML, src)
			if got := p.Inventory.Masters[0].ServerSettings.Extra; got != "a = ${var.x}" {
				t.Errorf("extra is %q", got)
			}
			if got := p.Scripts[0].Env["extra"]; got != "a = one" {
				t.Errorf("the environment has %q", got)
			}
		})
	}
}

// A block that is given many times in the free values of a binding is a list of
// blocks, which the shaper gets in a form of its own.
func TestParse_VariablesRepeatedFreeBlocks(t *testing.T) {
	const block = "      b {\n        c = %q\n        l = [%q]\n      }\n"
	src := func(vars, value string) string {
		return vars + planHeadHCL + "gitops {\n  enabled = true\n  binding \"w\" {\n    forgejo {\n      url = \"https://git.example.com/w.git\"\n    }\n    values {\n" +
			strings.Repeat(fmt.Sprintf(block, value, value), 2) + "    }\n  }\n}\n"
	}
	got := mustParse(t, FormatHCL, src("variables {\n  x = \"one\"\n}\n", "${var.x}"))
	samePlan(t, got, mustParse(t, FormatHCL, src("", "one")))
	item := map[string]any{"c": "one", "l": []any{"one"}}
	if b := got.GitOps.Binding[0].Values["b"]; !reflect.DeepEqual(b, []any{item, item}) {
		t.Errorf("the values are %#v", b)
	}
}

func TestParse_VariablesAnchors(t *testing.T) {
	const head = "variables: {x: one, l: [a, b], net: &net 10.8.0.0/24}\n" + keysPlanHead
	values := func(body string) string {
		return head + "gitops:\n  enabled: true\n  bindings:\n    - name: w\n      forgejo: {url: https://git.example.com/w.git}\n      values:\n" + body
	}
	tests := []struct {
		name, src, same string // same is the plan without variables
	}{
		{"value behind an alias", head + "node_pools:\n  - {name: p1, description: &d \"${var.x}\"}\n  - {name: p2, description: *d}\n",
			keysPlanHead + "node_pools:\n  - {name: p1, description: one}\n  - {name: p2, description: one}\n"},
		{"mapping behind an alias", head + "node_pools:\n  - &p {name: \"${var.x}\"}\nnamespaces: [*p]\n",
			keysPlanHead + "node_pools:\n  - {name: one}\nnamespaces: [{name: one}]\n"},
		{"merge", head + "node_pools:\n  - &p {name: p1, description: \"${var.x}\"}\n  - {<<: *p, name: p2}\n",
			keysPlanHead + "node_pools:\n  - {name: p1, description: one}\n  - {name: p2, description: one}\n"},
		{"merge of a list", head + "node_pools:\n  - &p {name: p1}\n  - &q {name: p2, description: \"${var.x}\"}\n  - {<<: [*p, *q], name: p3}\n  - {name: p4, <<: {description: \"${var.x}\"}}\n",
			keysPlanHead + "node_pools:\n  - {name: p1}\n  - {name: p2, description: one}\n  - {name: p3, description: one}\n  - {name: p4, description: one}\n"},
		{"anchor in the variables", head + "tuning: {apply_firewall_rules: true, firewall: {cluster_cidrs: [*net, \"${var.net}\"]}}\n",
			keysPlanHead + "tuning: {apply_firewall_rules: true, firewall: {cluster_cidrs: [10.8.0.0/24, 10.8.0.0/24]}}\n"},
		{"free values", values("        a: &a {k: \"${var.x}\", l: [\"${var.x}\", 1]}\n        b: *a\n        c: {<<: *a, k: own}\n"),
			strings.TrimPrefix(values("        a: {k: one, l: [one, 1]}\n        b: {k: one, l: [one, 1]}\n        c: {k: own, l: [one, 1]}\n"), "variables: {x: one, l: [a, b], net: &net 10.8.0.0/24}\n")},
		{"plan merged from an anchor", "variables: {x: one, l: [a]}\n" + keysPlanHead + "<<: {metadata: {name: \"${var.x}\"}}\n",
			keysPlanHead + "metadata: {name: one}\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mustParse(t, FormatYAML, tt.src)
			got.unusedVariables = nil // not each variable is used in each case
			samePlan(t, got, mustParse(t, FormatYAML, tt.same))
		})
	}

	// The same anchor in place of a list and in a list.
	_, err := Parse([]byte(values("        a: &a \"${var.l}\"\n        b: [*a]\n")), FormatYAML, "")
	if err == nil || !strings.Contains(err.Error(), `gitops.bindings[0].values.b[0]`) || !strings.Contains(err.Error(), "in place of the whole list") {
		t.Errorf("a list in a list by an alias: %v", err)
	}
}

// An anchor that contains itself is an error, and one that is used a million
// times is the error of the decoder. Neither is a loop or a long run.
func TestParse_VariablesAnchorsEnd(t *testing.T) {
	head := "variables: {x: one}\n" + keysPlanHead +
		"gitops:\n  enabled: true\n  bindings:\n    - name: w\n      forgejo: {url: https://git.example.com/w.git}\n      values:\n"

	var many strings.Builder
	many.WriteString("        a0: &a0 [\"${var.x}\", \"${var.x}\"]\n")
	for i := 1; i <= 60; i++ {
		fmt.Fprintf(&many, "        a%d: &a%d [*a%d, *a%d]\n", i, i, i-1, i-1)
	}

	for name, tt := range map[string]struct{ body, err string }{
		"list in itself":       {"        a: &a [\"${var.x}\", *a]\n", "contains itself"},
		"mapping in itself":    {"        a: &a {k: \"${var.x}\", b: *a}\n", "contains itself"},
		"merged in itself":     {"        a: &a {k: \"${var.x}\", <<: *a}\n", "contains itself"},
		"used a million times": {many.String(), "excessive aliasing"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(head+tt.body), FormatYAML, "")
			if err == nil || !strings.Contains(err.Error(), tt.err) {
				t.Errorf("got %v, want %q", err, tt.err)
			}
		})
	}
}

// The names of keys and the labels of blocks are not replaced.
func TestParse_VariablesInKeys(t *testing.T) {
	const vars = "variables {\n  x = \"one\"\n}\n" + "inventory {\n  masters {\n    host = \"10.0.0.1\"\n  }\n}\n"
	for format, src := range map[Format]string{
		FormatHCL:  vars + "scripts {\n  name = \"a\"\n  phase = \"post_install\"\n  inline = \"true\"\n  env {\n    \"${var.x}\" = \"${var.x}\"\n  }\n}\n",
		FormatYAML: "variables: {x: one}\n" + keysPlanHead + "scripts:\n  - {name: a, phase: post_install, inline: \"true\", env: {\"${var.x}\": \"${var.x}\"}}\n",
	} {
		p, err := parseUnchecked(src, format)
		if err != nil {
			t.Errorf("%s: %v", format, err)
			continue
		}
		if got := p.Scripts[0].Env; !reflect.DeepEqual(got, map[string]string{"${var.x}": "one"}) {
			t.Errorf("%s: env is %q", format, got)
		}
	}

	binding := func(head string) (string, error) {
		p, err := parseUnchecked(vars+"gitops {\n  enabled = true\n  "+head+"\n    forgejo {\n      url = \"https://git.example.com/w.git\"\n    }\n  }\n}\n", FormatHCL)
		if err != nil {
			return "", err
		}
		return p.GitOps.Binding[0].Name, nil
	}
	if got, err := binding("binding \"${var.x}\" {"); err != nil || got != "${var.x}" {
		t.Errorf("a label became %q, %v", got, err)
	}
	if got, err := binding("binding \"\\tx\\ny\" {"); err != nil || got != "\tx\ny" {
		t.Errorf("a label of two lines became %q, %v", got, err)
	}
	if got, err := binding("binding {\n    name = \"${var.x}\""); err != nil || got != "one" {
		t.Errorf("the key name is %q, %v", got, err)
	}
}

// parseUnchecked reads a plan without its rules, which would refuse a name.
func parseUnchecked(src string, format Format) (*DeploymentPlan, error) {
	p := &DeploymentPlan{}
	if format == FormatHCL {
		return p, decodeHCL([]byte(src), "", p)
	}
	return p, decodePlanYAML([]byte(src), p)
}

// A value that does not fit its key is an error with the key and the variable,
// and without the value, which the decoder would show.
func TestParse_VariablesWrongType(t *testing.T) {
	const vars = `variables: {text: hunter2, yes: "yes", num: 87654321, big: 87654321876543218765, on: true, list: [hunter2, 87654321]}` + "\n"
	const varsHCL = "variables {\n  text = \"hunter2\"\n  yes = \"yes\"\n  num = 87654321\n  big = 87654321876543218765\n  on = true\n  list = [\"hunter2\", 87654321]\n}\n"
	tests := []struct {
		name      string
		yaml, hcl string // the plan after the variables, without a master
		at        string
		err       []string
	}{
		{"text for a number", `network: {ports: {http: "${var.text}"}}`, "network {\n  ports {\n    http = \"${var.text}\"\n  }\n}",
			"network.ports.http", []string{`"text"`, "a text", "takes a number"}},
		{"longer text for a number", `network: {ports: {http: "4${var.num}"}}`, "network {\n  ports {\n    http = \"4${var.num}\"\n  }\n}",
			"network.ports.http", []string{`"${var.num}"`, "a longer text", "takes a number"}},
		{"escaped text for a number", `network: {ports: {http: "$${var.x}${var.num}"}}`, "network {\n  ports {\n    http = \"$${var.x}${var.num}\"\n  }\n}",
			"network.ports.http", []string{`"${var.num}"`, "a longer text", "takes a number"}},
		{"true for a number", `network: {ports: {http: "${var.on}"}}`, "network {\n  ports {\n    http = \"${var.on}\"\n  }\n}",
			"network.ports.http", []string{`"on"`, "true or false", "takes a number"}},
		{"list for a number", `network: {ports: {http: "${var.list}"}}`, "network {\n  ports {\n    http = \"${var.list}\"\n  }\n}",
			"network.ports.http", []string{`"list"`, "a list", "takes a number"}},
		{"number that is too big", `network: {ports: {http: "${var.big}"}}`, "network {\n  ports {\n    http = \"${var.big}\"\n  }\n}",
			"network.ports.http", []string{`"big"`, "out of the range"}},
		{"text for a boolean", `tuning: {apply_sysctl: "${var.text}"}`, "tuning {\n  apply_sysctl = \"${var.text}\"\n}",
			"tuning.apply_sysctl", []string{`"text"`, "a text", "takes true or false"}},
		{"number for a boolean", `tuning: {apply_sysctl: "${var.num}"}`, "tuning {\n  apply_sysctl = \"${var.num}\"\n}",
			"tuning.apply_sysctl", []string{`"num"`, "a number", "takes true or false"}},
		// YAML reads yes as true there, HCL does not.
		{"yes for a boolean", "", "tuning {\n  apply_sysctl = \"${var.yes}\"\n}",
			"tuning.apply_sysctl", []string{`"yes"`, "a text", "takes true or false"}},
		{"text for a list", `tuning: {firewall: {cluster_cidrs: "${var.text}"}}`, "tuning {\n  firewall {\n    cluster_cidrs = \"${var.text}\"\n  }\n}",
			"tuning.firewall.cluster_cidrs", []string{`"text"`, "a text", "takes a list of texts", `write ["${var.text}"]`}},
		{"longer text for a list", `tuning: {firewall: {cluster_cidrs: "a${var.text}"}}`, "tuning {\n  firewall {\n    cluster_cidrs = \"a${var.text}\"\n  }\n}",
			"tuning.firewall.cluster_cidrs", []string{`"${var.text}"`, "a longer text", "takes a list of texts"}},
		{"list for a text", `metadata: {name: "${var.list}"}`, "metadata {\n  name = \"${var.list}\"\n}",
			"metadata.name", []string{`"list"`, "a list", "takes a text"}},
		{"text for a block", `tuning: {firewall: "${var.text}"}`, "tuning {\n  firewall = \"${var.text}\"\n}",
			"tuning.firewall", []string{`"text"`, "a text", "takes a block"}},
		{"list for blocks", `scripts: "${var.list}"`, "scripts = \"${var.list}\"",
			"scripts", []string{`"list"`, "a list", "takes a list of blocks"}},
		{"text for a block with rules of its own", `gitops: {bindings: [{name: a, workbook: "${var.text}"}]}`,
			"gitops {\n  bindings {\n    name = \"a\"\n    workbook = \"${var.text}\"\n  }\n}",
			"gitops.bindings[0].workbook", []string{`"text"`, "a text", "takes a block"}},
		{"text for the values of a mapping", `rigger: {vars: "${var.text}"}`, "rigger {\n  vars = \"${var.text}\"\n}",
			"rigger.vars", []string{`"text"`, "a text", "takes a block"}},
		{"list in a list", `tuning: {firewall: {cluster_cidrs: [a, "${var.list}"]}}`, "tuning {\n  firewall {\n    cluster_cidrs = [\"a\", \"${var.list}\"]\n  }\n}",
			"tuning.firewall.cluster_cidrs[1]", []string{`"list"`, `write "${var.list}" in place of the whole list`}},
		{"list in a free list", `gitops: {bindings: [{name: a, values: {b: {c: ["${var.list}"]}}}]}`,
			"gitops {\n  bindings {\n    name = \"a\"\n    values {\n      b {\n        c = [\"${var.list}\"]\n      }\n    }\n  }\n}",
			"gitops.bindings[0].values.b.c[0]", []string{`"list"`, `write "${var.list}" in place of the whole list`}},
		{"unknown name", `metadata: {name: "${var.nobody}"}`, "metadata {\n  name = \"${var.nobody}\"\n}",
			"metadata.name", []string{`no variable "nobody"`, `"big", "list"`}},
		{"unknown name in a mapping", `scripts: [{name: a, env: {K: "${var.nobody}"}}]`, "scripts {\n  name = \"a\"\n  env {\n    K = \"${var.nobody}\"\n  }\n}",
			"scripts[0].env.K", []string{`no variable "nobody"`}},
		{"wrong reference", `metadata: {name: "${var.a b}"}`, "metadata {\n  name = \"${var.a b}\"\n}",
			"metadata.name", []string{`"${var.a b}" is not a reference`}},
	}
	for _, tt := range tests {
		for format, src := range map[Format]string{FormatYAML: tt.yaml, FormatHCL: tt.hcl} {
			if src == "" {
				continue
			}
			t.Run(tt.name+"/"+string(format), func(t *testing.T) {
				at, head := tt.at, varsHCL
				if format == FormatYAML {
					at, head = tt.at+" (line 2)", vars
				}
				_, err := Parse([]byte(head+src), format, "")
				if err == nil {
					t.Fatal("no error")
				}
				for _, part := range append(tt.err, at+": ") {
					if !strings.Contains(err.Error(), part) {
						t.Errorf("the error %q does not have %q", err, part)
					}
				}
				for _, value := range []string{"hunter2", "87654321"} {
					if strings.Contains(err.Error(), value) {
						t.Errorf("the error shows the value: %v", err)
					}
				}
			})
		}
	}
}

// A text with $${ is a text like any other for a key with another type, and a
// value with a tag of its own is no text: a reference in it is not replaced.
func TestParse_VariablesNoReference(t *testing.T) {
	const vars = "variables: {x: 1, text: aGk=}\n" + keysPlanHead
	for src, want := range map[string]string{
		`network: {ports: {http: "$${var.x}"}}`:    "cannot unmarshal",
		`metadata: {name: !!binary "${var.text}"}`: "base64",
	} {
		if _, err := Parse([]byte(vars+src), FormatYAML, ""); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", src, err, want)
		}
	}
	const hcl = "network {\n  ports {\n    http = \"$${var.x}\"\n  }\n}\n"
	if _, err := Parse([]byte(hcl), FormatHCL, ""); err == nil || !strings.Contains(err.Error(), "network.ports.http: expected a number") {
		t.Errorf("hcl: %v", err)
	}
}

// YAML reads the text yes as true where a key is a boolean, and it does so for
// the value of a variable.
func TestParse_VariablesYAMLBoolean(t *testing.T) {
	p := mustParse(t, FormatYAML, "variables: {on: yes, off: \"no\"}\n"+keysPlanHead+"tuning: {apply_sysctl: \"${var.on}\", open_ephemeral_ports: \"${var.off}\"}\n")
	if !p.Tuning.ApplySysctl || p.Tuning.OpenEphemeralPorts {
		t.Errorf("got %+v", p.Tuning)
	}
}

// What the variables block itself can have wrong is an error of the plan.
func TestParse_VariablesWrongBlock(t *testing.T) {
	const master = "inventory {\n  masters {\n    host = \"10.0.0.1\"\n  }\n}\n"
	for name, tt := range map[string]struct {
		format    Format
		src, want string
	}{
		"hcl":             {FormatHCL, master + "variables {\n  a {\n  }\n}\n", "invalid HCL syntax: variables.a (line 7): the value is a block"},
		"hcl, name twice": {FormatHCL, master + "variables {\n  a = 1\n  a = 2\n}\n", "variables.a: given 2 times (lines 7 and 8)"},
		"yaml":            {FormatYAML, keysPlanHead + "variables: {a: {b: 1}}\n", "invalid YAML syntax: variables.a (line 4): the value is a block"},
		"yaml, name twice": {FormatYAML, keysPlanHead + "variables:\n  a: 1\n  a: 2\n",
			"variables.a: given 2 times (lines 5 and 6)"},
		"yaml, block twice": {FormatYAML, keysPlanHead + "variables: {a: 1}\nvariables: {a: 1}\n", `"variables" already defined`},
		"json":              {FormatJSON, `{"inventory": {"masters": [{"host": "10.0.0.1"}]}, "variables": {"a": null}}`, "invalid JSON syntax: variables.a (line 1): the variable has no value"},
		// The value of the tag is not in the error.
		"yaml, form without quotes": {FormatYAML, keysPlanHead + "variables:\n  pw: !enc:v1:aes-gcm:AAAA\n", `variables.pw (line 5): an unquoted value that starts with "!enc:"`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tt.src), tt.format, "")
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want %q", err, tt.want)
			}
		})
	}
}

// An unquoted value that begins with ! is a tag of YAML. The error shows the
// forms that the deployer has, and nothing of another one: it can be a
// password.
func TestParse_UnquotedValueIsNotShown(t *testing.T) {
	for _, value := range []string{"!hunter2", "!hunter2:x"} {
		_, err := Parse([]byte(keysPlanHead+"variables:\n  pw: "+value+"\n"), FormatYAML, "")
		if err == nil || !strings.Contains(err.Error(), "variables.pw (line 5)") || !strings.Contains(err.Error(), "quote the value") {
			t.Errorf("%s: got %v", value, err)
			continue
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("the error shows the value: %v", err)
		}
	}

	// HCL has no such value, and its error is also the one for a reference
	// without quotes.
	for _, src := range []string{
		"variables {\n  pw = hunter2\n}\n",
		"metadata {\n  name = var.hunter2\n}\n",
		"tuning {\n  cidrs = [\"a\", var.hunter2]\n}\n",
	} {
		_, err := Parse([]byte(src), FormatHCL, "")
		if err == nil || !strings.Contains(err.Error(), "At 2:") || !strings.Contains(err.Error(), `a text needs them, also "${var.name}"`) {
			t.Errorf("%s: got %v", src, err)
			continue
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("the error shows the value: %v", err)
		}
	}
	// The other errors of the syntax stay.
	for src, want := range map[string]string{
		"metadata {\n  name = =\n}\n":       "At 2:10: unknown token: ASSIGN",
		"metadata {\n  name = \"a\n}\n":     "At 2:",
		"metadata {\n  name \"a\" = 1\n}\n": "At 2:",
	} {
		if _, err := Parse([]byte(src), FormatHCL, ""); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "without quotes") {
			t.Errorf("%s: got %v, want %q", src, err, want)
		}
	}
}

// A mistyped reference makes a plan that no parser reads, and HCL v1 stops at
// the first block of text, which it never can read. The error names the place
// of the reference and its form, and not a right line of the block.
func TestParse_MistypedReferenceBesideBlock(t *testing.T) {
	const (
		stack = "rigger {\n  stack {\n    module \"a\" {\n      url = module.net.outputs.url\n    }\n  }\n}\n"
		extra = "masters {\n  host = \"10.0.0.1\"\n  server_settings {\n    extra {\n      a = server.b\n    }\n  }\n}\n"
		wrong = "is not a reference to a variable: the form is ${var.name}"
	)
	tests := []struct{ value, want string }{
		{`"${var.x y}"`, `"${var.x y}" ` + wrong},
		{`"${var.}"`, `"${var.}" ` + wrong},
		{`"${var.1x}"`, `"${var.1x}" ` + wrong},
		{`"a ${var.x:-b}"`, `"${var.x" ` + wrong},
		{`"$${var.a b} ${var.x} ${var.x y}"`, `"${var.x y}" ` + wrong},
		{`"${var.x"`, `"${var.x" ` + wrong},
		{`["a", "${var.x y}"]`, `"${var.x y}" ` + wrong},
		{`${var.x}`, `a value without quotes: a text needs them, also "${var.name}"`},
		{`["a", ${var.x y}]`, `a value without quotes: a text needs them, also "${var.name}"`},
	}
	for _, tt := range tests {
		bad := "metadata {\n  name = " + tt.value + "\n}\n"
		for src, line := range map[string]string{bad + stack: "2", stack + bad: "9"} {
			_, err := LoadFromFile(planFile(t, "p.hcl", src))
			if err == nil || !strings.HasPrefix(err.Error(), "invalid HCL syntax: ") || !strings.Contains(err.Error(), "p.hcl:"+line+": "+tt.want) {
				t.Errorf("%s in line %s: %v", tt.value, line, err)
				continue
			}
			if strings.Contains(err.Error(), "At ") {
				t.Errorf("%s in line %s: the error has the place of HCL v1: %v", tt.value, line, err)
			}
			if !strings.Contains(err.Error(), "as HCL2 syntax, which the blocks of text (stack, extra, rules) need: ") || !strings.Contains(err.Error(), "p.hcl:"+line+",") {
				t.Errorf("%s in line %s: the error does not have the reason of HCL2: %v", tt.value, line, err)
			}
		}

		_, err := loadDir(t, map[string]string{"inventory/us-east/a.hcl": extra + "clients {\n  host = " + tt.value + "\n}\n"})
		if err == nil || !strings.Contains(err.Error(), "a.hcl:10: "+tt.want) {
			t.Errorf("%s in a file of the inventory: %v", tt.value, err)
		}
	}

	// The line is the one of the reference, and not the one of the mistake in it.
	_, err := LoadFromFile(planFile(t, "p.hcl", "metadata {\n  name = \"a ${\nvar.x y}\"\n}\n"+stack))
	if err == nil || !strings.Contains(err.Error(), "p.hcl:2: this "+wrong) || !strings.Contains(err.Error(), "p.hcl:3,") {
		t.Errorf("a reference over two lines: %v", err)
	}

	// A text of another language ends with its line.
	_, err = LoadFromFile(planFile(t, "p.hcl", "client_defaults {\n  extra = \"a = 1\"\n  node_class = \"${var.x y}\"\n}\n"+stack))
	if err == nil || !strings.Contains(err.Error(), `p.hcl:3: "${var.x y}" `+wrong) {
		t.Errorf("a reference after a text of another language: %v", err)
	}

	// With two mistakes the first one of the file counts, also where the library
	// names the second one first.
	for _, first := range []string{`"\q"`, `"${HOME:-x}"`, `["a" "b"]`} {
		for _, second := range []string{`"${var.x y}"`, `'a'`} {
			_, err := LoadFromFile(planFile(t, "p.hcl", "network {\n  bind_address = "+first+"\n}\n"+stack+"metadata {\n  name = "+second+"\n}\n"))
			if err == nil || !strings.Contains(err.Error(), "p.hcl:2,") || strings.Contains(err.Error(), "p.hcl:12") {
				t.Errorf("%s before %s: %v", first, second, err)
			}
		}
	}
}

// A mistake is named at its own line. The references after it are right, and
// so are the ones of a stack, whose language has other forms.
func TestParse_MistakeNamesItsLine(t *testing.T) {
	const (
		head = "variables {\n  net = \"a\"\n}\n"
		tail = "inventory {\n  masters {\n    host = \"${var.net}\"\n  }\n}\n"
	)
	line := func(value string) string { return head + "metadata {\n  name = " + value + "\n}\n" + tail } // line 5
	inStack := func(text string) string {
		return head + "rigger {\n  stack {\n    a = " + text + "\n  }\n}\n" + tail // line 6
	}
	tests := []struct {
		name, src, at string
		reason        string
	}{
		{"no quote at the end", line(`"x`), "5", "literal not terminated"},
		{"no quote at the beginning", line(`x"`), "5", ""},
		{"no quote after a reference", line(`"${var.net}`), "5", "literal not terminated"},
		{"no quote before a reference", line(`${var.net}"`), "5", "without quotes"},
		{"no quote in a list", line(`["x, "${var.net}"]`), "5", ""},
		{"no quote in a map", line(`{ a = "x, b = "${var.net}" }`), "5", ""},
		{"no end of another ${", line(`"${x"`), "5", "Unclosed template interpolation"},
		{"no end of the block", head + "metadata {\n  name = \"x\"\n" + tail, "4", "Unclosed configuration block"},
		{"no quote in a stack", inStack(`"x`), "6", "Invalid multi-line string"},
		{"escape beside a reference with spaces", inStack(`"${ var.host } \q"`), "6", "Invalid escape sequence"},
		{"escape beside an index", inStack(`"${var.ports[0]} \q"`), "6", "Invalid escape sequence"},
		{"escape beside a longer name", inStack(`"${var.net.name} \q"`), "6", "Invalid escape sequence"},
		{"escape before a reference", inStack(`"\q ${var.net.name}"`), "6", "Invalid escape sequence"},
		{"second value", inStack(`"${ var.host }" "${var.ports[0]}"`), "6", "Missing newline after argument"},
		{"operator beside a reference", inStack(`"${var.net.name}" & 1`), "6", "Unsupported operator"},
		{"operator in a reference", inStack(`"${var.net.name + }"`), "6", "Invalid expression"},
		{"two names in a reference", inStack(`"${var.net name}"`), "6", "Extra characters after interpolation"},
		{"reference without quotes", inStack(`${var.net}`), "6", "Invalid character"},
		{"operator in a block of a stack", head + "rigger {\n  stack {\n    a \"b\" {\n      c = \"${var.net.name + }\"\n      d = e.f\n    }\n  }\n}\n" + tail,
			"7", "Invalid expression"},
		{"operator in a stack that is a text", head + "client_defaults {\n  extra = \"${var.net.name + }\"\n}\n" + inStack("b.c")[len(head):],
			"5", "Invalid expression"},
		{"start of another reference", line(`"${x${var.net}"`), "5", "Invalid character"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := LoadFromFile(planFile(t, "p.hcl", tt.src))
			if err == nil {
				t.Fatal("no error")
			}
			if !strings.Contains(err.Error(), "p.hcl:"+tt.at+",") || !strings.Contains(err.Error(), tt.reason) {
				t.Errorf("the error %q does not have line %s and %q", err, tt.at, tt.reason)
			}
			for _, m := range regexp.MustCompile(`p\.hcl:(\d+)`).FindAllStringSubmatch(err.Error(), -1) {
				if m[1] != tt.at {
					t.Errorf("the error names line %s, and the mistake is in line %s: %v", m[1], tt.at, err)
				}
			}
			if strings.Contains(err.Error(), "is not a reference") {
				t.Errorf("the error is about a reference: %v", err)
			}
			if (strings.Contains(tt.src, "stack") || strings.Contains(tt.name, "start of")) && strings.Contains(err.Error(), "without quotes") {
				t.Errorf("the error has the advice for a value of the plan: %v", err)
			}
		})
	}

	// The same mistake far before the reference.
	_, err := LoadFromFile(planFile(t, "p.hcl", head+"metadata {\n  name = \"x\n}\n"+strings.Repeat("# a\n", 60)+tail))
	if err == nil || !strings.Contains(err.Error(), "At 5:") || !strings.Contains(err.Error(), "p.hcl:5,") {
		t.Errorf("far before a reference: %v", err)
	}
}

// The error of a broken reference shows the reference and nothing that is beside
// it: there it is another text of the file, which can be a secret.
func TestParse_BrokenReferenceShowsNoSecret(t *testing.T) {
	const (
		secret = "hunter2"
		env    = "scripts: [{name: a, phase: post_install, inline: b, env: {U: %s, P: \"hunter2\"}}]\n"
		envHCL = "scripts {\n  name = \"a\"\n  phase = \"post_install\"\n  inline = \"b\"\n  env = { U = %s, P = \"hunter2\" }\n}\n"
		json   = `{"inventory": {"masters": [{"host": "10.0.0.1"}]}, "scripts": [{"name": "a", "phase": "post_install", "inline": "b", "env": {"U": %s, "P": "hunter2"}}]}`
	)
	references := []string{
		// The } is missing, and one comes later.
		`"${var.app"`, `"${var.app hunter2"`, `"${var.app -p hunter2 | awk '{print}'"`, `"${ var.app hunter2\"`,
		// The quote is missing, or one is there too much.
		`"${var.app}`, `${var.app}"`, `${var.app`, `"${var.app\"}"`, `"${var.app"}"`,
		// Another form of a reference, with a text after it.
		`"${var.app:-hunter2}"`, `"${var.app,hunter2}"`, `"${var.app/hunter2}"`, `"${var.app='hunter2'}"`, `"${var.app@hunter2}"`,
		`"${var.a b} hunter2"`, `"${var.} hunter2"`, `"${var.1x} hunter2 }"`, `"hunter2 ${var.a b}"`, `"${var.a b}hunter2}"`,
	}
	for _, ref := range references {
		for name, src := range map[string]struct {
			format Format
			src    string
		}{
			"hcl":             {FormatHCL, planHeadHCL + fmt.Sprintf(envHCL, ref)},
			"hcl and a stack": {FormatHCL, planHeadHCL + "rigger {\n  stack {\n    a = b.c\n  }\n}\n" + fmt.Sprintf(envHCL, ref)},
			"yaml":            {FormatYAML, keysPlanHead + fmt.Sprintf(env, ref)},
			"json":            {FormatJSON, fmt.Sprintf(json, ref)},
		} {
			_, err := Parse([]byte(src.src), src.format, "")
			if err != nil && strings.Contains(err.Error(), secret) {
				t.Errorf("%s: %s shows the secret: %v", name, ref, err)
			}
		}
	}
}

// Another mistake beside a block of text has the reason of HCL2 first, and no
// advice for the right line of the block. A place that both parsers find has it.
func TestParse_MistakeBesideBlock(t *testing.T) {
	const stack = "rigger {\n  stack {\n    module \"a\" {\n      url = module.net.outputs.url\n    }\n  }\n}\n"
	tests := []struct {
		name, src string
		has       []string // in this order
		hasNo     string
	}{
		{
			"after the block", stack + "metadata {\n  name = \"a\" \"b\"\n}\n",
			[]string{"need: ", "p.hcl:9,", "as HCL v1 syntax: At 4:13: unknown token: IDENT"}, "without quotes",
		},
		{
			"before the block", "metadata {\n  name = \"${HOME:-x}\"\n}\n" + stack,
			[]string{"need: ", "p.hcl:2,", "as HCL v1 syntax: At 7:13: unknown token: IDENT"}, "without quotes",
		},
		{
			"found by both", "metadata {\n  name = hunter2 x\n}\n" + stack,
			[]string{"syntax: At 2:10: a value without quotes", "p.hcl:2,"}, "hunter2",
		},
		{
			"of JSON, whose parser has no line", `{"variables": {"a": [null]}}`,
			[]string{"syntax: unexpected token while parsing list", "need: ", "p.hcl:1,"}, "as HCL v1 syntax",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := LoadFromFile(planFile(t, "p.hcl", tt.src))
			if err == nil {
				t.Fatal("no error")
			}
			rest := err.Error()
			for _, want := range tt.has {
				_, after, ok := strings.Cut(rest, want)
				if !ok {
					t.Fatalf("the error %q does not have %q in its place", err, want)
				}
				rest = after
			}
			if strings.Contains(err.Error(), tt.hasNo) {
				t.Errorf("the error %q has %q", err, tt.hasNo)
			}
		})
	}
}

// DecodeInto reads files whose var. is another one, such as the manifests of a
// workbook: every text stays as it is.
func TestDecodeInto_NoVariables(t *testing.T) {
	const right, escaped, wrong = "${var.x}", "$${var.x}", "${ var.a b }"
	for format, src := range map[Format]string{
		FormatHCL:  fmt.Sprintf("name = %q\nnotes {\n  text = %q\n}\nnotes {\n  text = %q\n}\nbinding {\n  values {\n    a = %q\n  }\n}\n", right, escaped, wrong, right),
		FormatYAML: fmt.Sprintf("name: %q\nnotes: [{text: %q}, {text: %q}]\nbinding: {values: {a: %q}}\n", right, escaped, wrong, right),
		FormatJSON: fmt.Sprintf(`{"name": %q, "notes": [{"text": %q}, {"text": %q}], "binding": {"values": {"a": %q}}}`, right, escaped, wrong, right),
	} {
		t.Run(string(format), func(t *testing.T) {
			var got decodeTarget
			if err := DecodeInto([]byte(src), format, &got); err != nil {
				t.Fatal(err)
			}
			want := decodeTarget{Name: right, Notes: []decodeSubItem{{escaped}, {wrong}}, Binding: &GitOpsBinding{Values: map[string]any{"a": right}}}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got %+v, want %+v", got, want)
			}

			var target decodeTarget
			block := map[Format]string{FormatHCL: "variables {\n  x = 1\n}\n", FormatYAML: "variables: {x: 1}\n", FormatJSON: `{"variables": {"x": 1}}`}[format]
			if err := DecodeInto([]byte(block), format, &target); err == nil || !strings.Contains(err.Error(), `unknown key "variables"`) {
				t.Errorf("a file that is no plan has variables: %v", err)
			}
			if format != FormatHCL {
				return
			}
			if err := DecodeInto([]byte("name = var.x\n"), format, &target); err == nil || strings.Contains(err.Error(), "${var.name}") {
				t.Errorf("a hint about references that the file cannot have: %v", err)
			}
		})
	}
}

// One mapping can be at two places, where only one of them takes variables. The
// value for the one is not in the other, also behind an alias in the mapping.
func TestParse_VariablesOfSharedAlias(t *testing.T) {
	p, err := parseUnchecked("variables: {x: one}\n"+keysPlanHead+"metadata: {name: &t \"a-${var.x}\"}\n"+
		"client_defaults: &m {extra: *t}\nscripts: [{name: a, phase: post_install, inline: b, env: *m}]\n", FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	if p.Metadata.Name != "a-one" || p.Scripts[0].Env["extra"] != "a-one" {
		t.Errorf("name %q, env %q", p.Metadata.Name, p.Scripts[0].Env)
	}
	if p.ClientDefaults.Extra != "a-${var.x}" {
		t.Errorf("a block of text has the value of a variable: %q", p.ClientDefaults.Extra)
	}
}
