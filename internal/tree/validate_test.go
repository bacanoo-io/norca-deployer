// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"strings"
	"testing"
	"testing/fstest"
)

// A syntax error names the file of the workbook, not the file of the
// generated module the build copied it to.
func TestCheckSyntax_NamesTheWorkbookFile(t *testing.T) {
	t.Parallel()

	fsys := sampleTree()
	fsys["namespaces/apps/jobs/broken.norca.hcl"] = &fstest.MapFile{Data: []byte("job \"broken\" { group \"g\" { task \"t\" { driver = \n")}

	tr, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}

	stacks, err := Build(tr, "eu-1", nil, testResolver())
	if err != nil {
		t.Fatal(err)
	}

	err = CheckSyntax(stacks)
	if err == nil {
		t.Fatal("no syntax error")
	}

	if msg := err.Error(); !strings.Contains(msg, "namespaces/apps/jobs/broken.norca.hcl:") || strings.Contains(msg, "modules/") {
		t.Fatalf("the error does not name the workbook file: %v", err)
	}
}
