// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"
)

func TestImporter(t *testing.T) {
	t.Parallel()

	api := statusAPI{
		"/v1/releases": `[{"Status":{"resources":[{"type":"namespace","name":"owned"},{"type":"job","namespace":"shop","name":"by-a-release"}]}}]`,
		"/v1/namespaces": `[{"Name":"default","Description":"Default shared namespace"},` +
			`{"Name":"shop","Description":"the shop","Meta":{"team":"web"},"Quota":"","CreateIndex":5,"ModifyIndex":9,"Hash":"x"},` +
			`{"Name":"owned"},{"Name":"norca-system","Description":"Norca operators"}]`,
		"/v1/quotas": `[{"Name":"small","Description":"a small one","Limits":[{"Region":"global","RegionLimit":{"CPU":1000,"MemoryMB":512,"Cores":0,"DiskMB":0},` +
			`"VariablesLimit":100,"Hash":"x"}],"TaskDefaults":{"CPU":100,"MemoryMB":128},"TaskMax":{"Cores":2,"MemoryMaxMB":1024},"Enforce":"submit"},` +
			`{"Name":"cores","Limits":[{"Region":"global","RegionLimit":{"Cores":4}}]}]`,
		"/v1/acl/policies":   `[{"Name":"ops"}]`,
		"/v1/acl/policy/ops": `{"Name":"ops","Description":"Operators","Rules":"namespace \"*\" {\n  policy = \"write\"\n}\n","RulesJSON":{"x":1},"CreateIndex":3}`,
		"/v1/vars":           `[{"Namespace":"shop","Path":"config/api"}]`,
		"/v1/var/config/api": `{"Items":{"url":"https://x"}}`,
		"/v1/jobs": `[{"ID":"web","Namespace":"shop","Version":2},{"ID":"by-a-release","Namespace":"shop"},{"ID":"api","Namespace":"shop","Version":0},{"ID":"cron/periodic-1","Namespace":"shop","ParentID":"cron"},` +
			`{"ID":"flags","Namespace":"shop","Version":1},{"ID":"varfile","Namespace":"shop","Version":1}]`,
		"/v1/job/web/submission": `{"Source":"job \"web\" {}\n","Format":"hcl2"}`,
		"/v1/job/api/submission": `{"Source":"{}","Format":"json"}`,
		// Submitted with -var and with a var file: the source alone is no
		// job (doc/errors.md 8.3).
		"/v1/job/flags/submission":   `{"Source":"variable \"image\" {}\njob \"flags\" {}\n","Format":"hcl2","VariableFlags":{"image":"app:1.4"}}`,
		"/v1/job/varfile/submission": `{"Source":"variable \"image\" {}\njob \"varfile\" {}\n","Format":"hcl2","Variables":"image = \"app:1.4\"\n"}`,
	}

	res, err := (&Importer{Client: api, Region: "global"}).Import(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"cluster/namespaces/shop.namespace.hcl": "namespace \"shop\" {\n  description = \"the shop\"\n  meta = {\n    team = \"web\"\n  }\n}\n",
		"cluster/acl/policies/ops.acl.hcl":      "policy \"ops\" {\n  description = \"Operators\"\n  rules       = <<-EOT\n    namespace \"*\" {\n      policy = \"write\"\n    }\n  EOT\n}\n",
		"namespaces/shop/jobs/web.norca.hcl":    "job \"web\" {}\n",
	}

	for name, data := range want {
		if got := string(res.Files[name]); got != data {
			t.Errorf("%s:\n%s\nwant\n%s", name, got, data)
		}
	}

	// A quota is written in the file format of norca quota init, which
	// the servers decode it with.
	wantQuota := `quota "small" { description = "a small one" enforce = "submit" limit { region = "global" variables_limit = 100 ` +
		`region_limit { cpu = 1000 memory = 512 } } task_defaults { cpu = 100 memory = 128 } task_max { cores = 2 memory_max = 1024 } }`
	if got := squash(string(res.Files["cluster/quotas/small.quota.hcl"])); got != wantQuota {
		t.Errorf("quota:\n%s\nwant\n%s", got, wantQuota)
	}

	// The default namespace, the objects of releases, a job without HCL
	// source and the launches of a periodic job are left out; Variables
	// are not imported unless asked for.
	for _, name := range []string{"cluster/namespaces/default.namespace.hcl", "cluster/namespaces/owned.namespace.hcl",
		"cluster/namespaces/norca-system.namespace.hcl", "namespaces/shop/jobs/by-a-release.norca.hcl",
		"namespaces/shop/jobs/api.norca.hcl", "namespaces/shop/variables/config-api.var.hcl",
		"namespaces/shop/jobs/flags.norca.hcl", "namespaces/shop/jobs/varfile.norca.hcl"} {
		if res.Files[name] != nil {
			t.Errorf("%s was written", name)
		}
	}

	skipped := strings.Join(res.Skipped, "\n")
	for _, w := range []string{"namespace owned: a release owns it", "job shop/by-a-release: a release owns it", "job shop/api: the servers keep no HCL source",
		"quota cores: its region limit has cores", "namespace norca-system: norca-deployer apply creates it",
		"job shop/flags: it was submitted with values of its variables (-var image)", "job shop/varfile: it was submitted with values of its variables (a var file)"} {
		if !strings.Contains(skipped, w) {
			t.Errorf("skipped %q, want %q", skipped, w)
		}
	}

	// The imported files make a tree.
	fsys := fstest.MapFS{"workbook.hcl": {Data: []byte(goodManifest)}}
	for name, data := range res.Files {
		fsys[name] = &fstest.MapFile{Data: data}
	}

	if _, err := Load(fsys); err != nil {
		t.Fatalf("the imported workbook does not load: %v", err)
	}

	// Variables when asked for, with a warning.
	res, err = (&Importer{Client: api, Kinds: map[string]bool{KindVariable: true}}).Import(context.Background())
	if err != nil || res.Files["namespaces/shop/variables/config-api.var.hcl"] == nil || len(res.Warnings) == 0 {
		t.Fatalf("variables: %v, %v, %v", keys(res.Files), res.Warnings, err)
	}

	// A kind the servers refuse to list is left out.
	delete(api, "/v1/acl/policies")

	res, err = (&Importer{Client: api}).Import(context.Background())
	if err != nil || !strings.Contains(strings.Join(res.Skipped, "\n"), "the acl-policy objects: the servers answer HTTP 404") {
		t.Fatalf("a refused kind: %v, %v", res.Skipped, err)
	}
}

// squash is s with every run of white space one space: the text of a file
// without its layout.
func squash(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func TestSnakeCase(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{"Description": "description", "NodePoolConfiguration": "node_pool_configuration", "JobACL": "job_acl", "CPU": "cpu", "RegionLimit": "region_limit"} {
		if got := snakeCase(in); got != want {
			t.Errorf("snakeCase(%s) = %s, want %s", in, got, want)
		}
	}
}

// The rules of an ACL policy are written as a heredoc that gives them back
// byte for byte, blank and indented lines included; rules a heredoc would
// change stay a quoted string.
func TestHeredocTokens(t *testing.T) {
	t.Parallel()

	rules := "namespace \"shop\" {\n  policy = \"write\"\n\n  variables {\n    path \"*\" {\n      capabilities = [\"read\"]\n    }\n  }\n}\n\nagent {\n  policy = \"read\"\n}\n"

	data, err := renderObjectWith("policy", "p", map[string]any{"Name": "p", "Rules": rules}, map[string]hclwrite.Tokens{"Rules": mustHeredoc(t, rules)})
	if err != nil {
		t.Fatal(err)
	}

	file, diags := hclsyntax.ParseConfig(data, "p.acl.hcl", hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatalf("%v\n%s", diags, data)
	}

	attr := file.Body.(*hclsyntax.Body).Blocks[0].Body.Attributes["rules"]
	v, diags := attr.Expr.Value(nil)
	if diags.HasErrors() || v.AsString() != rules {
		t.Fatalf("the heredoc gives back %q, want %q\n%s", v.AsString(), rules, data)
	}

	// A heredoc gives the text back byte for byte, or there is none, so
	// the first plan of an import shows no change (doc/errors.md 8.9):
	// every line indented (<<- strips the common indent), a line of
	// spaces only, tabs.
	for _, text := range []string{"  all\n  indented\n", "a\n   \nb\n", "a\n\t\nb\n", "\tx\n", "a\n  b\n"} {
		toks, ok := heredocTokens(text)
		if !ok {
			continue
		}
		data, err := renderObjectWith("policy", "p", map[string]any{"Name": "p", "Rules": text}, map[string]hclwrite.Tokens{"Rules": toks})
		if err != nil {
			t.Fatal(err)
		}
		file, diags := hclsyntax.ParseConfig(data, "p.acl.hcl", hcl.InitialPos)
		if diags.HasErrors() {
			t.Fatalf("%q: %v\n%s", text, diags, data)
		}
		if v, _ := file.Body.(*hclsyntax.Body).Blocks[0].Body.Attributes["rules"].Expr.Value(nil); v.AsString() != text {
			t.Errorf("the heredoc of %q gives back %q", text, v.AsString())
		}
	}

	for _, text := range []string{"no final newline", "a ${template}\n", "a %{ if }\n", "crlf\r\n", "x\nEOT\n"} {
		if _, ok := heredocTokens(text); ok {
			t.Errorf("heredocTokens(%q) is a heredoc", text)
		}
	}
}

func mustHeredoc(t *testing.T, text string) hclwrite.Tokens {
	t.Helper()

	toks, ok := heredocTokens(text)
	if !ok {
		t.Fatalf("heredocTokens(%q) is no heredoc", text)
	}

	return toks
}
