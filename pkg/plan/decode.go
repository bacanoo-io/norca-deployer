// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"reflect"
	"runtime"
	"strings"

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
// as YAML. Unlike in a plan, an attribute given twice in one block of HCL is
// no error: the last value counts, and lists are joined. Such a file has no
// variables, and "${var.name}" in it stays as it is.
func DecodeInto(data []byte, format Format, target any) error {
	if t := reflect.TypeOf(target); t == nil || t.Kind() != reflect.Pointer || t.Elem().Kind() != reflect.Struct {
		return fmt.Errorf("decoding into %T: the target is no pointer to a struct", target)
	}

	data, err := toYAML(data, format, "file", reflect.TypeOf(target).Elem(), nil, nil)
	if err != nil {
		return err
	}

	if err = decodeYAML(data, target); format == FormatHCL {
		err = withoutLines(err)
	}

	return err
}

// errParser is a panic of a library that reads a file.
var errParser = errors.New("the parser fails and does not say where")

// guarded calls a library that reads a file, and makes an error of its panic. A
// message of the library can have a text of the file, which can be a secret, so
// only the words of the Go runtime are shown. No code of the deployer belongs
// into call: a fault of it is none of the file, and needs its stack.
func guarded(call func() error) (err error) {
	defer func() {
		switch v := recover().(type) {
		case nil:
		case runtime.Error:
			err = fmt.Errorf("%w: %w", errParser, v)
		default:
			err = errParser
		}
	}()

	return call()
}

// toYAML makes a file of any format one that the YAML decoder reads: HCL is
// shaped after the struct type t, whose keys the file has. filename names
// the file in the errors about a block of text. check, when it is not nil,
// tests the HCL first: the file as written, and with its blocks of text cut
// out. vars are put into HCL here, where the types are known. YAML and JSON
// get them in the parsed document (variables.replaceIn).
func toYAML(data []byte, format Format, filename string, t reflect.Type, check func(data, cut []byte) error, vars *variables) ([]byte, error) {
	switch format {
	case FormatHCL:
		cut, err := cutContentBlocksOf(data, filename, t)
		if err != nil {
			return nil, err
		}

		if check != nil {
			if err := check(data, cut.src); err != nil {
				return nil, fmt.Errorf("invalid HCL syntax: %w", err)
			}
		}

		file, err := cut.parse(vars != nil)
		if err != nil {
			return nil, fmt.Errorf("invalid HCL syntax: %w", err)
		}

		raw, err := cut.decode(file)
		if err != nil {
			return nil, fmt.Errorf("invalid HCL syntax: %w", err)
		}

		return cut.toYAML(raw, t, vars)
	case FormatJSON:
		return jsonEscapesForYAML(data), nil
	case FormatYAML, "":
		return data, nil
	default:
		return nil, fmt.Errorf("unknown format %q (yaml, hcl or json)", format)
	}
}

// encryptedForm is the beginning of an encrypted value.
const encryptedForm = "!enc:"

// valueForms are the beginnings of the values that stand for another one: an
// encrypted value, one that the deployer makes, the content of a file, and in
// the values of a workbook an environment variable. A key that knows a form
// reads it only at the beginning of its value.
var valueForms = []string{encryptedForm, GeneratePrefix, NKeySeedPrefix, NKeyPublicPrefix, FilePrefix, "!env:"}

// valueForm is the form that a text begins with, "" without one.
func valueForm(text string) string {
	for _, form := range valueForms {
		if strings.HasPrefix(text, form) {
			return form
		}
	}

	return ""
}

// checkTags refuses a scalar with a tag of its own. The value forms of the
// deployer start with "!" (valueForms), and unquoted YAML reads them as a tag
// with an empty value: a password or a gossip key would be empty without a
// word. The standard tags (!!str, ...) and the non-specific "!" stay. Aliases
// are checked where their anchor is.
//
// It also refuses a key that is a list or a block. No key of a plan is one, and
// the decoder of YAML panics at it beside a merge (<<).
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
			if resolveNode(k).Kind != yaml.ScalarNode {
				return fmt.Errorf("%s (line %d): a key is a list or a block: a key has to be a text", where(path), k.Line)
			}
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
		// Only a form of the deployer is shown: anything else can be the
		// start of a password.
		form := cmp.Or(valueForm(n.Tag), "!")
		return fmt.Errorf("%s (line %d): an unquoted value that starts with %q is a YAML tag, which YAML reads as an empty value: "+
			"quote the value (\"%s...\")", where(path), n.Line, form, form)
	}
	return nil
}

// decodeYAML decodes a YAML (or JSON) document into target, a pointer, and
// refuses a key that the type of target does not have at any depth
// (checkKnownKeys). An empty document leaves target as it is.
func decodeYAML(data []byte, target any) error {
	doc, err := parseYAML(data)
	if err != nil || doc == nil {
		return err
	}

	return decodeDocument(doc, target)
}

// decodePlanYAML decodes a plan in YAML or JSON, with the values of its
// variables in place of their references.
func decodePlanYAML(data []byte, plan *DeploymentPlan) error {
	doc, err := parseYAML(data)
	if err != nil || doc == nil {
		return err
	}

	t := reflect.TypeOf(plan).Elem()
	if err := checkDocument(doc, t); err != nil {
		return err
	}

	vars, err := variablesOf(doc)
	if err != nil {
		return err
	}

	if doc, err = vars.replaceIn(doc, t); err != nil {
		return err
	}

	plan.vars = vars

	return yamlError(doc.Decode(plan), nil)
}

// parseYAML parses a YAML (or JSON) document, nil when the data has none.
// The data is one document: a second one would be dropped without a word.
func parseYAML(data []byte) (*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))

	var doc yaml.Node
	if err := guarded(func() error { return dec.Decode(&doc) }); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}

		return nil, yamlError(err, data)
	}

	var next yaml.Node
	switch err := guarded(func() error { return dec.Decode(&next) }); {
	case err == nil:
		return nil, fmt.Errorf("line %d: a second YAML document: the file must be one YAML document", next.Line)
	case !errors.Is(err, io.EOF):
		return nil, yamlError(err, data)
	}

	return &doc, nil
}

// decodeDocument tests a parsed document and decodes it into target.
func decodeDocument(doc *yaml.Node, target any) error {
	if err := checkDocument(doc, reflect.TypeOf(target)); err != nil {
		return err
	}

	return yamlError(doc.Decode(target), nil)
}

// checkDocument tests the tags and the keys of a parsed document, whose keys
// are those of the type t.
func checkDocument(doc *yaml.Node, t reflect.Type) error {
	if err := checkTags(doc, ""); err != nil {
		return err
	}

	return checkKnownKeys(doc, t)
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
