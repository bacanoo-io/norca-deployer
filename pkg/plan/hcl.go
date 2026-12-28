// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/hashicorp/hcl"
	"github.com/hashicorp/hcl/hcl/ast"
	hclparser "github.com/hashicorp/hcl/hcl/parser"
	"gopkg.in/yaml.v3"
)

// decodeHCL loads an HCL plan. HCL uses the same keys as YAML: nested objects
// are blocks and lists of objects are repeated blocks. The generic HCL decoder
// returns every block as a list of objects, so the result is first shaped
// after the plan types and then decoded through the YAML decoder, which keeps
// one decoding path (and its defaults and checks) for both formats.
//
// The text of a content key (rigger.stack, extra, rules) may be a block,
// whose body is the text: such blocks are cut out first (cutContentBlocks)
// and their texts put back after the decoder. filename names the plan in the
// errors about them.
func decodeHCL(data []byte, filename string, plan *DeploymentPlan) error {
	if filename == "" {
		filename = "plan"
	}

	cut, err := cutContentBlocks(data, filename)
	if err != nil {
		return err
	}

	if err := repeatedAttribute(data, cut.src); err != nil {
		return err
	}

	raw, err := cut.decode()
	if err != nil {
		return err
	}

	// The packs and federation keys are no keys of the plan. They are noted
	// and left out here, so that Validate refuses the plan with its reason
	// and the shaping does not call them unknown keys.
	if _, ok := raw[packsKey]; ok {
		delete(raw, packsKey)
		plan.hasPacksKey = true
	}
	if _, ok := raw[federationKey]; ok {
		delete(raw, federationKey)
		plan.hasFederationKey = true
	}

	out, err := cut.toYAML(raw, reflect.TypeOf(plan).Elem())
	if err != nil {
		return err
	}

	return yaml.Unmarshal(out, plan)
}

// decode reads the HCL whose blocks of text are cut out, and puts the texts
// back.
func (cut *cutPlan) decode() (map[string]any, error) {
	var raw map[string]any
	if err := hcl.Decode(&raw, string(cut.src)); err != nil {
		if cut.notHCL2 != nil {
			return nil, fmt.Errorf("%w; as HCL2 syntax, which the blocks of text (stack, extra, rules) need: %w", err, cut.notHCL2)
		}

		return nil, err
	}

	restoreTexts(raw, cut.texts)

	return raw, nil
}

// toYAML shapes what decode has read after the type t, and writes it as
// YAML.
func (cut *cutPlan) toYAML(raw map[string]any, t reflect.Type) ([]byte, error) {
	shaped, err := shape(raw, t, "")
	if err != nil {
		var form *contentFormError
		if cut.notHCL2 != nil && errors.As(err, &form) {
			return nil, fmt.Errorf("%w; a block of text needs a plan of HCL2 syntax, and this one is not: %w", err, cut.notHCL2)
		}

		return nil, err
	}

	return yaml.Marshal(quoteTexts(shaped))
}

// yamlText is a text that the YAML between the shaped HCL and its decoder
// carries as written. Left to the encoder, a text with a leading tab or
// leading empty lines became a block scalar the decoder refused (or read
// with a line less); a double-quoted scalar escapes them.
type yamlText string

func (s yamlText) MarshalYAML() (any, error) {
	return &yaml.Node{Kind: yaml.ScalarNode, Style: yaml.DoubleQuotedStyle, Tag: "!!str", Value: string(s)}, nil
}

// quoteTexts makes the texts of a shaped HCL value yamlTexts.
func quoteTexts(v any) any {
	switch t := v.(type) {
	case string:
		return yamlText(t)
	case map[string]any:
		for k, e := range t {
			t[k] = quoteTexts(e)
		}
	case []any:
		for i, e := range t {
			t[i] = quoteTexts(e)
		}
	}
	return v
}

// repeatedAttribute refuses an attribute given twice in one block, as YAML
// and JSON refuse a repeated key: the HCL v1 decoder keeps the last value
// (tls_enabled = true, then false: TLS off) and joins lists. A repeated
// block stays a list (the masters). The plan is read as written when HCL v1
// can read it, so that the lines are its own; else with its blocks of text
// cut out. A plan that does not parse is left to the decoder, which names
// the syntax error.
func repeatedAttribute(data, cut []byte) error {
	f, err := hclparser.Parse(data)
	if err != nil {
		f, err = hclparser.Parse(cut)
	}

	if err != nil {
		return nil //nolint:nilerr // the decoder names the syntax error
	}

	list, ok := f.Node.(*ast.ObjectList)
	if !ok {
		return nil
	}

	return repeatedIn(list, "")
}

// repeatedIn is repeatedAttribute for the items of one block, path its
// keys.
func repeatedIn(list *ast.ObjectList, path string) error {
	seen := map[string]int{}

	for _, item := range list.Items {
		keys := make([]string, 0, len(item.Keys))
		for _, k := range item.Keys {
			keys = append(keys, strings.Trim(k.Token.Text, `"`))
		}

		p := strings.Join(keys, ".")
		if path != "" {
			p = path + "." + p
		}

		if item.Assign.IsValid() && len(keys) == 1 {
			if line, ok := seen[keys[0]]; ok {
				return fmt.Errorf("%s: given 2 times (lines %d and %d)", p, line, item.Assign.Line)
			}

			seen[keys[0]] = item.Assign.Line
		}

		if obj, ok := item.Val.(*ast.ObjectType); ok {
			if err := repeatedIn(obj.List, p); err != nil {
				return err
			}
		}
	}

	return nil
}

// shape converts a generic HCL value to the form of the target type.
func shape(v any, t reflect.Type, path string) (any, error) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Struct:
		obj, err := single(v, path)
		if err != nil {
			return nil, err
		}
		res := map[string]any{}
		for key, val := range obj {
			f, ok := fieldByTag(t, key)
			if !ok && t == reflect.TypeFor[RiggerConfig]() && slices.Contains(removedRiggerKeys, key) {
				return nil, removedRiggerKey(key)
			}
			if !ok {
				return nil, &unknownKeyError{path: path, key: key, in: t}
			}
			if _, isText := val.(string); isContent(f) && !isText {
				return nil, &contentFormError{path: join(path, key)}
			}
			s, err := shape(val, f.Type, join(path, key))
			if err != nil {
				return nil, err
			}
			res[key] = s
		}
		return res, nil
	case reflect.Map:
		obj, err := single(v, path)
		if err != nil {
			return nil, err
		}
		res := map[string]any{}
		for key, val := range obj {
			s, err := shape(val, t.Elem(), join(path, key))
			if err != nil {
				return nil, err
			}
			res[key] = s
		}
		return res, nil
	case reflect.Slice:
		list, ok := v.([]any)
		if !ok {
			// Repeated blocks arrive as []map[string]interface{}.
			if maps, isMaps := v.([]map[string]any); isMaps {
				for _, m := range maps {
					list = append(list, m)
				}
			} else {
				return nil, fmt.Errorf("%s: expected a list", where(path))
			}
		}
		switch {
		case t.Elem() == reflect.TypeFor[GitOpsBinding]():
			var err error
			if list, err = expandLabelledBindings(list, path); err != nil {
				return nil, err
			}
		case t.Elem().Kind() == reflect.Struct && reflect.PointerTo(t.Elem()).Implements(labelledBlock):
			var err error
			if list, err = expandLabelled(list, path, t.Elem()); err != nil {
				return nil, err
			}
		}
		res := make([]any, 0, len(list))
		for i, item := range list {
			s, err := shape(item, t.Elem(), fmt.Sprintf("%s[%d]", path, i))
			if err != nil {
				return nil, err
			}
			res = append(res, s)
		}
		return res, nil
	case reflect.Interface:
		return generic(v), nil
	default:
		return scalar(v, t, path)
	}
}

// scalar checks a value of HCL against the kind of its field, so that a
// wrong one is reported with its key, not with a line of the YAML the plan
// is turned into: a number for a string field is refused (HCL reads 0755
// as 493 and 1.10 as 1.1, where YAML keeps the text), a text for a number
// or a boolean too.
func scalar(v any, t reflect.Type, path string) (any, error) {
	isNumber := false
	switch v.(type) {
	case int, int64, float64:
		isNumber = true
	}
	_, isText := v.(string)
	_, isBool := v.(bool)

	switch t.Kind() {
	case reflect.String:
		if isNumber {
			return nil, fmt.Errorf("%s: quote the value (%v): HCL reads an unquoted number as a number, which may not be the text written", where(path), v)
		}
	case reflect.Bool:
		if !isBool {
			return nil, fmt.Errorf("%s: expected true or false, not %#v", where(path), v)
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
		if isText || isBool {
			return nil, fmt.Errorf("%s: expected a number, not %#v", where(path), v)
		}
	}
	return v, nil
}

// unknownKeyError is a key that the type of its place does not have. line is
// 0 where the format does not tell it.
type unknownKeyError struct {
	path string
	line int
	key  string
	in   reflect.Type // the struct type of the place
}

func (e *unknownKeyError) Error() string {
	msg := where(e.path)
	if e.line > 0 {
		msg += fmt.Sprintf(" (line %d)", e.line)
	}

	msg += fmt.Sprintf(": unknown key %q", e.key)
	// Other blocks have too many keys for a message.
	if e.in == reflect.TypeFor[InventoryConfig]() {
		msg += fmt.Sprintf(" (the keys of %s are %s)", e.path, strings.Join(keysInOrder(e.in), ", "))
	}

	return msg
}

// single returns the one object of a block. A block decodes as a list of
// objects; more than one means the block was repeated where only one is allowed.
func single(v any, path string) (map[string]any, error) {
	switch o := v.(type) {
	case map[string]any:
		return o, nil
	case []map[string]any:
		if len(o) == 1 {
			return o[0], nil
		}
		return nil, fmt.Errorf("%s: block given %d times", where(path), len(o))
	}
	return nil, fmt.Errorf("%s: expected a block", where(path))
}

// generic unwraps the single-object lists of free-form values (the values of
// a GitOps binding).
func generic(v any) any {
	switch o := v.(type) {
	case []map[string]any:
		if len(o) == 1 {
			return generic(o[0])
		}
		res := make([]any, len(o))
		for i, m := range o {
			res[i] = generic(m)
		}
		return res
	case map[string]any:
		res := map[string]any{}
		for k, val := range o {
			res[k] = generic(val)
		}
		return res
	case []any:
		res := make([]any, len(o))
		for i, val := range o {
			res[i] = generic(val)
		}
		return res
	}
	return v
}

func fieldByTag(t reflect.Type, key string) (reflect.StructField, bool) {
	for f := range t.Fields() {
		name, opts, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if f.Anonymous && opts == "inline" {
			// Keys of an inlined struct are keys of this block.
			if inner, ok := fieldByTag(f.Type, key); ok {
				return inner, true
			}
			continue
		}
		if name == key && name != "-" { // "-" is a field without a key
			return f, true
		}
	}
	return reflect.StructField{}, false
}

func join(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

func where(path string) string {
	if path == "" {
		return "plan"
	}
	return path
}
