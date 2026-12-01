// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"strings"
	"testing"
)

// A plan is one YAML document: the documents after the first were dropped
// without a word.
func TestParseRefusesSeveralDocuments(t *testing.T) {
	head := "inventory:\n  masters:\n    - host: 10.0.0.1\n"
	for name, data := range map[string]string{
		"a second document":           head + "---\nsecurity:\n  tls_enabled: true\n",
		"an empty second document":    head + "---\n",
		"a broken second document":    head + "---\n[\n",
		"the second plan of the file": head + "---\n" + head,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(data), FormatYAML, "")
			if err == nil || !strings.Contains(err.Error(), "one YAML document") && !strings.Contains(err.Error(), "line 5") {
				t.Fatalf("got %v", err)
			}
		})
	}

	for name, data := range map[string]string{
		"one document":                head,
		"one document with a start":   "---\n" + head,
		"one document with an end":    head + "...\n",
		"comments after the document": head + "# the end\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(data), FormatYAML, ""); err != nil {
				t.Fatal(err)
			}
		})
	}

	var target decodeTarget
	if err := DecodeInto([]byte("name: a\n---\nname: b\n"), FormatYAML, &target); err == nil || !strings.Contains(err.Error(), "one YAML document") {
		t.Fatalf("DecodeInto of two documents: %v", err)
	}
}
