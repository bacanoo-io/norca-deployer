// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
)

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func readFile(t *testing.T, root, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestFormat(t *testing.T) {
	t.Parallel()

	messy := "namespace \"apps\" {\ndescription=\"x\"\n  meta = { a = \"b\" }\n}\n"
	root := writeTree(t, map[string]string{
		"workbook.hcl":                          "workbook {\n  name    = \"t\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n",
		"cluster/namespaces/apps.namespace.hcl": messy,
		"namespaces/apps/jobs/bad.norca.hcl":    "job \"x\" {\n",
		".git/config.hcl":                       "a=1\n",
		"README.md":                             "a=1\n",
	})

	// Check: nothing written, the messy file named, the broken one too.
	res, err := Format(root, true)
	if err == nil || !strings.Contains(err.Error(), "bad.norca.hcl") {
		t.Fatalf("a syntax error: %v", err)
	}
	if !slices.Equal(res.Changed, []string{"cluster/namespaces/apps.namespace.hcl"}) || !slices.Equal(res.Invalid, []string{"namespaces/apps/jobs/bad.norca.hcl"}) {
		t.Fatalf("result %+v", res)
	}
	if readFile(t, root, "cluster/namespaces/apps.namespace.hcl") != messy {
		t.Fatal("check wrote a file")
	}

	// Format: only whitespace changes; a second run changes nothing.
	if _, err := Format(root, false); err == nil {
		t.Fatal("the broken file is not reported")
	}
	got := readFile(t, root, "cluster/namespaces/apps.namespace.hcl")
	if got != "namespace \"apps\" {\n  description = \"x\"\n  meta        = { a = \"b\" }\n}\n" {
		t.Fatalf("formatted %q", got)
	}
	if readFile(t, root, ".git/config.hcl") != "a=1\n" {
		t.Fatal("a hidden directory was formatted")
	}
	_ = os.Remove(filepath.Join(root, "namespaces/apps/jobs/bad.norca.hcl"))
	if res, err := Format(root, true); err != nil || len(res.Changed) != 0 {
		t.Fatalf("second run %+v, %v", res, err)
	}
}

func TestConvertManifest(t *testing.T) {
	t.Parallel()

	hclManifest := `# The manifest.
workbook {
  name        = "platform"
  version     = "norca.io/workbook/v1alpha1"
  environment = "prod"
}

requires {
  norca = ">= 0.3.0"
}

stack_order = ["workbook-ns-apps", "web-settings"]
`
	root := writeTree(t, map[string]string{"workbook.hcl": hclManifest})
	before, err := LoadManifest(os.DirFS(root))
	if err != nil {
		t.Fatal(err)
	}

	res, err := ConvertManifest(root, ConvertYAML)
	if err != nil {
		t.Fatal(err)
	}
	if res.From != "workbook.hcl" || res.To != "workbook.yaml" || len(res.Warnings) != 1 {
		t.Fatalf("result %+v", res)
	}
	if _, err := os.Stat(filepath.Join(root, "workbook.hcl")); !os.IsNotExist(err) {
		t.Fatal("workbook.hcl is still there")
	}
	yamlForm := readFile(t, root, "workbook.yaml")
	if strings.Contains(yamlForm, "namespace:") || strings.Contains(yamlForm, "layers:") {
		t.Fatalf("empty keys written:\n%s", yamlForm)
	}
	afterYAML, err := LoadManifest(os.DirFS(root))
	if err != nil {
		t.Fatalf("%v\n%s", err, yamlForm)
	}
	if !reflect.DeepEqual(before, afterYAML) {
		t.Fatalf("YAML %+v, HCL %+v", afterYAML, before)
	}

	// Back to HCL: the same manifest, no comment to lose; again is a no-op.
	res, err = ConvertManifest(root, ConvertHCL)
	if err != nil || res.To != "workbook.hcl" || len(res.Warnings) != 0 {
		t.Fatalf("back: %+v, %v", res, err)
	}
	afterHCL, err := LoadManifest(os.DirFS(root))
	if err != nil || !reflect.DeepEqual(before, afterHCL) {
		t.Fatalf("HCL again %+v, %v\n%s", afterHCL, err, readFile(t, root, "workbook.hcl"))
	}
	if res, err := ConvertManifest(root, ConvertHCL); err != nil || res.From != res.To {
		t.Fatalf("no-op %+v, %v", res, err)
	}

	if _, err := ConvertManifest(root, "json"); err == nil {
		t.Fatal("json is accepted")
	}
	bad := writeTree(t, map[string]string{"workbook.hcl": "workbook {\n  name = \"Bad Name\"\n}\n"})
	if _, err := ConvertManifest(bad, ConvertYAML); err == nil {
		t.Fatal("an invalid manifest is converted")
	}
}

func TestRekey(t *testing.T) {
	t.Parallel()

	vault := func() *crypto.Vault {
		_, key, err := crypto.GenerateMasterKey()
		if err != nil {
			t.Fatal(err)
		}
		v, err := crypto.NewVault(key)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	oldVault, newVault, stranger := vault(), vault(), vault()
	enc := func(v *crypto.Vault, s string) string {
		out, err := v.Encrypt(s)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	secret := "items {\n  password = \"" + enc(oldVault, "s3cret") + "\" # the database\n  user     = \"app\"\n}\n"
	values := "token = \"" + enc(oldVault, "t0ken") + "\"\nother = \"" + enc(oldVault, "x") + "\"\n"
	root := writeTree(t, map[string]string{
		"workbook.hcl":                     "workbook {}\n",
		"namespaces/apps/secrets/db.hcl":   secret,
		"stacks/s/values/default.vars.hcl": values,
	})

	res, err := Rekey(root, oldVault, newVault, true)
	if err != nil || res.Total != 3 || res.Files["stacks/s/values/default.vars.hcl"] != 2 {
		t.Fatalf("dry run %+v, %v", res, err)
	}
	if readFile(t, root, "namespaces/apps/secrets/db.hcl") != secret {
		t.Fatal("the dry run wrote")
	}

	if _, err := Rekey(root, oldVault, newVault, false); err != nil {
		t.Fatal(err)
	}
	got := readFile(t, root, "namespaces/apps/secrets/db.hcl")
	if got == secret || !strings.HasSuffix(got, "\" # the database\n  user     = \"app\"\n}\n") {
		t.Fatalf("rewritten %q", got)
	}
	v := encryptedValue.FindString(got)
	if plain, err := newVault.Decrypt(v); err != nil || plain != "s3cret" {
		t.Fatalf("the new value: %q, %v", plain, err)
	}

	// A value of another key: nothing written at all.
	root = writeTree(t, map[string]string{
		"a.hcl": "a = \"" + enc(newVault, "1") + "\"\n",
		"b.hcl": "b = \"" + enc(stranger, "2") + "\"\n",
	})
	before := readFile(t, root, "a.hcl")
	if _, err := Rekey(root, newVault, oldVault, false); err == nil || !strings.Contains(err.Error(), "b.hcl") {
		t.Fatalf("a foreign value: %v", err)
	}
	if readFile(t, root, "a.hcl") != before {
		t.Fatal("a file was written before the failure")
	}
}

// The example trees are formatted: tree fmt --check passes on them.
func TestExamplesAreFormatted(t *testing.T) {
	t.Parallel()

	for _, root := range []string{filepath.Join("..", "..", "examples", "workbook", "cluster-config")} {
		res, err := Format(root, true)
		if err != nil || len(res.Changed) > 0 {
			t.Errorf("%s: not formatted %v, %v (run workbook fmt)", root, res.Changed, err)
		}
	}
}
