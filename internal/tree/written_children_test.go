// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"testing"
	"testing/fstest"
)

// A module of modules/ that calls a sibling of modules/ as a child (source
// "../helper" in its modules.hcl) takes it into the stack, and so on down;
// a module of the stack's own modules/ does too (doc/errors.md 4.11).
func TestBuild_ChildrenOfSharedModules(t *testing.T) {
	t.Parallel()

	fsys := withWrittenStack(sampleTree())
	add := func(p, data string) { fsys[p] = &fstest.MapFile{Data: []byte(data)} }
	add("modules/postgres/modules.hcl", "module \"helper\" {\n  source = \"../helper\"\n}\n")
	add("modules/helper/metadata.hcl", "module {\n  name = \"helper\"\n}\n")
	add("modules/helper/modules.hcl", "module \"deep\" {\n  source = \"../deep/\"\n}\n")
	add("modules/deep/metadata.hcl", "module {\n  name = \"deep\"\n}\n")
	add("stacks/data/modules/own/modules.hcl", "module \"shared\" {\n  source = \"../shared\"\n}\n")
	add("modules/shared/metadata.hcl", "module {\n  name = \"shared\"\n}\n")

	tr, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}

	stacks, err := Build(tr, "eu-1", map[string]any{"replicas": 3}, testResolver())
	if err != nil {
		t.Fatal(err)
	}

	data := stacks[len(stacks)-1]
	for _, p := range []string{"modules/postgres/modules.hcl", "modules/helper/metadata.hcl", "modules/deep/metadata.hcl", "modules/shared/metadata.hcl"} {
		if data.Files[p] == nil {
			t.Errorf("the stack has no %s", p)
		}
	}
	if data.Files["modules/unused/metadata.hcl"] != nil {
		t.Error("a module nothing calls was taken")
	}
}
