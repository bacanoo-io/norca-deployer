// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"strings"
	"testing"
	"testing/fstest"
)

const goodManifest = `workbook {
  name        = "acme-prod"
  version     = "norca.io/workbook/v1alpha1"
  environment = "prod"
}

requires {
  norca = ">= 0.3.0"
}

stack_order = ["workbook-ns-apps"]
`

func TestLoadManifest(t *testing.T) {
	t.Parallel()

	m, err := LoadManifest(fstest.MapFS{"workbook.hcl": {Data: []byte(goodManifest)}})
	if err != nil {
		t.Fatal(err)
	}

	if m.Tree.Name != "acme-prod" || m.Tree.Namespace != defaultNamespace || m.Tree.Environment != "prod" ||
		m.Requires == nil || m.Requires.Norca != ">= 0.3.0" || len(m.StackOrder) != 1 {
		t.Fatalf("manifest %+v", m)
	}

	// The YAML form has the same keys.
	y, err := LoadManifest(fstest.MapFS{"workbook.yaml": {Data: []byte("workbook:\n  name: acme-prod\n  version: norca.io/workbook/v1alpha1\n  environment: prod\nrequires:\n  norca: \">= 0.3.0\"\nstack_order: [workbook-ns-apps]\n")}})
	if err != nil {
		t.Fatal(err)
	}

	if y.Tree != m.Tree || *y.Requires != *m.Requires || y.StackOrder[0] != m.StackOrder[0] {
		t.Fatalf("YAML %+v, HCL %+v", y, m)
	}
}

func TestLoadManifest_Refused(t *testing.T) {
	t.Parallel()

	tree := func(body string) fstest.MapFS { return fstest.MapFS{"workbook.hcl": {Data: []byte(body)}} }
	v := `version = "norca.io/workbook/v1alpha1"`

	tests := []struct {
		name string
		fsys fstest.MapFS
		want string
	}{
		{name: "no manifest", fsys: fstest.MapFS{"README.md": {}}, want: "no workbook.hcl"},
		{name: "both forms", fsys: fstest.MapFS{"workbook.hcl": {}, "workbook.yaml": {}}, want: "are both there"},
		{name: "no version", fsys: tree(`workbook { name = "a" }`), want: "workbook.version is missing"},
		{name: "unknown version", fsys: tree(`workbook {` + "\n" + `name = "a"` + "\n" + `version = "norca.io/workbook/v2"` + "\n}"), want: "is not supported by this program"},
		{name: "bad name", fsys: tree(`workbook {` + "\n" + `name = "Acme_Prod"` + "\n" + v + "\n}"), want: "workbook.name"},
		{name: "another namespace", fsys: tree(`workbook {` + "\n" + `name = "a"` + "\n" + v + "\n" + `namespace = "platform"` + "\n}"), want: `only "default"`},
		{name: "an unknown key", fsys: tree(`workbook {` + "\n" + `name = "a"` + "\n" + v + "\n}\n" + `region "eu" {}`), want: `unknown key "region"`},
		{name: "workbook-cluster in the order", fsys: tree(`workbook {` + "\n" + `name = "a"` + "\n" + v + "\n}\n" + `stack_order = ["workbook-cluster"]`), want: "always first"},
		{name: "a stack twice", fsys: tree(`workbook {` + "\n" + `name = "a"` + "\n" + v + "\n}\n" + `stack_order = ["x", "x"]`), want: "named twice"},
		{name: "layers without the root last", fsys: tree(`workbook {` + "\n" + `name = "a"` + "\n" + v + "\n}\n" + `layers = ["base"]`), want: `layers: the last layer is "."`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := LoadManifest(tt.fsys)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("LoadManifest error %v, want one with %q", err, tt.want)
			}
		})
	}
}
