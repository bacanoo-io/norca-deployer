// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"testing"
	"testing/fstest"
)

// A file of a written stack or module whose name starts with _ is one of
// its files, as rigger stack plan reads it (doc/errors.md 4.10); a stack
// directory that starts with _ is still a draft, and dot files are left
// out everywhere.
func TestLoad_UnderscoreFilesOfWrittenStacks(t *testing.T) {
	t.Parallel()

	fsys := withWrittenStack(sampleTree())
	fsys["stacks/data/files/_helpers.tpl"] = &fstest.MapFile{Data: []byte("{{ define \"x\" }}{{ end }}")}
	fsys["modules/postgres/files/_init.sql"] = &fstest.MapFile{Data: []byte("select 1;")}
	fsys["stacks/data/.cache/x"] = &fstest.MapFile{Data: []byte("x")}
	fsys["stacks/_draft/stack.hcl"] = &fstest.MapFile{Data: []byte("rigger {")}

	tr, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}

	var data *WrittenStack
	for _, s := range tr.Stacks {
		if s.Name == "_draft" {
			t.Error("a draft stack directory was read")
		}
		if s.Name == "data" {
			data = s
		}
	}

	if data == nil || data.Files["files/_helpers.tpl"] == nil {
		t.Fatalf("stacks/data/files/_helpers.tpl left out: %v", data)
	}
	if data.Files[".cache/x"] != nil {
		t.Error("a dot file was read")
	}
	if tr.Modules["postgres"]["files/_init.sql"] == nil {
		t.Errorf("modules/postgres/files/_init.sql left out")
	}
}
