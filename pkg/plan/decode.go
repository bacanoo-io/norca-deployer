// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"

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

		if data, err = yaml.Marshal(quoteTexts(shaped)); err != nil {
			return err
		}
	case FormatJSON:
		data = jsonEscapesForYAML(data)
	case FormatYAML, "":
	default:
		return fmt.Errorf("unknown format %q (yaml, hcl or json)", format)
	}

	return decodeYAML(data, target)
}

// checkTags refuses a scalar with a tag of its own. The value forms of the
// deployer start with "!" (!enc:..., !generate:..., !nkey-seed:...,
// !file:...), and unquoted YAML reads them as a tag with an empty value: a
// password or a gossip key would be empty without a word. The standard tags
// (!!str, ...) and the non-specific "!" stay. Aliases are checked where
// their anchor is.
func checkTags(n *yaml.Node, path string) error {
	switch n.Kind {
	case yaml.DocumentNode:
		for _, c := range n.Content {
			if err := checkTags(c, path); err != nil {
				return err
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			if err := checkTags(k, path); err != nil {
				return err
			}
			if err := checkTags(n.Content[i+1], join(path, k.Value)); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for i, c := range n.Content {
			if err := checkTags(c, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case yaml.ScalarNode:
		if n.Tag == "!" || strings.HasPrefix(n.Tag, "!!") || strings.HasPrefix(n.Tag, "tag:yaml.org,2002:") ||
			!strings.HasPrefix(n.Tag, "!") {
			return nil
		}
		form, _, _ := strings.Cut(n.Tag, ":")
		return fmt.Errorf("%s (line %d): an unquoted value that starts with %q is a YAML tag, which YAML reads as an empty value: "+
			"quote the value (\"%s:...\")", where(path), n.Line, form+":", form)
	}
	return nil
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

	if err := checkTags(&doc, ""); err != nil {
		return err
	}

	if err := checkKnownKeys(&doc, reflect.TypeOf(target)); err != nil {
		return err
	}

	return doc.Decode(target)
}

// jsonEscapesForYAML makes the escapes of a JSON text ones the YAML decoder
// it is read with takes: JSON's "\/" is "/", which YAML's double-quoted
// scalars do not know. Only escapes inside strings change, and the lines
// stay where they are.
func jsonEscapesForYAML(data []byte) []byte {
	if !bytes.Contains(data, []byte(`\/`)) {
		return data
	}
	out := make([]byte, 0, len(data))
	inString := false
	for i := 0; i < len(data); i++ {
		c := data[i]
		switch {
		case !inString:
			inString = c == '"'
		case c == '\\' && i+1 < len(data):
			i++
			if data[i] == '/' {
				out = append(out, '/')
				continue
			}
			out = append(out, c)
			c = data[i]
		case c == '"':
			inString = false
		}
		out = append(out, c)
	}
	return out
}
