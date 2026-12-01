// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"strings"
	"testing"
)

// decodeTarget is a document of another format that holds a type of the
// plan with an UnmarshalYAML of its own, as the startup configuration of a
// workbook holds a GitOps binding.
type decodeTarget struct {
	Name    string          `yaml:"name"`
	Binding *GitOpsBinding  `yaml:"binding"`
	Notes   []decodeSubItem `yaml:"notes"`
}

type decodeSubItem struct {
	Text string `yaml:"text"`
}

// An unknown key is an error at every depth, also below a type whose
// UnmarshalYAML decodes with a decoder of its own (KnownFields of the outer
// decoder does not reach there).
func TestDecodeIntoRefusesUnknownKeys(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		key  string
	}{
		{"top level", "nme: x\n", "nme"},
		{"list item", "notes:\n  - txt: a\n", "txt"},
		{"below a binding", "binding:\n  name: a\n  forgejo:\n    url: u\n    tag: v1\n", "tag"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var target decodeTarget
			err := DecodeInto([]byte(tt.doc), FormatYAML, &target)
			if err == nil || !strings.Contains(err.Error(), `unknown key "`+tt.key+`"`) {
				t.Fatalf("got %v, want unknown key %q", err, tt.key)
			}
		})
	}

	var target decodeTarget
	if err := DecodeInto([]byte("name: x\nbinding:\n  name: a\n  forgejo: {url: u}\nnotes: [{text: t}]\n"), FormatYAML, &target); err != nil {
		t.Fatal(err)
	}
	if target.Binding.Forgejo.URL != "u" || target.Notes[0].Text != "t" {
		t.Fatalf("decoded %+v", target)
	}
	if err := DecodeInto(nil, FormatYAML, &target); err != nil {
		t.Fatalf("an empty document: %v", err)
	}
}
