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

// labelledTarget has labelled blocks, as the startup configuration of a
// workbook has region "eu-1" { ... }.
type labelledTarget struct {
	Regions []labelledRegion `yaml:"region"`
}

type labelledRegion struct {
	Name      string            `yaml:"name"`
	Address   string            `yaml:"address"`
	Placement *decodeSubItem    `yaml:"placement"`
	Values    map[string]string `yaml:"values"`
}

func (labelledRegion) LabelledBlock() {}

// The label of a LabelledBlock may be the name of one of its keys.
func TestDecodeIntoLabelsThatAreKeyNames(t *testing.T) {
	for _, label := range []string{"eu-1", "name", "address", "placement", "values"} {
		t.Run(label, func(t *testing.T) {
			var target labelledTarget
			doc := "region \"" + label + "\" {\n  address = \"https://n.example:4646\"\n  placement {\n    text = \"t\"\n  }\n}\n"
			if err := DecodeInto([]byte(doc), FormatHCL, &target); err != nil {
				t.Fatal(err)
			}
			if len(target.Regions) != 1 || target.Regions[0].Name != label || target.Regions[0].Address == "" || target.Regions[0].Placement.Text != "t" {
				t.Fatalf("got %+v", target.Regions)
			}
		})
	}

	// Unlabelled, with a block whose keys are not keys of a region.
	var target labelledTarget
	if err := DecodeInto([]byte("region {\n  name = \"eu\"\n  placement {\n    text = \"t\"\n  }\n}\n"), FormatHCL, &target); err != nil {
		t.Fatal(err)
	}
	if len(target.Regions) != 1 || target.Regions[0].Name != "eu" {
		t.Fatalf("got %+v", target.Regions)
	}
}
