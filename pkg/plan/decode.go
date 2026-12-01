// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"

	"github.com/hashicorp/hcl"
	"gopkg.in/yaml.v3"
)

// LabelledBlock marks a struct whose HCL blocks carry a label that is its
// name: region "eu-1" { ... } decodes as an item with name "eu-1", as a
// YAML list item with name: eu-1. The struct needs a name field.
type LabelledBlock interface {
	LabelledBlock()
}

// labelledBlock is the type of LabelledBlock.
var labelledBlock = reflect.TypeFor[LabelledBlock]()

// DecodeInto decodes a document of another format of the deployer (the
// manifest of a tree) into target, a pointer to a struct with yaml tags,
// the way a plan is decoded: HCL is shaped after the type of target and
// decoded through the YAML decoder, so both formats share keys and checks.
// An unknown key is an error in both formats, at every depth. JSON is read
// as YAML.
func DecodeInto(data []byte, format Format, target any) error {
	if t := reflect.TypeOf(target); t == nil || t.Kind() != reflect.Pointer || t.Elem().Kind() != reflect.Struct {
		return fmt.Errorf("decoding into %T: the target is no pointer to a struct", target)
	}

	switch format {
	case FormatHCL:
		var raw map[string]any
		if err := hcl.Decode(&raw, string(data)); err != nil {
			return fmt.Errorf("invalid HCL syntax: %w", err)
		}

		shaped, err := shape(raw, reflect.TypeOf(target).Elem(), "")
		if err != nil {
			return err
		}

		if data, err = yaml.Marshal(shaped); err != nil {
			return err
		}
	case FormatYAML, FormatJSON, "":
	default:
		return fmt.Errorf("unknown format %q (yaml, hcl or json)", format)
	}

	return decodeYAML(data, target)
}

// decodeYAML decodes a YAML (or JSON) document into target, a pointer, and
// refuses a key that the type of target does not have at any depth
// (checkKnownKeys). An empty document leaves target as it is. The data is
// one document: a second one would be dropped without a word.
func decodeYAML(data []byte, target any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))

	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}

		return err
	}

	var next yaml.Node
	switch err := dec.Decode(&next); {
	case err == nil:
		return fmt.Errorf("line %d: a second YAML document: the file must be one YAML document", next.Line)
	case !errors.Is(err, io.EOF):
		return err
	}

	if err := checkKnownKeys(&doc, reflect.TypeOf(target)); err != nil {
		return err
	}

	return doc.Decode(target)
}
