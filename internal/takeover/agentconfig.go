// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/hashicorp/hcl/hcl/ast"
	hclparser "github.com/hashicorp/hcl/hcl/parser"
	"github.com/hashicorp/hcl/hcl/token"
	"gopkg.in/yaml.v3"
)

// agentKeysText are the keys of the configuration of the agent with their types
// and with what the agent does when two files have one. The agent itself was
// asked, see testdata/gen/main.go, which has the meaning of the rules too.
//
//go:embed agentkeys.txt
var agentKeysText string

//go:embed agentdefaults.txt
var agentDefaultsText string

// agentKey is a key of the configuration of the agent.
type agentKey struct {
	name, kind, rule string
	// keys are those in a block, by their names in small letters.
	keys map[string]*agentKey
	// value is what the agent has without the key, nil for nothing.
	value *yaml.Node
}

// agentKeys is the block that has all others.
var agentKeys = sync.OnceValue(func() *agentKey {
	root := &agentKey{kind: "block", keys: map[string]*agentKey{}}
	for line := range strings.Lines(agentKeysText) {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] == "#" {
			continue
		}
		at, names := root, strings.Split(f[0], ".")
		for _, n := range names[:len(names)-1] {
			at = at.keys[n]
		}
		k := &agentKey{name: names[len(names)-1], kind: f[1], keys: map[string]*agentKey{}}
		if len(f) > 2 {
			k.rule = f[2]
		}
		at.keys[k.name] = k
	}
	for line := range strings.Lines(agentDefaultsText) {
		path, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		if path == "" || path == "#" {
			continue
		}
		at := root
		for n := range strings.SplitSeq(path, ".") {
			at = at.keys[n]
		}
		v := &yaml.Node{}
		if err := yaml.Unmarshal([]byte(value), v); err != nil {
			panic(err) // the file is a part of the program
		}
		at.value = v.Content[0]
	}
	return root
})

// ConfigFile is a file of the configuration of an agent.
type ConfigFile struct {
	Path string
	Data []byte
}

// configNames are the files of a directory that the agent reads, in its order.
func configNames(names []string) []string {
	var res []string
	for _, n := range names {
		if !strings.HasSuffix(n, ".hcl") && !strings.HasSuffix(n, ".json") || strings.HasPrefix(n, ".#") {
			continue
		}
		res = append(res, n)
	}
	slices.Sort(res)
	return res
}

// ParseAgentConfig reads the files of the configuration of an agent, which are in
// the order in which the agent reads them, and puts them together as the agent
// does. The result is a tree of the keys with their full names. Each value knows
// its file and its line (placeOf).
//
// Two blocks with the same label can both be there, as they are for the agent. A
// key that this program does not know is in the tree as it was written. The agent
// starts with no file that has one, but it can be newer than this program.
//
// An error has no value of a file, as that can be a secret.
func ParseAgentConfig(files []ConfigFile) (*yaml.Node, error) {
	res := &yaml.Node{Kind: yaml.MappingNode}
	for _, f := range files {
		r := reader{file: f.Path}
		raw, err := r.parse(f.Data)
		if err != nil {
			return nil, err
		}
		tree, err := r.block(raw, agentKeys(), "")
		if err != nil {
			return nil, err
		}
		merge(res, tree, agentKeys())
	}
	return res, nil
}

// placeOf says where a value is from.
func placeOf(n *yaml.Node) (file string, line int) { return n.LineComment, n.Line }

// child is the value of a key, nil without one. Of two blocks with the same label
// it is the first.
func child(n *yaml.Node, key string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

// reader reads one file. The parsers give a raw tree, in which a key can be there
// more than once, and which knows nothing of the keys of the agent.
type reader struct{ file string }

func (r reader) node(kind yaml.Kind, line int) *yaml.Node {
	return &yaml.Node{Kind: kind, Line: line, LineComment: r.file}
}

func (r reader) scalar(tag, value string, line int) *yaml.Node {
	n := r.node(yaml.ScalarNode, line)
	n.Tag, n.Value = tag, value
	return n
}

func (r reader) errorf(line int, format string, args ...any) error {
	return fmt.Errorf("%s:%d: %s", r.file, line, fmt.Sprintf(format, args...))
}

// The limits of a file. The parser goes one step deeper for each block, and the
// text comes from a node.
const (
	maxDepth      = 50
	maxConfigSize = 4 << 20
)

func (r reader) parse(data []byte) (res *yaml.Node, err error) {
	if len(data) > maxConfigSize {
		return nil, fmt.Errorf("%s: larger than %d MiB", r.file, maxConfigSize>>20)
	}
	depth := 0
	for _, c := range data {
		switch c {
		case '{', '[':
			if depth++; depth > maxDepth {
				return nil, fmt.Errorf("%s: more than %d blocks in each other", r.file, maxDepth)
			}
		case '}', ']':
			depth = max(0, depth-1)
		}
	}
	if text := bytes.TrimSpace(data); len(text) > 0 && text[0] == '{' {
		return r.parseJSON(data)
	}
	defer func() {
		if recover() != nil { // the parser, over a text that nobody checked
			res, err = nil, fmt.Errorf("%s cannot be read as HCL", r.file)
		}
	}()
	file, err := hclparser.Parse(data)
	if err != nil {
		// The text of the error can have a part of the file.
		if pos, ok := errors.AsType[*hclparser.PosError](err); ok {
			return nil, r.errorf(pos.Pos.Line, "this is no HCL")
		}
		return nil, fmt.Errorf("%s cannot be read as HCL", r.file)
	}
	list, ok := file.Node.(*ast.ObjectList)
	if !ok {
		return nil, fmt.Errorf("%s cannot be read as HCL", r.file)
	}
	return r.items(list, 1)
}

// items is a raw block of HCL. A label becomes a block of its own.
func (r reader) items(list *ast.ObjectList, line int) (*yaml.Node, error) {
	res := r.node(yaml.MappingNode, line)
	for _, item := range list.Items {
		at := res
		for i, k := range item.Keys {
			name, ok := k.Token.Value().(string)
			if !ok {
				return nil, r.errorf(k.Token.Pos.Line, "a key that is no text")
			}
			key := r.scalar("!!str", name, k.Token.Pos.Line)
			if i == len(item.Keys)-1 {
				v, err := r.value(item.Val, k.Token.Pos.Line)
				if err != nil {
					return nil, err
				}
				at.Content = append(at.Content, key, v)
				break
			}
			inner := r.node(yaml.MappingNode, k.Token.Pos.Line)
			at.Content = append(at.Content, key, inner)
			at = inner
		}
	}
	return res, nil
}

func (r reader) value(n ast.Node, line int) (*yaml.Node, error) {
	switch n := n.(type) {
	case *ast.ObjectType:
		return r.items(n.List, line)
	case *ast.ListType:
		res := r.node(yaml.SequenceNode, line)
		for _, e := range n.List {
			v, err := r.value(e, line)
			if err != nil {
				return nil, err
			}
			res.Content = append(res.Content, v)
		}
		return res, nil
	case *ast.LiteralType:
		line = n.Token.Pos.Line
		switch n.Token.Type {
		case token.NUMBER:
			return r.scalar("!!int", n.Token.Text, line), nil
		case token.FLOAT:
			return r.scalar("!!float", n.Token.Text, line), nil
		case token.BOOL:
			return r.scalar("!!bool", n.Token.Text, line), nil
		case token.STRING, token.HEREDOC:
			if text, ok := n.Token.Value().(string); ok {
				return r.scalar("!!str", text, line), nil
			}
		}
	}
	return nil, r.errorf(line, "a value of a kind that is not known")
}

// parseJSON reads a file in JSON.
func (r reader) parseJSON(data []byte) (*yaml.Node, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	line := func() int { return 1 + bytes.Count(data[:d.InputOffset()], []byte("\n")) }
	noJSON := func() error { return r.errorf(line(), "this is no JSON") }
	var value func() (*yaml.Node, error)
	value = func() (*yaml.Node, error) {
		t, err := d.Token()
		if err != nil {
			return nil, noJSON()
		}
		switch t := t.(type) {
		case json.Delim:
			res := r.node(yaml.SequenceNode, line())
			if t == '{' {
				res.Kind = yaml.MappingNode
			}
			// The names of an object come as values too.
			for d.More() {
				v, err := value()
				if err != nil {
					return nil, err
				}
				res.Content = append(res.Content, v)
			}
			if _, err := d.Token(); err != nil {
				return nil, noJSON()
			}
			return res, nil
		case json.Number:
			tag := "!!int"
			if strings.ContainsAny(t.String(), ".eE") {
				tag = "!!float"
			}
			return r.scalar(tag, t.String(), line()), nil
		case bool:
			return r.scalar("!!bool", strconv.FormatBool(t), line()), nil
		case string:
			return r.scalar("!!str", t, line()), nil
		}
		return r.scalar("!!null", "null", line()), nil
	}
	res, err := value()
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, noJSON()
	}
	return res, nil
}

// block gives a raw block the full names of the keys of the agent, and its values
// their types. where is the path of the block.
func (r reader) block(raw *yaml.Node, k *agentKey, where string) (*yaml.Node, error) {
	blocks := r.blocksOf(raw)
	if blocks == nil {
		return nil, r.errorf(raw.Line, "%s is no block", where)
	}
	res := r.node(yaml.MappingNode, raw.Line)
	for _, b := range blocks {
		for i := 0; i < len(b.Content); i += 2 {
			key, v := *b.Content[i], b.Content[i+1]
			known := k.keys[strings.ToLower(key.Value)]
			if known != nil {
				key.Value = known.name
			}
			path := strings.TrimPrefix(where+"."+key.Value, ".")
			old := child(res, key.Value)
			switch {
			case known == nil:
				res.Content = append(res.Content, &key, v)
			case known.kind == "labeled":
				labels := old
				if labels == nil {
					labels = r.node(yaml.MappingNode, v.Line)
					res.Content = append(res.Content, &key, labels)
				}
				if err := r.labels(labels, v, known, path); err != nil {
					return nil, err
				}
			case old != nil && known.kind == "values":
				more, err := r.typed(v, known, path)
				if err != nil {
					return nil, err
				}
				old.Content = r.values([]*yaml.Node{old, more}, old.Line).Content
			case old != nil:
				// The agent refuses a file that has it.
				return nil, r.errorf(key.Line, "%s is there twice", path)
			default:
				typed, err := r.typed(v, known, path)
				if err != nil {
					return nil, err
				}
				res.Content = append(res.Content, &key, typed)
			}
		}
	}
	return res, nil
}

// labels adds the blocks of raw to those that are there, each under its label.
func (r reader) labels(res, raw *yaml.Node, k *agentKey, where string) error {
	blocks := r.blocksOf(raw)
	if blocks == nil {
		return r.errorf(raw.Line, "%s is no block", where)
	}
	for _, b := range blocks {
		for i := 0; i < len(b.Content); i += 2 {
			label, v := b.Content[i], b.Content[i+1]
			if v.Kind == yaml.ScalarNode {
				// The block has no label. The agent takes each of its keys for one, with the
				// key in it.
				v = r.node(yaml.MappingNode, v.Line)
				v.Content = b.Content[i : i+2]
			}
			v, err := r.block(v, k, where+"."+label.Value)
			if err != nil {
				return err
			}
			res.Content = append(res.Content, label, v)
		}
	}
	return nil
}

// blocksOf are the blocks of a raw value: JSON can have them in a list. It is nil
// for a value that is no block.
func (r reader) blocksOf(raw *yaml.Node) []*yaml.Node {
	switch raw.Kind {
	case yaml.MappingNode:
		return []*yaml.Node{raw}
	case yaml.SequenceNode:
		var res []*yaml.Node
		for _, c := range raw.Content {
			blocks := r.blocksOf(c)
			if blocks == nil {
				return nil
			}
			res = append(res, blocks...)
		}
		return res
	}
	return nil
}

// typed is a raw value in the type of its key. The agent takes a number and true
// also as a text, and the other way round.
func (r reader) typed(raw *yaml.Node, k *agentKey, where string) (*yaml.Node, error) {
	wrong := func(what string) (*yaml.Node, error) { return nil, r.errorf(raw.Line, "%s is %s", where, what) }
	single := raw.Kind == yaml.ScalarNode && raw.Tag != "!!null"
	switch k.kind {
	case "block":
		return r.block(raw, k, where)
	case "bool":
		if single {
			switch strings.ToLower(raw.Value) {
			case "true", "1":
				return r.scalar("!!bool", "true", raw.Line), nil
			case "false", "0":
				return r.scalar("!!bool", "false", raw.Line), nil
			}
		}
		return wrong("neither true nor false")
	case "int":
		if single && raw.Tag != "!!bool" {
			if v, err := strconv.ParseInt(raw.Value, 0, 64); err == nil {
				return r.scalar("!!int", strconv.FormatInt(v, 10), raw.Line), nil
			}
		}
		return wrong("no whole number")
	case "float":
		if single && raw.Tag != "!!bool" {
			if v, err := strconv.ParseFloat(raw.Value, 64); err == nil {
				return r.scalar("!!float", strconv.FormatFloat(v, 'f', -1, 64), raw.Line), nil
			}
		}
		return wrong("no number")
	case "string":
		if single {
			return r.scalar("!!str", raw.Value, raw.Line), nil
		}
		return wrong("no text")
	case "list":
		if raw.Kind != yaml.SequenceNode {
			return wrong("no list")
		}
		res := r.node(yaml.SequenceNode, raw.Line)
		for _, c := range raw.Content {
			if c.Kind != yaml.ScalarNode || c.Tag == "!!null" {
				return wrong("no list of texts")
			}
			res.Content = append(res.Content, r.scalar("!!str", c.Value, c.Line))
		}
		return res, nil
	}
	blocks := r.blocksOf(raw)
	if blocks == nil {
		return wrong("no block")
	}
	if k.kind == "values" {
		return r.values(blocks, raw.Line), nil
	}
	res := r.node(yaml.MappingNode, raw.Line)
	for _, b := range blocks {
		for i := 0; i < len(b.Content); i += 2 {
			key, v := b.Content[i], b.Content[i+1]
			if v.Kind != yaml.ScalarNode || v.Tag == "!!null" {
				return nil, r.errorf(v.Line, "%s.%s is no text", where, key.Value)
			}
			set(res, key, r.scalar("!!str", v.Value, v.Line))
		}
	}
	return res, nil
}

// values puts blocks together of which nobody here knows the keys. Of a key that a file
// has twice the agent keeps both blocks, and all values of both lists. Of two other
// values the last one counts.
func (r reader) values(blocks []*yaml.Node, line int) *yaml.Node {
	res := r.node(yaml.MappingNode, line)
	for _, b := range blocks {
		for i := 0; i < len(b.Content); i += 2 {
			key, v := b.Content[i], b.Content[i+1]
			if v.Kind == yaml.MappingNode {
				v = r.values([]*yaml.Node{v}, v.Line)
			}
			old := child(res, key.Value)
			switch {
			case old != nil && old.Kind == yaml.MappingNode && v.Kind == yaml.MappingNode:
				res.Content = append(res.Content, key, v)
			case old != nil && old.Kind == yaml.SequenceNode && v.Kind == yaml.SequenceNode:
				old.Content = append(old.Content, v.Content...)
			default:
				set(res, key, v)
			}
		}
	}
	return res
}

// set gives a key of a tree a value.
func set(n, key, value *yaml.Node) {
	for i := 0; i < len(n.Content); i += 2 {
		if n.Content[i].Value == key.Value {
			n.Content[i], n.Content[i+1] = key, value
			return
		}
	}
	n.Content = append(n.Content, key, value)
}

func remove(n *yaml.Node, key string) {
	for i := 0; i < len(n.Content); {
		if n.Content[i].Value == key {
			n.Content = slices.Delete(n.Content, i, i+2)
			continue
		}
		i += 2
	}
}

// merge puts a block of a later file into that of the files before it.
func merge(res, later *yaml.Node, k *agentKey) {
	for i := 0; i < len(later.Content); i += 2 {
		key, v := later.Content[i], later.Content[i+1]
		old, known := child(res, key.Value), k.keys[key.Value]
		if old == nil || known == nil {
			set(res, key, v)
			continue
		}
		switch known.kind {
		case "block":
			if known.rule == "replace" {
				set(res, key, v)
			} else {
				merge(old, v, known)
			}
		case "labeled":
			mergeLabels(old, v, known)
		case "list":
			if known.rule == "append" {
				old.Content = append(old.Content, v.Content...)
			} else if len(v.Content) > 0 || known.rule == "zero" {
				set(res, key, v)
			}
		case "texts", "values":
			if known.rule == "add" {
				for j := 0; j < len(v.Content); j += 2 {
					set(old, v.Content[j], v.Content[j+1])
				}
			} else if len(v.Content) > 0 || known.rule == "zero" {
				set(res, key, v)
			}
		default:
			// So true stays true, as the rule of that name says.
			if known.rule == "zero" || !isZero(v) {
				set(res, key, v)
			}
		}
	}
}

func mergeLabels(old, later *yaml.Node, k *agentKey) {
	if len(later.Content) == 0 {
		return
	}
	switch k.rule {
	case "list":
		old.Content = nil
	case "entry":
		for i := 0; i < len(later.Content); i += 2 {
			remove(old, later.Content[i].Value)
		}
	case "":
		for i := 0; i < len(later.Content); i += 2 {
			if b := child(old, later.Content[i].Value); b != nil {
				merge(b, later.Content[i+1], k)
			} else {
				old.Content = append(old.Content, later.Content[i:i+2]...)
			}
		}
		return
	}
	old.Content = append(old.Content, later.Content...)
}

// isZero says that the agent takes a value as none.
func isZero(n *yaml.Node) bool {
	switch n.Kind {
	case yaml.ScalarNode:
		return n.Value == "" || n.Value == "false" && n.Tag == "!!bool" || n.Value == "0" && (n.Tag == "!!int" || n.Tag == "!!float")
	case yaml.MappingNode, yaml.SequenceNode:
		return len(n.Content) == 0
	}
	return true
}
