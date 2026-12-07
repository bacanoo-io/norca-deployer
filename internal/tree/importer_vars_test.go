// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"
)

// The import of Variables (doc/errors.md 8.8): two paths of one file name
// (app/db, app-db) get a file each, the deployer's own GitOps state
// (gitops/<binding>/...) is left out, and a path with ? is read as that
// path, escaped.
func TestImporter_Variables(t *testing.T) {
	t.Parallel()

	api := statusAPI{
		"/v1/releases": `[]`,
		"/v1/vars": `[{"Namespace":"shop","Path":"app/db"},{"Namespace":"shop","Path":"app-db"},` +
			`{"Namespace":"shop","Path":"gitops/cluster/status"},{"Namespace":"shop","Path":"cfg/a?b#c%d"}]`,
		"/v1/var/app/db":                `{"Items":{"from":"app/db"}}`,
		"/v1/var/app-db":                `{"Items":{"from":"app-db"}}`,
		"/v1/var/gitops/cluster/status": `{"Items":{"status":"{}"}}`,
		"/v1/var/cfg/a%3Fb%23c%25d":     `{"Items":{"from":"escaped"}}`,
	}

	res, err := (&Importer{Client: api, Kinds: map[string]bool{KindVariable: true}}).Import(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	all := map[string]bool{}
	for name, data := range res.Files {
		if !strings.HasPrefix(name, "namespaces/shop/variables/") {
			continue
		}
		for _, from := range []string{"app/db", "app-db", "escaped"} {
			if strings.Contains(string(data), `"`+from+`"`) {
				all[from] = true
			}
		}
		if strings.Contains(string(data), "gitops") {
			t.Errorf("%s holds the GitOps state:\n%s", name, data)
		}
	}
	if len(all) != 3 {
		t.Errorf("variables %v of files %v", all, keys(res.Files))
	}
	if !strings.Contains(strings.Join(res.Skipped, "\n"), "variable shop/gitops/cluster/status: the state of a GitOps binding") {
		t.Errorf("skipped %v", res.Skipped)
	}

	fsys := fstest.MapFS{"workbook.hcl": {Data: []byte(goodManifest)}}
	for name, data := range res.Files {
		fsys[name] = &fstest.MapFile{Data: data}
	}
	if _, err := Load(fsys); err != nil {
		t.Fatalf("the imported workbook does not load: %v", err)
	}
}
