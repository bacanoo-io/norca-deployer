// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"
)

func TestImporter(t *testing.T) {
	t.Parallel()

	api := statusAPI{
		"/v1/releases": `[{"Status":{"resources":[{"type":"namespace","name":"owned"},{"type":"job","namespace":"shop","name":"by-a-release"}]}}]`,
		"/v1/namespaces": `[{"Name":"default","Description":"Default shared namespace"},` +
			`{"Name":"shop","Description":"the shop","Meta":{"team":"web"},"Quota":"","CreateIndex":5,"ModifyIndex":9,"Hash":"x"},` +
			`{"Name":"owned"}]`,
		"/v1/quotas":             `[{"Name":"small","Limits":[{"Region":"global","RegionLimit":{"CPU":1000}}]}]`,
		"/v1/acl/policies":       `[{"Name":"ops"}]`,
		"/v1/acl/policy/ops":     `{"Name":"ops","Description":"Operators","Rules":"namespace \"*\" {\n  policy = \"write\"\n}\n","RulesJSON":{"x":1},"CreateIndex":3}`,
		"/v1/vars":               `[{"Namespace":"shop","Path":"config/api"}]`,
		"/v1/var/config/api":     `{"Items":{"url":"https://x"}}`,
		"/v1/jobs":               `[{"ID":"web","Namespace":"shop","Version":2},{"ID":"by-a-release","Namespace":"shop"},{"ID":"api","Namespace":"shop","Version":0},{"ID":"cron/periodic-1","Namespace":"shop","ParentID":"cron"}]`,
		"/v1/job/web/submission": `{"Source":"job \"web\" {}\n","Format":"hcl2"}`,
		"/v1/job/api/submission": `{"Source":"{}","Format":"json"}`,
	}

	res, err := (&Importer{Client: api, Region: "global"}).Import(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"global/namespaces/shop.namespace.hcl": "namespace \"shop\" {\n  description = \"the shop\"\n  meta = {\n    team = \"web\"\n  }\n}\n",
		"global/acl/policies/ops.acl.hcl":      "policy \"ops\" {\n  description = \"Operators\"\n  rules       = \"namespace \\\"*\\\" {\\n  policy = \\\"write\\\"\\n}\\n\"\n}\n",
		"namespaces/shop/jobs/web.norca.hcl":   "job \"web\" {}\n",
	}

	for name, data := range want {
		if got := string(res.Files[name]); got != data {
			t.Errorf("%s:\n%s\nwant\n%s", name, got, data)
		}
	}

	if res.Files["global/quotas/small.quota.hcl"] == nil {
		t.Errorf("no quota: %v", keys(res.Files))
	}

	// The default namespace, the objects of releases, a job without HCL
	// source and the launches of a periodic job are left out; Variables
	// are not imported unless asked for.
	for _, name := range []string{"global/namespaces/default.namespace.hcl", "global/namespaces/owned.namespace.hcl", "namespaces/shop/jobs/by-a-release.norca.hcl",
		"namespaces/shop/jobs/api.norca.hcl", "namespaces/shop/variables/config-api.var.hcl"} {
		if res.Files[name] != nil {
			t.Errorf("%s was written", name)
		}
	}

	skipped := strings.Join(res.Skipped, "\n")
	for _, w := range []string{"namespace owned: a release owns it", "job shop/by-a-release: a release owns it", "job shop/api: the servers keep no HCL source"} {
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

func TestSnakeCase(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{"Description": "description", "NodePoolConfiguration": "node_pool_configuration", "JobACL": "job_acl", "CPU": "cpu", "RegionLimit": "region_limit"} {
		if got := snakeCase(in); got != want {
			t.Errorf("snakeCase(%s) = %s, want %s", in, got, want)
		}
	}
}
