// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"regexp"
	"strings"
	"testing"
)

// resourceNameRule is the rule of a resource name of Rigger
// (rigger/internal/lang/files.go).
var resourceNameRule = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// The keys of kv/ become kv_entry files of the implicit module of
// workbook-cluster, even without cluster/: a text as value, other bytes as
// value_base64, the flags and the mode, and an encrypted value decrypted
// into a plain variable that no file holds.
func TestBuild_KV(t *testing.T) {
	t.Parallel()

	tr, err := Load(kvTree(map[string]string{
		"kv/_kv.hcl": `
namespace = "apps"
backend   = "variables"

prefix "app/" {}

prefix "flags/" {
  mode = "create-only"
}

entry "flags/dark-mode" {
  value = "false"
  flags = 2
}
`,
		"kv/app/tmpl":   "hello ${name} %{if x}",
		"kv/app/binary": "\xff\xfe",
		// A decomposed é: HCL's strings are NFC, so it goes as bytes
		// (doc/errors.md 4.4).
		"kv/app/nfd":  "café",
		"kv/app/nfc":  "café",
		"kv/app/pass": encryptedPassword + "\n",
	}))
	if err != nil {
		t.Fatal(err)
	}

	stacks, err := Build(tr, "eu-1", nil, testResolver())
	if err != nil {
		t.Fatal(err)
	}

	if len(stacks) != 1 || stacks[0].Name != ClusterStack {
		t.Fatalf("stacks %v", stacks)
	}

	s := stacks[0]
	dir := "modules/" + ClusterStack + "/"

	file := func(key string) string {
		t.Helper()

		data := s.Files[dir+kvResourceName(key)+".kv.hcl"]
		if data == nil {
			t.Fatalf("no file of %s in %v", key, keys(s.Files))
		}

		mustParse(t, key, data)

		return squash(string(data))
	}

	for key, want := range map[string][]string{
		"app/tmpl": {`kv_entry "app/tmpl" {`, `namespace = "apps"`, `path = "consul/kv"`, `backend = "variables"`,
			`value = "hello $${name} %%{if x}"`},
		"app/binary":      {`value_base64 = "//4="`},
		"app/nfd":         {`value_base64 = "Y2FmZcyB"`},
		"app/nfc":         {`value = "café"`},
		"flags/dark-mode": {`value = "false"`, `flags = 2`, `create_only = true`},
		"app/pass":        {`value = var.kv_value_1`},
	} {
		got := file(key)
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Errorf("%s has no %q:\n%s", key, w, got)
			}
		}
	}

	if strings.Contains(file("app/tmpl"), "create_only") {
		t.Error("a key of a sync prefix is create-only")
	}

	if s.Values["kv_value_1"] != "s3cret" || len(s.Sensitive) != 1 || s.Sensitive[0] != "s3cret" {
		t.Errorf("values %v sensitive %v", s.Values, s.Sensitive)
	}

	for name, data := range s.Files {
		if strings.Contains(string(data), "s3cret") {
			t.Errorf("%s holds the decrypted value", name)
		}
	}

	for _, name := range []string{"variables.hcl", dir + "variables.hcl"} {
		got := squash(string(s.Files[name]))
		if !strings.Contains(got, `variable "kv_value_1" { type = string }`) || strings.Contains(got, "sensitive") {
			t.Errorf("%s:\n%s", name, got)
		}
	}

	if got := squash(string(s.Files["stack.hcl"])); !strings.Contains(got, "kv_value_1 = var.kv_value_1") {
		t.Errorf("stack.hcl:\n%s", got)
	}
}

// A value that can't be decrypted fails the build with the file it is in.
func TestBuild_KVBadValue(t *testing.T) {
	t.Parallel()

	tr, err := Load(kvTree(map[string]string{
		"kv/_kv.hcl": `prefix "a/" {}`,
		"kv/a/x":     encryptedPassword + "AA",
	}))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := Build(tr, "eu-1", nil, testResolver()); err == nil || !strings.Contains(err.Error(), "kv/a/x") {
		t.Fatalf("err = %v", err)
	}
}

func TestKVResourceName(t *testing.T) {
	t.Parallel()

	seen := map[string]string{}

	for _, key := range []string{"app/config/db.json", "App/Config/DB.json", "a", "...", strings.Repeat("long/", 30)} {
		name := kvResourceName(key)
		if !resourceNameRule.MatchString(name) {
			t.Errorf("%q gives %q, no resource name", key, name)
		}

		if other, ok := seen[name]; ok {
			t.Errorf("%q and %q share %q", key, other, name)
		}

		seen[name] = key
	}

	if got := kvResourceName("app/config/db.json"); !strings.HasPrefix(got, "kv-app-config-db-json-") {
		t.Errorf("name %q", got)
	}
}
