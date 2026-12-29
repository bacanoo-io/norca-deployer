// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/hcl"
	"github.com/hashicorp/hcl/hcl/ast"
	hclparser "github.com/hashicorp/hcl/hcl/parser"
	"github.com/hashicorp/hcl/hcl/token"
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
//
// The variables of the plan are taken out before the decoder, and put in place
// of their references while the values are shaped.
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

	file, err := cut.parse(true)
	if err != nil {
		return err
	}

	vars, err := variablesOfHCL(file)
	if err != nil {
		return err
	}

	plan.vars = vars

	raw, err := cut.decode(file)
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

	out, err := cut.toYAML(raw, reflect.TypeOf(plan).Elem(), vars)
	if err != nil {
		return err
	}

	return withoutLines(yamlError(yaml.Unmarshal(out, plan), nil))
}

// parse reads the syntax of the HCL whose blocks of text are cut out. inPlan is
// true for a plan and the files of its inventory, which can have references to
// variables.
func (cut *cutPlan) parse(inPlan bool) (*ast.File, error) {
	file, err := parseHCL(cut.src, hcl.ParseBytes)

	switch {
	case err == nil:
		return file, nil
	case errors.Is(err, errParser):
		return nil, err
	case !inPlan:
		return nil, cut.syntaxError(hclError(err, false))
	}

	if wrong := cut.wrongReference(); wrong != nil {
		return nil, fmt.Errorf("%w; %s: %w", wrong, needsHCL2, cut.notHCL2)
	}

	return nil, cut.syntaxError(hclError(err, !cut.stopsElsewhere(err)))
}

// parseHCL reads a file with one of the parsers of HCL v1.
func parseHCL(data []byte, parse func([]byte) (*ast.File, error)) (file *ast.File, err error) {
	err = guarded(func() error {
		var err error
		file, err = parse(data)

		return err
	})

	return file, err
}

// checkTokens finds the texts and the numbers of a file that the parser of HCL
// v1 lets through and nothing can read: its decoder panics at an escape such as
// \400, and its error for a number has no place. numbers is false for a file
// that the agent reads: a number that is too large for the deployer can be a
// text there.
func checkTokens(file *ast.File, numbers bool) error {
	var err error

	check := func(t token.Token) {
		if numbers || t.Type != token.NUMBER && t.Type != token.FLOAT {
			err = checkToken(t)
		}
	}

	ast.Walk(file, func(n ast.Node) (ast.Node, bool) {
		if err != nil {
			return n, false
		}

		switch n := n.(type) {
		case *ast.ObjectKey:
			check(n.Token)
		case *ast.LiteralType:
			check(n.Token)
		}

		return n, true
	})

	return err
}

func checkToken(t token.Token) error {
	var err error

	switch t.Type {
	case token.NUMBER:
		_, err = strconv.ParseInt(t.Text, 0, 0)
	case token.FLOAT:
		_, err = strconv.ParseFloat(t.Text, 64)
	default:
		_, err = hclText(t)
	}

	// The error of a number shows it.
	switch {
	case err == nil:
		return nil
	case errors.Is(err, strconv.ErrRange):
		err = errors.New("the number is out of range")
	case errors.Is(err, strconv.ErrSyntax):
		err = errors.New("the number has a form that HCL does not know")
	}

	if !t.Pos.IsValid() { // the parser of JSON tells none
		return err
	}

	return &hclparser.PosError{Pos: t.Pos, Err: err}
}

// decode reads the values of what parse has read, and puts the texts back.
func (cut *cutPlan) decode(file *ast.File) (map[string]any, error) {
	if err := checkTokens(file, true); err != nil {
		return nil, err
	}

	var raw map[string]any
	if err := guarded(func() error { return hcl.DecodeObject(&raw, file) }); errors.Is(err, errParser) {
		return nil, err
	} else if err != nil {
		return nil, cut.syntaxError(hclError(err, false))
	}

	restoreTexts(raw, cut.texts)

	return raw, nil
}

// needsHCL2 is what an error says before the reason of HCL2.
const needsHCL2 = "as HCL2 syntax, which the blocks of text (stack, extra, rules) need"

// syntaxError is the error of HCL v1 with the reason of HCL2, when the file is
// not HCL2 syntax either. Where they stop at different places, the one of HCL v1
// is often a right line of a block of text, so the reason of HCL2 comes first.
func (cut *cutPlan) syntaxError(err error) error {
	switch {
	case cut.notHCL2 == nil:
		return err
	case cut.stopsElsewhere(err):
		return fmt.Errorf("%s: %w; as HCL v1 syntax: %w", needsHCL2, cut.notHCL2, err)
	}

	return fmt.Errorf("%w; %s: %w", err, needsHCL2, cut.notHCL2)
}

// toYAML shapes what decode has read after the type t, with the values of
// vars in place of their references, and writes it as YAML.
func (cut *cutPlan) toYAML(raw map[string]any, t reflect.Type, vars *variables) ([]byte, error) {
	shaped, err := shaper{vars: vars}.shape(raw, t, "", false)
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

// quoteTexts makes the texts of a shaped HCL value yamlTexts. The value of a
// variable is a node, which stays.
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
	f, err := parseHCL(data, hclparser.Parse)
	if err != nil {
		f, err = parseHCL(cut, hclparser.Parse)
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
		p := path

		for _, k := range item.Keys {
			keys = append(keys, strings.Trim(k.Token.Text, `"`))
			p = join(p, keys[len(keys)-1])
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

// hclLabel is the label of a block that became the name of a list item. It is
// no text of the plan: a reference in it is not replaced.
type hclLabel string

// shaper converts generic HCL values to the forms of the types of a plan, with
// the values of the variables in place of their references.
type shaper struct{ vars *variables }

// shape converts a generic HCL value to the form of the target type. inList
// is true for an item of a list.
func (s shaper) shape(v any, t reflect.Type, path string, inList bool) (any, error) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch text := v.(type) {
	case hclLabel:
		v = string(text)
	case string:
		value, changed, err := s.vars.replaceFor(text, t, path, inList, true)
		switch {
		case err != nil:
			return nil, err
		case changed && formOfValue(value) != formText:
			return value, nil
		case changed:
			v = value.Value
		}
	}
	switch t.Kind() {
	case reflect.Struct:
		obj, err := single(v, path)
		if err != nil {
			return nil, err
		}
		// The keys come before the values, as in YAML: a key that does not
		// belong here is a better answer than what is wrong below it.
		keys := slices.Sorted(maps.Keys(obj))
		for _, key := range keys {
			_, ok := fieldByTag(t, key)
			if !ok && t == reflect.TypeFor[RiggerConfig]() && slices.Contains(removedRiggerKeys, key) {
				return nil, removedRiggerKey(key)
			}
			if !ok {
				return nil, &unknownKeyError{path: path, key: key, in: t}
			}
		}
		res := map[string]any{}
		for _, key := range keys {
			f, _ := fieldByTag(t, key)
			if isContent(f) {
				// A text of another language, where var. can be a word of
				// its own: nothing is replaced in it.
				text, isText := obj[key].(string)
				if !isText {
					return nil, &contentFormError{path: join(path, key)}
				}
				res[key] = text
				continue
			}
			shaped, err := s.shape(obj[key], f.Type, join(path, key), false)
			if err != nil {
				return nil, err
			}
			res[key] = shaped
		}
		return res, nil
	case reflect.Map:
		obj, err := single(v, path)
		if err != nil {
			return nil, err
		}
		res := map[string]any{}
		for _, key := range slices.Sorted(maps.Keys(obj)) {
			shaped, err := s.shape(obj[key], t.Elem(), join(path, key), false)
			if err != nil {
				return nil, err
			}
			res[key] = shaped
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
			shaped, err := s.shape(item, t.Elem(), fmt.Sprintf("%s[%d]", path, i), true)
			if err != nil {
				return nil, err
			}
			res = append(res, shaped)
		}
		return res, nil
	case reflect.Interface:
		return s.generic(v, path)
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
			return nil, fmt.Errorf("%s: quote the value: HCL reads an unquoted number as a number, which may not be the text written", where(path))
		}
	case reflect.Bool:
		if !isBool {
			has := "a number"
			if isText {
				has = "a text"
			}

			return nil, fmt.Errorf("%s: expected true or false, not %s", where(path), has)
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
		if isText || isBool {
			has := "a text"
			if isBool {
				has = "true or false"
			}

			return nil, fmt.Errorf("%s: expected a number, not %s", where(path), has)
		}
	}
	return v, nil
}

// unknownKeyError is a key that the type of its place does not have. line is
// 0 where the format does not tell it.
type unknownKeyError struct {
	path    string
	line    int
	key     string
	leftOut bool         // see keyPair
	in      reflect.Type // the struct type of the place
}

// unknownKey is a key of YAML that the type t does not have.
func unknownKey(path string, kv keyPair, t reflect.Type) *unknownKeyError {
	return &unknownKeyError{path: path, line: kv.key.Line, key: kv.key.Value, leftOut: kv.leftOut, in: t}
}

// shown is the key for an error.
func (e *unknownKeyError) shown() string {
	if e.leftOut {
		return notShown
	}

	return shownName(e.key)
}

func (e *unknownKeyError) Error() string {
	msg := where(e.path)
	if e.line > 0 {
		msg += fmt.Sprintf(" (line %d)", e.line)
	}

	msg += ": unknown key " + e.shown()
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
// a GitOps binding), and puts the values of the variables into them at every
// depth.
func (s shaper) generic(v any, path string) (any, error) {
	switch o := v.(type) {
	case []map[string]any:
		if len(o) == 1 {
			return s.generic(o[0], path)
		}
		list := make([]any, len(o))
		for i, m := range o {
			list[i] = m
		}
		return s.generic(list, path)
	case map[string]any:
		res := map[string]any{}
		for _, key := range slices.Sorted(maps.Keys(o)) {
			var err error
			if res[key], err = s.genericItem(o[key], join(path, key), false); err != nil {
				return nil, err
			}
		}
		return res, nil
	case []any:
		res := make([]any, len(o))
		for i, val := range o {
			var err error
			if res[i], err = s.genericItem(val, fmt.Sprintf("%s[%d]", path, i), true); err != nil {
				return nil, err
			}
		}
		return res, nil
	}
	return v, nil
}

// genericItem is generic for a value of a mapping or, inList, of a list.
func (s shaper) genericItem(v any, path string, inList bool) (any, error) {
	text, ok := v.(string)
	if !ok {
		return s.generic(v, path)
	}

	value, changed, err := s.vars.replace(text, path, inList)
	if err != nil || !changed {
		return text, err
	}

	return value, nil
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

// join is the path of a key in an error, with ? for one that can have a value in
// it (isPlainName).
func join(path, key string) string {
	if !isPlainName(key) {
		key = "?"
	}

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
