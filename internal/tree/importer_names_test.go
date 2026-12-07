// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"
)

// A name that is no name of a file of Rigger (upper case, dots) is written
// under its label with a name attribute, as the roles are, where the kind
// takes one (a namespace, an ACL policy; a Variable keeps its path); a
// quota and a job, named by their own text, are left out with the reason
// (doc/errors.md 8.9). The import loads as a workbook.
func TestImporter_NamesThatAreNoLabels(t *testing.T) {
	t.Parallel()

	api := statusAPI{
		"/v1/releases":                `[]`,
		"/v1/namespaces":              `[{"Name":"Ops.Team","Description":"ops"}]`,
		"/v1/quotas":                  `[{"Name":"Big.Q","Limits":[{"Region":"global","RegionLimit":{"CPU":1000}}]}]`,
		"/v1/acl/policies":            `[{"Name":"Ops.ReadOnly"}]`,
		"/v1/acl/policy/Ops.ReadOnly": `{"Name":"Ops.ReadOnly","Rules":"namespace \"*\" {\n  policy = \"read\"\n}\n"}`,
		"/v1/vars":                    `[{"Namespace":"default","Path":"App/Config"}]`,
		"/v1/var/App/Config":          `{"Items":{"a":"b"}}`,
		"/v1/jobs":                    `[{"ID":"Web.App","Namespace":"default","Version":1}]`,
		"/v1/job/Web.App/submission":  `{"Source":"job \"Web.App\" {}\n","Format":"hcl2"}`,
	}

	res, err := (&Importer{Client: api, Kinds: map[string]bool{KindNamespace: true, KindQuota: true, KindACLPolicy: true, KindVariable: true, KindJob: true}}).Import(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	for file, want := range map[string]string{
		"global/namespaces/ops-team.namespace.hcl":        `name = "Ops.Team"`,
		"global/acl/policies/ops-readonly.acl.hcl":        `name = "Ops.ReadOnly"`,
		"namespaces/default/variables/app-config.var.hcl": `path = "App/Config"`,
	} {
		if data := squash(string(res.Files[file])); !strings.Contains(data, want) {
			t.Errorf("%s: no %q in %q (files %v)", file, want, data, keys(res.Files))
		}
	}

	skipped := strings.Join(res.Skipped, "\n")
	for _, w := range []string{"quota Big.Q: its name is no name of a file", "job default/Web.App: its name is no name of a file"} {
		if !strings.Contains(skipped, w) {
			t.Errorf("skipped %q, want %q", skipped, w)
		}
	}

	fsys := fstest.MapFS{"workbook.hcl": {Data: []byte(goodManifest)}}
	for name, data := range res.Files {
		fsys[name] = &fstest.MapFile{Data: data}
	}
	if _, err := Load(fsys); err != nil {
		t.Fatalf("the imported workbook does not load: %v", err)
	}
}
