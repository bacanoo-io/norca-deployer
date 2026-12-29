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

// An error about the syntax of a file shows the place and the reason. The text
// beside the mistake can be a password.
func TestHCLErrors_ShowNoText(t *testing.T) {
	t.Parallel()

	const reason = "Invalid template control keyword"

	build := func(name, text string) error {
		fsys := sampleTree()
		fsys[name] = &fstest.MapFile{Data: []byte(text)}

		tr, err := Load(fsys)
		if err != nil {
			return err
		}

		stacks, err := Build(tr, "eu-1", nil, testResolver())
		if err != nil {
			return err
		}

		return CheckSyntax(stacks)
	}

	for name, tt := range map[string]struct {
		err   error
		place string
	}{
		"job": {build("namespaces/apps/jobs/broken.norca.hcl", "job \"a\" {\n  password = \"ab%{hunter2}\"\n}\n"),
			"namespaces/apps/jobs/broken.norca.hcl:2,"},
		"auth method": {build("shared/acl/auth-methods/okta.auth.hcl", "auth_method \"a\" {\n  secret = \"ab%{hunter2}\"\n}\n"),
			"shared/acl/auth-methods/okta.auth.hcl:2,"},
		"volume": {build("namespaces/apps/volumes/data.volume.hcl", "volume \"a\" {\n  password = \"ab%{hunter2}\"\n}\n"),
			"namespaces/apps/volumes/data.volume.hcl:2,"},
		"fmt": {func() error {
			_, err := Format(writeTree(t, map[string]string{"a.hcl": "a = \"ab%{hunter2}\"\n"}), true)

			return err
		}(), "a.hcl:1,"},
		"stack": {func() error {
			_, err := readShape(&WrittenStack{Name: "web", Files: map[string][]byte{"stack.hcl": []byte("a = \"ab%{hunter2}\"\n")}})

			return err
		}(), "stacks/web/stack.hcl:1,"},
	} {
		if tt.err == nil || !strings.Contains(tt.err.Error(), tt.place) || !strings.Contains(tt.err.Error(), reason) || strings.Contains(tt.err.Error(), "hunter2") {
			t.Errorf("%s: the error is %v, want %s and %s without the text", name, tt.err, tt.place, reason)
		}
	}
}
