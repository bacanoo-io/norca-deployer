// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// sameLoaded compares two plans of different files: where the files are, and
// what is in them, is not the same.
func sameLoaded(t *testing.T, got, want *DeploymentPlan) {
	t.Helper()
	g, w := *got, *want
	g.baseDir, w.baseDir = "", ""
	g.sources, w.sources = planSources{}, planSources{}
	samePlan(t, &g, &w)
}

// The plan and the files of an inventory directory, for each format of the
// files. The values are in variables of the plan.
var inventoryWithVariables = map[Format]map[string]string{
	FormatYAML: {
		"us-east/cluster.hcl": `
variables {
  region  = "us-east"
  dir     = "../inventory"
  user    = "deploy"
  key     = "keys/id"
  cert    = "certs/id"
  agent   = true
  net     = "10.8.0.0/24"
  port    = 2222
  drivers = ["exec", "docker"]
  become  = true
}
metadata {
  region = "${var.region}"
}
inventory {
  dir = "${var.dir}"
}
`,
		"inventory/defaults.yaml": `
node: {connection: {ssh_user: "${var.user}", ssh_key_path: "${var.key}", ssh_certificate_path: "${var.cert}", ssh_agent: "${var.agent}", become: "${var.become}"}}
clients: {client_settings: {drivers: "${var.drivers}", meta: {text: "$${var.net} ${region}"}}}
`,
		"inventory/us-east/defaults.yaml": `
clients: {connection: {ssh_key_path: "${var.key}", ssh_certificate_path: "${var.cert}"}, client_settings: {meta: {net: "${var.net}"}}}
`,
		"inventory/us-east/a.yaml": `
masters: [{host: 10.8.0.1, hostname: "${var.region}-s1", connection: {ssh_port: "${var.port}"}}]
clients: [{host: 10.8.0.2, hostname: "${var.region}-c1", client_settings: {meta: {port: "${var.port}"}, extra: "a = \"${var.net}\""}}]
decommission: [{hostname: "${var.region}-c9"}]
`,
	},
	FormatHCL: {
		"us-east/cluster.yaml": `
variables: {region: us-east, dir: ../inventory, user: deploy, key: keys/id, cert: certs/id, agent: true, net: 10.8.0.0/24, port: 2222, drivers: [exec, docker], become: true}
metadata: {region: "${var.region}"}
inventory: {dir: "${var.dir}"}
`,
		"inventory/defaults.hcl": `
node {
  connection {
    ssh_user             = "${var.user}"
    ssh_key_path         = "${var.key}"
    ssh_certificate_path = "${var.cert}"
    ssh_agent            = "${var.agent}"
    become               = "${var.become}"
  }
}
clients {
  client_settings {
    drivers = "${var.drivers}"
    meta {
      text = "$${var.net} ${region}"
    }
  }
}
`,
		"inventory/us-east/defaults.hcl": `
clients {
  connection {
    ssh_key_path         = "${var.key}"
    ssh_certificate_path = "${var.cert}"
  }
  client_settings {
    meta {
      net = "${var.net}"
    }
  }
}
`,
		"inventory/us-east/a.hcl": `
masters {
  host     = "10.8.0.1"
  hostname = "${var.region}-s1"
  connection {
    ssh_port = "${var.port}"
  }
}
clients {
  host     = "10.8.0.2"
  hostname = "${var.region}-c1"
  client_settings {
    meta {
      port = "${var.port}"
    }
    extra = "a = \"${var.net}\""
  }
}
decommission {
  hostname = "${var.region}-c9"
}
`,
	},
}

// Every file of the inventory uses the variables of the plan, in each format.
func TestLoadFromFile_VariablesInInventory(t *testing.T) {
	for format, files := range inventoryWithVariables {
		t.Run(string(format), func(t *testing.T) {
			planFile, ext := "cluster.hcl", ".yaml"
			if format == FormatHCL {
				planFile, ext = "cluster.yaml", ".hcl"
			}
			got, err := LoadFromFile(filepath.Join(writeFiles(t, files), "us-east", planFile))
			if err != nil {
				t.Fatal(err)
			}
			want, err := loadDir(t, map[string]string{
				"inventory/defaults" + ext:         inventoryWithout[format]["defaults"],
				"inventory/us-east/defaults" + ext: inventoryWithout[format]["us-east/defaults"],
				"inventory/us-east/a" + ext:        inventoryWithout[format]["us-east/a"],
			})
			if err != nil {
				t.Fatal(err)
			}
			sameLoaded(t, got, want)

			// A path counts from the file with the reference, not from the plan
			// with the value.
			s1, c1 := got.Inventory.Masters[0], got.Inventory.Clients[0]
			if s1.Connection.SSHKeyPath != "../inventory/keys/id" || c1.Connection.SSHKeyPath != "../inventory/us-east/keys/id" {
				t.Errorf("the keys are %q and %q", s1.Connection.SSHKeyPath, c1.Connection.SSHKeyPath)
			}
			if s1.Connection.SSHCertificatePath != "../inventory/certs/id" || c1.Connection.SSHCertificatePath != "../inventory/us-east/certs/id" || !c1.Connection.SSHAgent {
				t.Errorf("the certificates are %q and %q, the agent %t", s1.Connection.SSHCertificatePath, c1.Connection.SSHCertificatePath, c1.Connection.SSHAgent)
			}
			if text := c1.ClientSettings.Meta["text"]; text != "${var.net} ${region}" {
				t.Errorf("the escaped text is %q", text)
			}
			if w := got.Warnings(); len(w) != 0 {
				t.Errorf("warnings %q", w)
			}
		})
	}
}

// inventoryWithout are the files of inventoryWithVariables without variables.
var inventoryWithout = map[Format]map[string]string{
	FormatYAML: {
		"defaults": `
node: {connection: {ssh_user: deploy, ssh_key_path: keys/id, ssh_certificate_path: certs/id, ssh_agent: true, become: true}}
clients: {client_settings: {drivers: [exec, docker], meta: {text: "$${var.net} ${region}"}}}
`,
		"us-east/defaults": `
clients: {connection: {ssh_key_path: keys/id, ssh_certificate_path: certs/id}, client_settings: {meta: {net: 10.8.0.0/24}}}
`,
		"us-east/a": `
masters: [{host: 10.8.0.1, hostname: us-east-s1, connection: {ssh_port: 2222}}]
clients: [{host: 10.8.0.2, hostname: us-east-c1, client_settings: {meta: {port: "2222"}, extra: "a = \"${var.net}\""}}]
decommission: [{hostname: us-east-c9}]
`,
	},
	FormatHCL: {
		"defaults": `
node {
  connection {
    ssh_user             = "deploy"
    ssh_key_path         = "keys/id"
    ssh_certificate_path = "certs/id"
    ssh_agent            = true
    become               = true
  }
}
clients {
  client_settings {
    drivers = ["exec", "docker"]
    meta {
      text = "$${var.net} ${region}"
    }
  }
}
`,
		"us-east/defaults": `
clients {
  connection {
    ssh_key_path         = "keys/id"
    ssh_certificate_path = "certs/id"
  }
  client_settings {
    meta {
      net = "10.8.0.0/24"
    }
  }
}
`,
		"us-east/a": `
masters {
  host     = "10.8.0.1"
  hostname = "us-east-s1"
  connection {
    ssh_port = 2222
  }
}
clients {
  host     = "10.8.0.2"
  hostname = "us-east-c1"
  client_settings {
    meta {
      port = "2222"
    }
    extra = "a = \"${var.net}\""
  }
}
decommission {
  hostname = "us-east-c9"
}
`,
	},
}

// An error names the file of the inventory, and shows no value.
func TestLoadFromFile_VariablesInInventoryErrors(t *testing.T) {
	const block = "variables {\n  pw    = \"hunter2\"\n  words = [\"hunter2\"]\n}\n"
	const form = "variables {\n  pw = \"!enc:hunter2\"\n}\n"
	tests := []struct {
		name, plan, file, text string
		err                    []string
	}{
		{"unknown name, yaml", block, "us-east/a.yaml", "masters:\n  - host: \"${var.nobody}\"\n",
			[]string{"us-east/a.yaml: masters[0].host (line 2): ", `no variable "nobody"`, `"pw", "words"`}},
		{"unknown name, hcl", block, "us-east/a.hcl", "masters {\n  host = \"${var.nobody}\"\n}\n",
			[]string{"us-east/a.hcl: masters[0].host: ", `no variable "nobody"`}},
		{"unknown name, json", block, "us-east/a.json", `{"masters": [{"host": "${var.nobody}"}]}`,
			[]string{"us-east/a.json: masters[0].host (line 1): ", `no variable "nobody"`}},
		{"unknown name in the defaults", block, "defaults.yaml", "node: {connection: {ssh_user: \"${var.nobody}\"}}\n",
			[]string{"inventory/defaults.yaml: node.connection.ssh_user (line 1): ", `no variable "nobody"`}},
		{"plan without variables", "", "us-east/a.yaml", "masters:\n  - host: \"${var.pw}\"\n",
			[]string{"us-east/a.yaml: ", "the plan has no variables block"}},
		{"wrong type, yaml", block, "us-east/a.yaml", "masters:\n  - {host: 10.0.0.1, connection: {ssh_port: \"${var.pw}\"}}\n",
			[]string{"us-east/a.yaml: masters[0].connection.ssh_port (line 2): ", `the variable "pw" is a text`}},
		{"wrong type, hcl", block, "us-east/a.hcl", "masters {\n  host = \"${var.words}\"\n}\n",
			[]string{"us-east/a.hcl: masters[0].host: ", `the variable "words" is a list`}},
		{"own variables, yaml", block, "us-east/a.yaml", "masters: [{host: 10.0.0.1}]\nvariables: {pw: hunter2}\n",
			[]string{"us-east/a.yaml: line 2: ", "only the plan has variables"}},
		{"own variables, hcl", block, "us-east/a.hcl", serverFile + "variables {\n  pw = \"hunter2\"\n}\n",
			[]string{"us-east/a.hcl: ", "only the plan has variables"}},
		{"own variables in the defaults", block, "us-east/defaults.yaml", "variables: {pw: hunter2}\n",
			[]string{"us-east/defaults.yaml: line 1: ", "only the plan has variables"}},
		{"form in a longer text, yaml", form, "us-east/a.yaml", "masters: [{host: 10.0.0.1, client_settings: {meta: {a: \"b ${var.pw}\"}}}]\n",
			[]string{"us-east/a.yaml: masters[0].client_settings.meta.a (line 1): ", `the variable "pw"`, `"!enc:"`}},
		{"form in a longer text, hcl", form, "us-east/a.hcl", "masters {\n  host = \"10.0.0.1\"\n  client_settings {\n    meta {\n      a = \"b ${var.pw}\"\n    }\n  }\n}\n",
			[]string{"us-east/a.hcl: masters[0].client_settings.meta.a: ", `the variable "pw"`, `"!enc:"`}},
		{"reference without quotes", block, "us-east/a.hcl", "masters {\n  host = var.hunter2\n}\n",
			[]string{"us-east/a.hcl: ", "At 2:", `a text needs them, also "${var.name}"`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := loadDir(t, map[string]string{
				"us-east/cluster.hcl":        tt.plan + dirPlan,
				"inventory/us-east/x.yaml":   "clients: []\n",
				"inventory/" + tt.file:       tt.text,
				"inventory/eu-west/any.yaml": "masters: [{host: \"${var.other}\"}]\n",
			})
			if err == nil {
				t.Fatal("no error")
			}
			for _, part := range tt.err {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("the error %q does not have %q", err, part)
				}
			}
			if strings.Contains(err.Error(), "hunter2") {
				t.Errorf("the error shows the value: %v", err)
			}
		})
	}

	// The place of the directory can be in a variable, and so can be missing.
	_, err := Parse([]byte("inventory: {dir: \"${var.dir}\"}\n"), FormatYAML, "")
	if err == nil || !strings.Contains(err.Error(), "inventory.dir (line 1): ") {
		t.Errorf("no directory: %v", err)
	}
}

func TestWarnings_UnusedVariable(t *testing.T) {
	const vars = "variables {\n  zone = 1\n  dns  = \"hunter2\"\n  net  = \"10.8.0.0/24\"\n}\n"
	unused := func(p *DeploymentPlan) (about []string) {
		for _, w := range p.Warnings() {
			if strings.HasPrefix(w, "variables: ") {
				about = append(about, w)
			}
		}
		return about
	}

	p := mustParse(t, FormatHCL, vars+"metadata {\n  name = \"${var.dns}\"\n}\ninventory {\n"+serverFile+"}\n")
	want := []string{`variables: "net" is not used in the plan`, `variables: "zone" is not used in the plan`}
	if got := unused(p); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}

	// A text that only looks like a reference uses none, and nothing is put
	// into a text of another language.
	p = mustParse(t, FormatYAML, "variables: {a: 1, b: 2}\nmetadata: {name: \"$${var.a}\"}\ninventory: {masters: [{host: 10.0.0.1, server_settings: {extra: \"b = \\\"${var.b}\\\"\"}}]}\n")
	if got := unused(p); len(got) != 2 {
		t.Errorf("got %q, want a and b", got)
	}

	// net is used in the files of the region, dns only in those of another one.
	p = mustLoadDir(t, map[string]string{
		"us-east/cluster.hcl":      vars + dirPlan,
		"inventory/defaults.yaml":  "node: {connection: {ssh_port: \"${var.zone}\"}}\n",
		"inventory/us-east/a.yaml": "masters: [{host: 10.0.0.1, hostname: \"${var.net}\"}]\n",
		"inventory/eu-west/a.yaml": "masters: [{host: 10.1.0.1, hostname: \"${var.dns}\"}]\n",
	})
	want = []string{`variables: "dns" is not used in the plan or in the files of its region (../inventory); ` +
		`the plans of other regions may use a variable of this name`}
	if got := unused(p); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}

	if got := unused(mustParse(t, FormatYAML, keysPlanHead)); len(got) != 0 {
		t.Errorf("a plan without variables: %q", got)
	}
}

// A form such as !enc: is a text like any other: it comes to the key of the
// secret as it is, and is decrypted there.
func TestParse_VariablesSecret(t *testing.T) {
	const secret = "!enc:v1:aes-gcm:b3du"
	for format, src := range map[Format]string{
		FormatHCL: "variables {\n  pw = \"" + secret + "\"\n}\ninventory {\n  masters {\n    host = \"10.0.0.1\"\n    connection {\n      ssh_password = \"${var.pw}\"\n    }\n  }\n}\n",
		FormatYAML: "variables: {pw: \"" + secret + "\"}\n" +
			"inventory: {masters: [{host: 10.0.0.1, connection: {ssh_password: \"${var.pw}\"}}]}\n",
		FormatJSON: `{"variables": {"pw": "` + secret + `"}, "inventory": {"masters": [{"host": "10.0.0.1", "connection": {"ssh_password": "${var.pw}"}}]}}`,
	} {
		p := mustParse(t, format, src)
		if got := p.Inventory.Masters[0].Connection.SSHPassword; got != secret {
			t.Errorf("%s: the password is %q", format, got)
		}
		if p.Variables != nil || p.vars != nil {
			t.Errorf("%s: the plan still has the variables: %v, %v", format, p.Variables, p.vars)
		}
	}
}

// The deployer reads a form such as !enc: only at the beginning of a value. In
// a longer text it stayed as it is: the node or the cluster got the encrypted
// text, or the name of a file, as the secret.
func TestParse_VariablesFormInLongerText(t *testing.T) {
	const (
		headHCL  = "inventory {\n  masters {\n    host = \"10.0.0.1\"\n  }\n}\n"
		scriptIn = "scripts {\n  name = \"a\"\n  phase = \"post_install\"\n  inline = \"true\"\n  "
	)
	places := []struct {
		name, at  string
		yaml, hcl string
	}{
		{"value of a mapping", "scripts[0].env.URL", `scripts: [{name: a, phase: post_install, inline: "true", env: {URL: "https://bob:${var.pw}@example.com"}}]`,
			scriptIn + "env {\n    URL = \"https://bob:${var.pw}@example.com\"\n  }\n}\n"},
		{"item of a list", "tuning.firewall.cluster_cidrs[1]", `tuning: {firewall: {cluster_cidrs: [a, "b ${var.pw}"]}}`,
			"tuning {\n  firewall {\n    cluster_cidrs = [\"a\", \"b ${var.pw}\"]\n  }\n}\n"},
		{"script", "scripts[0].inline", `scripts: [{name: a, phase: post_install, inline: "login ${var.pw}"}]`,
			"scripts {\n  name = \"a\"\n  phase = \"post_install\"\n  inline = \"login ${var.pw}\"\n}\n"},
		{"at the beginning", "metadata.name", `metadata: {name: "${var.pw}-x"}`, "metadata {\n  name = \"${var.pw}-x\"\n}\n"},
		{"after another one", "metadata.name", `metadata: {name: "${var.x}${var.pw}"}`, "metadata {\n  name = \"${var.x}${var.pw}\"\n}\n"},
	}
	for _, form := range []string{"!enc:", " !enc:", "!file:", "!generate:", "!nkey-seed:", "!nkey-public:", "!env:"} {
		value := form + "hunter2"
		for _, place := range places {
			for format, src := range map[Format]string{
				FormatHCL:  "variables {\n  x = \"one\"\n  pw = \"" + value + "\"\n}\n" + headHCL + place.hcl,
				FormatYAML: "variables: {x: one, pw: \"" + value + "\"}\n" + keysPlanHead + place.yaml + "\n",
			} {
				_, err := parseUnchecked(src, format)
				if err == nil {
					t.Errorf("%s, %s, %s: no error", form, place.name, format)
					continue
				}
				for _, want := range []string{place.at, `the variable "pw"`, `"` + strings.TrimSpace(form) + `"`, `"${var.pw}"`} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("%s, %s, %s: the error %q does not have %q", form, place.name, format, err, want)
					}
				}
				// A script can write a file that keeps the encrypted value.
				for _, advice := range []string{"encrypt the whole text", "write the encrypted value itself here"} {
					if got := strings.Contains(err.Error(), advice); got != strings.Contains(form, "!enc:") {
						t.Errorf("%s, %s, %s: the advice in %q", form, place.name, format, err)
					}
				}
				if strings.Contains(err.Error(), "hunter2") {
					t.Errorf("%s, %s, %s: the error shows the value: %v", form, place.name, format, err)
				}
			}
		}
	}

	const written = "variables: {pw: \"!enc:abc\"}\n" + keysPlanHead + "scripts: [{name: a, phase: post_install, inline: \"echo token=!enc:abc > f\"}]\n"
	if got := mustParse(t, FormatYAML, written).Scripts[0].Inline; got != "echo token=!enc:abc > f" {
		t.Errorf("the advice for a script gives %q", got)
	}

	// A form that the text itself has at its beginning is right, and so is any
	// other text of a variable. An @ is the one of a file only in some places.
	const right = "variables: {dir: keys, mail: \"@example.com\", enc: \"see !enc:\"}\n" + keysPlanHead +
		"scripts: [{name: a, phase: post_install, inline: \"true\", env: {F: \"!file:${var.dir}/id\", M: \"bob${var.mail}\", E: \"${var.enc} b\"}}]\n"
	want := map[string]string{"F": "!file:keys/id", "M": "bob@example.com", "E": "see !enc: b"}
	if got := mustParse(t, FormatYAML, right).Scripts[0].Env; !maps.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A saved plan has the values and no variables, and loads to the same plan.
func TestSaveToFile_Variables(t *testing.T) {
	load := func(t *testing.T, p *DeploymentPlan) (string, *DeploymentPlan) {
		t.Helper()
		saved := filepath.Join(t.TempDir(), "saved.yaml")
		if err := p.SaveToFile(saved); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(saved)
		if err != nil {
			t.Fatal(err)
		}
		again, err := LoadFromFile(saved)
		if err != nil {
			t.Fatalf("%v\n%s", err, data)
		}
		return string(data), again
	}

	// withVariables has texts such as $${var.net}, which are ${var.net} in the
	// plan: the file needs the second $ again.
	p := mustParse(t, FormatHCL, withVariables[FormatHCL])
	p.Inventory.Masters[0].ServerSettings.Extra = `a = "${var.net}"`
	p.Scripts[0].Env["DOLLARS"] = "$${var.net} $$${ var.a b }"
	before := p.Scripts[0].Inline
	text, again := load(t, p)
	if strings.Contains(text, "variables:") {
		t.Errorf("the written plan:\n%s", text)
	}
	sameLoaded(t, again, p)
	if p.Scripts[0].Inline != before {
		t.Error("the save changed the plan in memory")
	}

	// A program can make a plan with variables. There the references are meant.
	p = mustParse(t, FormatYAML, keysPlanHead)
	p.Variables, p.Metadata.Name = map[string]any{"name": "prod"}, "${var.name}"
	if text, again = load(t, p); !strings.Contains(text, "variables:") || again.Metadata.Name != "prod" {
		t.Errorf("the name is %q, the written plan:\n%s", again.Metadata.Name, text)
	}

	// A plan without such a text is written as the YAML library does it.
	p = mustParse(t, FormatYAML, keysPlanHead+"scripts: [{name: a, phase: post_install, inline: \"echo ${region} $${x}\\n[a]\\n\", env: {A: \"yes, [a]\", B: \" b\"}}]\n")
	want, err := yaml.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if text, _ = load(t, p); text != string(want) {
		t.Errorf("the written plan:\n%s\nwant\n%s", text, want)
	}

	// The library writes a wrong block for one text, and nothing else is there.
	p.Scripts[0].Inline = "\n\techo a\necho b\n"
	_, again = load(t, p)
	sameLoaded(t, again, p)
}

// Every text of a plan comes back from its file. The YAML library writes a wrong
// block for a text of many lines that begins with an empty line, a space or a
// tab.
func TestSaveToFile_Texts(t *testing.T) {
	texts := []string{
		"\n", "\n\n", "\necho a\n", "\n\techo a\necho b\n", "\n  echo a\necho b\n", "\n\necho a",
		"\techo a\necho b\n", " echo a\necho b\n", "  echo a\n b\n\n",
		"\u2028a\nb\n", "\u2029\n", "echo a\r\necho b\r\n", "\r\na\r\n", "\u0085a\nb\n", "a\u2028\nb\n", "a\u2029b\nc",
		"\n${var.x} $${var.x}\n", "echo a\n\n  echo b\n", "echo \"a\"\n# b: c\n", "a\n\n",
	}
	p := mustParse(t, FormatYAML, keysPlanHead+"gitops: {enabled: true, bindings: [{name: w, forgejo: {url: \"https://git.example.com/w.git\"}}]}\n")
	values := map[string]any{}
	for i, text := range texts {
		name := fmt.Sprintf("s%d", i)
		p.Scripts = append(p.Scripts, ScriptConfig{Name: name, Phase: "post_install", Inline: text, Env: map[string]string{"A": text}})
		values[name] = []any{text, map[string]any{"a": text}}
	}
	p.GitOps.Bindings[0].Values = values
	p.Inventory.Masters[0].ServerSettings = &ServerSettings{Extra: "\n  # a\nb = 1\n"}

	saved := filepath.Join(t.TempDir(), "saved.yaml")
	if err := p.SaveToFile(saved); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(saved)
	if err != nil {
		t.Fatal(err)
	}
	again, err := LoadFromFile(saved)
	if err != nil {
		t.Fatalf("%v\n%s", err, data)
	}
	for i, text := range texts {
		if got := again.Scripts[i].Inline; got != text {
			t.Errorf("the script %q came back as %q", text, got)
		}
		if got := again.Scripts[i].Env["A"]; got != text {
			t.Errorf("the value %q came back as %q", text, got)
		}
	}
	if got := again.GitOps.Bindings[0].Values; !reflect.DeepEqual(got, values) {
		t.Errorf("the values came back as %q, want %q", got, values)
	}
	if got, want := again.Inventory.Masters[0].ServerSettings.Extra, p.Inventory.Masters[0].ServerSettings.Extra; got != want {
		t.Errorf("extra came back as %q, want %q", got, want)
	}

	// A script that a block can hold stays readable, and nothing is in the
	// style with braces.
	for _, want := range []string{"      inline: |\n        echo \"a\"\n        # b: c\n", "inline: \"\\n\\techo a\\necho b\\n\"\n", "\ninventory:\n    masters:\n"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("the file does not have %q:\n%s", want, data)
		}
	}
}

// The variables of a plan do not change what a file of the inventory is: two
// plans with one directory give their own values.
func TestLoadFromFile_VariablesOfTwoRegions(t *testing.T) {
	files := map[string]string{
		"inventory/defaults.yaml":  "node: {connection: {ssh_user: \"${var.user}\"}}\n",
		"inventory/us-east/a.yaml": "masters: [{host: 10.0.0.1}]\n",
		"inventory/eu-west/a.yaml": "masters: [{host: 10.1.0.1}]\n",
	}
	users := map[string]string{"us-east": "deploy", "eu-west": "admin"}
	for region, user := range users {
		all := maps.Clone(files)
		all[region+"/cluster.yaml"] = "variables: {user: " + user + "}\nmetadata: {region: " + region + "}\ninventory: {dir: ../inventory}\n"
		p, err := LoadFromFile(filepath.Join(writeFiles(t, all), region, "cluster.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if got := p.Inventory.Masters[0].Connection.SSHUser; got != user {
			t.Errorf("%s: the user is %q, want %q", region, got, user)
		}
	}
}

// Every file format takes the variables of a plan the same way, at each kind
// of place that a file of the inventory has.
func TestReadDocument_Variables(t *testing.T) {
	vars := mustReadVariables(t, FormatYAML, "variables: {x: one, n: 0755, l: [a, b]}\n")
	want := []NodeConfig{{Host: "one", ClientSettings: &ClientSettings{Meta: map[string]string{"a": "0755", "b": "${var.x}"}}}}
	for format, src := range map[Format]string{
		FormatHCL:  "clients {\n  host = \"${var.x}\"\n  client_settings {\n    meta {\n      a = \"${var.n}\"\n      b = \"$${var.x}\"\n    }\n  }\n}\n",
		FormatYAML: "clients: [{host: \"${var.x}\", client_settings: {meta: {a: \"${var.n}\", b: \"$${var.x}\"}}}]\n",
		FormatJSON: `{"clients": [{"host": "${var.x}", "client_settings": {"meta": {"a": "${var.n}", "b": "$${var.x}"}}}]}`,
	} {
		doc, err := readDocument([]byte(src), format, "f.x", reflect.TypeFor[documentNodes](), vars)
		if err != nil {
			t.Errorf("%s: %v", format, err)
			continue
		}
		if got := decodeTestDocument(t, doc).Clients; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, want %+v", format, got, want)
		}
	}
}
