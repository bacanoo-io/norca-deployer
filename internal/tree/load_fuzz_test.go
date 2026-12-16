// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
)

// FuzzLoad feeds the loader trees with arbitrary file names and contents
// (as a fetched repository could have them): it must not panic, and what it
// takes into the tree is a valid path below the root.
//
//	go test -run '^$' -fuzz FuzzLoad -fuzztime 60s ./internal/tree
func FuzzLoad(f *testing.F) {
	f.Add("namespaces/apps/jobs/api.norca.hcl", `job "api" {}`)
	f.Add("cluster/namespaces/apps.namespace.hcl", `namespace "apps" {}`)
	f.Add("namespaces/apps/secrets/db.hcl", "items = { a = \"!env:X\" }")
	f.Add("stacks/s/stack.hcl", "rigger {\n  name = \"s\"\n}\n")
	f.Add("namespaces/APPS/jobs/../x.norca.hcl", "job \"x\" {}")
	f.Add("cluster/CON.namespace.hcl", "")
	f.Fuzz(func(t *testing.T, name, data string) {
		if !fs.ValidPath(name) {
			// The fetch and ApplyTree refuse such names before Load.
			return
		}
		fsys := fstest.MapFS{
			"workbook.hcl": {Data: []byte("workbook {\n  name    = \"f\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n")},
		}
		if name != "workbook.hcl" {
			fsys[name] = &fstest.MapFile{Data: []byte(data)}
		}
		tr, err := Load(fsys)
		if err != nil {
			return
		}
		files := append([]File{}, tr.Cluster...)
		for _, ns := range tr.Namespaces {
			files = append(files, ns.Files...)
			files = append(files, ns.Secrets...)
		}
		for _, file := range files {
			if !fs.ValidPath(file.Path) || strings.Contains(file.Path, "\\") {
				t.Fatalf("the workbook took %q", file.Path)
			}
		}
		if _, err := Build(tr, "global", nil, nil); err != nil && strings.Contains(err.Error(), "panic") {
			t.Fatal(err)
		}
	})
}
