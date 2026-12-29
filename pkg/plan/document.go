// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// readDocument reads a file whose keys are those of the struct type t, and
// returns its root mapping instead of a struct: a struct cannot tell a
// written false from a key that is not there, and a merge of two files needs
// to (mergeDocuments). The file is tested as a plan is: the keys at every
// depth, the forms of the values, the tags. Every error names filename.
//
// The aliases and merge keys (<<) are resolved, so every key is where it
// counts. An empty file is no error and has no document (nil). The values of
// vars, the variables of the plan, are in place of their references.
func readDocument(data []byte, format Format, filename string, t reflect.Type, vars *variables) (*yaml.Node, error) {
	doc, err := parseDocument(data, format, filename, t, vars)
	if err != nil {
		return nil, inFile(filename, t, err)
	}

	return doc, nil
}

func parseDocument(data []byte, format Format, filename string, t reflect.Type, vars *variables) (*yaml.Node, error) {
	data, err := toYAML(data, format, filename, t, repeatedAttribute, vars)
	if err != nil {
		return nil, err
	}

	doc, err := parseYAML(data)
	if err != nil {
		return nil, err
	}

	root := resolveNode(doc)
	if isNull(root) {
		return nil, nil
	}

	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("line %d: expected keys and their values", root.Line)
	}

	if err := checkDocument(doc, t); err != nil {
		return nil, err
	}

	// HCL has the values already. A second time would make one of a text such
	// as $${var.name}.
	if format != FormatHCL {
		if doc, err = vars.replaceIn(doc, t); err != nil {
			return nil, err
		}
	}

	// The decoder says what the tests of the keys do not: a wrong form of a
	// value, a key given twice, an anchor that contains itself.
	if err := yamlError(doc.Decode(reflect.New(t).Interface()), nil); err != nil {
		if format == FormatHCL {
			err = withoutLines(err)
		}

		return nil, err
	}

	if root = resolveAliases(doc); len(root.Content) == 0 {
		return nil, nil
	}

	return root, nil
}

// inFile names the file in an error about it. An error about a block of
// text names it already, with the line.
func inFile(filename string, t reflect.Type, err error) error {
	if key, ok := errors.AsType[*unknownKeyError](err); ok && key.path == "" {
		line := ""
		if key.line > 0 {
			line = fmt.Sprintf("line %d: ", key.line)
		}

		if key.key == variablesKey {
			return fmt.Errorf("%s: %sonly the plan has variables: write them there, and use them here as \"${var.name}\"", filename, line)
		}

		return fmt.Errorf("%s: %sunknown key %s (the keys of this file are %s)", filename, line, key.shown(), strings.Join(keysInOrder(t), ", "))
	}

	if strings.HasPrefix(err.Error(), filename+":") {
		return err
	}

	return fmt.Errorf("%s: %w", filename, err)
}

// keysInOrder are the keys of a struct type, in the order of its fields.
func keysInOrder(t reflect.Type) []string {
	var keys []string

	for f := range t.Fields() {
		if name, _, _ := strings.Cut(f.Tag.Get("yaml"), ","); name != "" && name != "-" {
			keys = append(keys, name)
		}
	}

	return keys
}

// resolveAliases returns a copy of a node without aliases, anchors and merge
// keys. In a mapping its own keys win over the merged ones, and of the
// merged mappings an earlier one over a later one, as in YAML. No anchor may
// contain itself: the decoder refuses such a document.
func resolveAliases(n *yaml.Node) *yaml.Node {
	n = resolveNode(n)
	if n == nil {
		return nil
	}

	res := &yaml.Node{Kind: n.Kind, Style: n.Style, Tag: n.Tag, Value: n.Value, Line: n.Line, Column: n.Column}

	if n.Kind != yaml.MappingNode {
		for _, c := range n.Content {
			res.Content = append(res.Content, resolveAliases(c))
		}

		return res
	}

	var merged []*yaml.Node

	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]

		switch from := resolveNode(v); {
		case k.ShortTag() != mergeTag:
			res.Content = append(res.Content, resolveAliases(k), resolveAliases(v))
		case from != nil && from.Kind == yaml.SequenceNode:
			merged = append(merged, from.Content...)
		default:
			merged = append(merged, from)
		}
	}

	for _, m := range merged {
		m = resolveAliases(m)
		if m == nil {
			continue
		}

		for i := 0; i+1 < len(m.Content); i += 2 {
			if childOf(res, m.Content[i].Value) == nil {
				res.Content = append(res.Content, m.Content[i], m.Content[i+1])
			}
		}
	}

	return res
}

// mergeDocuments returns the document base with over on top of it. Mappings
// are merged key by key at every depth. Everything else of over replaces
// what base has, also false, 0, "" and an empty list; only a null counts as
// not written. Both are documents of readDocument, and neither is changed.
func mergeDocuments(base, over *yaml.Node) *yaml.Node {
	switch {
	case isNull(over) && base != nil:
		return cloneNode(base)
	case over == nil:
		return nil
	case base == nil || base.Kind != yaml.MappingNode || over.Kind != yaml.MappingNode:
		return cloneNode(over)
	}

	res := cloneNode(base)

	for i := 0; i+1 < len(over.Content); i += 2 {
		k, v := over.Content[i], over.Content[i+1]

		at := keyIndex(res, k.Value)
		if at < 0 {
			res.Content = append(res.Content, cloneNode(k), cloneNode(v))

			continue
		}

		res.Content[at+1] = mergeDocuments(res.Content[at+1], v)
	}

	return res
}

// cloneNode copies a node with everything below it.
func cloneNode(n *yaml.Node) *yaml.Node {
	if n == nil {
		return nil
	}

	res := *n
	res.Content = slices.Clone(n.Content)

	for i, c := range res.Content {
		res.Content[i] = cloneNode(c)
	}

	return &res
}

// isNull reports whether a node says nothing: it is not there, or null.
func isNull(n *yaml.Node) bool {
	return n == nil || n.Kind == yaml.ScalarNode && n.ShortTag() == "!!null"
}

// keyIndex is the place of a key in the content of a mapping, or -1.
func keyIndex(n *yaml.Node, key string) int {
	if n == nil || n.Kind != yaml.MappingNode {
		return -1
	}

	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return i
		}
	}

	return -1
}

// childOf is the value at a path of keys below a document of readDocument,
// or nil.
func childOf(n *yaml.Node, path ...string) *yaml.Node {
	for _, key := range path {
		at := keyIndex(n, key)
		if at < 0 {
			return nil
		}

		n = n.Content[at+1]
	}

	return n
}
