// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"fmt"
	"reflect"

	"gopkg.in/yaml.v3"
)

// keyPair is a key of a YAML mapping and its value.
type keyPair struct {
	key, value *yaml.Node
	// leftOut is true for a key in braces that has no colon behind it. An error
	// does not show such a key: it can be the value of the key before it, as in
	// {password, abc}, or a part of it, as in {password: a, bc}.
	leftOut bool
}

// shown is the key for an error.
func (kv keyPair) shown() string {
	if kv.leftOut {
		return notShown
	}

	return shownName(kv.key.Value)
}

// mergeTag is the tag of the merge key <<.
const mergeTag = "!!merge"

// resolveNode returns the node a document or an alias stands for.
func resolveNode(n *yaml.Node) *yaml.Node {
	for n != nil {
		switch {
		case n.Kind == yaml.AliasNode:
			n = n.Alias
		case n.Kind == yaml.DocumentNode && len(n.Content) == 1:
			n = n.Content[0]
		default:
			return n
		}
	}
	return nil
}

// mappingPairs returns the keys of a mapping with their values, and after its
// own ones the keys of the mappings that it merges (<<: *base, or a list of
// anchors): they are keys of this mapping as much as its own. Of two pairs with
// the same key the first one counts, as in the decoder.
func mappingPairs(node *yaml.Node) []keyPair {
	var res []keyPair
	seen := map[*yaml.Node]bool{}
	var add func(n *yaml.Node)
	add = func(n *yaml.Node) {
		n = resolveNode(n)
		if n == nil || n.Kind != yaml.MappingNode || seen[n] {
			return
		}
		seen[n] = true
		var merged []*yaml.Node
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.ShortTag() == mergeTag {
				merged = append(merged, v)
				continue
			}
			leftOut := n.Style&yaml.FlowStyle != 0 && v.Kind == yaml.ScalarNode && v.ShortTag() == "!!null" && v.Value == ""
			res = append(res, keyPair{key: k, value: v, leftOut: leftOut})
		}
		for _, v := range merged {
			if v = resolveNode(v); v != nil && v.Kind == yaml.SequenceNode {
				for _, item := range v.Content {
					add(item)
				}
				continue
			}
			add(v)
		}
	}
	add(node)
	return res
}

// checkKnownKeys refuses a key of the document that no field of the type t
// has, at every depth: structs by their yaml tags (inlined structs
// included), the values of maps and the items of lists by their element
// type. Free-form values (any) take every key. A struct with an
// UnmarshalYAML of its own reads its mapping itself and refuses its unknown
// keys there (with what it knows of them); the walk still checks the keys
// below it, which its node.Decode would drop: that decoder has no
// KnownFields.
func checkKnownKeys(doc *yaml.Node, t reflect.Type) error {
	w := keyWalk{seen: map[walked]bool{}}
	return w.walk(doc, t, "")
}

// walked is a node checked against a type: an anchor used many times is
// checked once.
type walked struct {
	node *yaml.Node
	typ  reflect.Type
}

type keyWalk struct {
	seen map[walked]bool
}

var (
	unmarshalerType = reflect.TypeFor[yaml.Unmarshaler]()
	yamlNodeType    = reflect.TypeFor[yaml.Node]()
)

func (w *keyWalk) walk(n *yaml.Node, t reflect.Type, path string) error {
	n = resolveNode(n)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if n == nil || w.seen[walked{n, t}] {
		return nil
	}
	w.seen[walked{n, t}] = true

	switch t.Kind() {
	case reflect.Struct:
		if n.Kind != yaml.MappingNode || t == yamlNodeType {
			return nil // the decoder says what is wrong
		}
		own := reflect.PointerTo(t).Implements(unmarshalerType)
		for _, kv := range mappingPairs(n) {
			f, ok := fieldByTag(t, kv.key.Value)
			if !ok {
				if own {
					continue
				}
				return unknownKey(path, kv, t)
			}
			if err := checkEmptyCard(kv.key.Value, kv.value, path); err != nil {
				return err
			}
			if err := w.walk(kv.value, f.Type, join(path, kv.key.Value)); err != nil {
				return err
			}
		}
	case reflect.Map:
		if n.Kind != yaml.MappingNode {
			return nil
		}
		for _, kv := range mappingPairs(n) {
			if err := w.walk(kv.value, t.Elem(), join(path, kv.key.Value)); err != nil {
				return err
			}
		}
	case reflect.Slice, reflect.Array:
		if n.Kind != yaml.SequenceNode {
			return nil
		}
		for i, item := range n.Content {
			if err := w.walk(item, t.Elem(), fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}
