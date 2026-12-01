// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"strings"
	"testing"
)

// node_scaling.namespace is a namespace name, as namespaces[].name is: upper
// case letters are allowed, other characters are not.
func TestNodeScalingNamespace(t *testing.T) {
	for ns, ok := range map[string]bool{"Ops": true, "norca-system": true, "a_b": false, "": true} {
		t.Run(ns, func(t *testing.T) {
			p := validPlan()
			p.Security.TLSEnabled = true
			p.NodeScaling = &NodeScalingConfig{Enabled: true, Namespace: ns}
			err := p.Validate()
			if ok && err != nil || !ok && (err == nil || !strings.Contains(err.Error(), "node_scaling.namespace")) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

// A secret item value "@path" is a file; "@@..." is the literal text with
// one "@" less, the way to write a literal value that starts with "@".
func TestSecretItemAtForms(t *testing.T) {
	for v, want := range map[string]struct {
		path string
		file bool
		lit  string
	}{
		"@dm1n.txt": {path: "dm1n.txt", file: true, lit: "@dm1n.txt"},
		"@@dm1n":    {lit: "@dm1n"},
		"@@@x":      {lit: "@@x"},
		"plain":     {lit: "plain"},
	} {
		path, file := ValueFile(v)
		if path != want.path || file != want.file || UnescapeValue(v) != want.lit {
			t.Errorf("%q: file %q %v, literal %q", v, path, file, UnescapeValue(v))
		}
	}

	p := validPlan()
	p.Secrets = &SecretsConfig{Bootstrap: []BootstrapSecret{{Path: "a/b", Items: map[string]string{"password": "@@dm1n"}}}}
	p.SetDefaults()
	if err := p.Validate(); err != nil {
		t.Fatalf("an escaped value: %v", err)
	}
	p.Secrets.Bootstrap[0].Items["password"] = "@dm1n"
	if err := p.Validate(); err == nil {
		t.Fatal("a missing file was taken")
	}
}
