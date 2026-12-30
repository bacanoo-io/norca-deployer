// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/hcl/ast"
	"github.com/hashicorp/hcl/hcl/token"
	"gopkg.in/yaml.v3"
)

// A plan can write a value once in its variables block and use it in many
// places as "${var.name}". The references are replaced while the plan and the
// files of its inventory directory are read, before a value is compared with
// the type of its key. After that nothing knows about variables.

// variablesKey is the key of the block of a plan with its variables.
const variablesKey = "variables"

// variableForms says what a variable can hold.
const variableForms = "a variable is a text, a number, true, false, or a list of these"

// What the variables may bring into a plan and the files of its inventory, in
// all places together. A reference is short, and so is an alias, but the list
// or the text behind it can be long: without a limit a plan of a few kilobytes
// needed gigabytes of memory. A region of 10,000 clients can have lists of 29
// items and 1.6 KiB of text for each client. Its plan in HCL needs less than 1 GB
// of memory then, and about half of that without a variable. YAML needs a quarter.
//
// The tests of the limit make it smaller, as a plan of this size needs seconds.
var maxVariables = variableLimit{items: 300_000, text: 16 << 20}

// variableLimit is a number of items of lists, and one of bytes of text.
type variableLimit struct{ items, text int }

// variableName is what the name of a variable looks like.
const variableName = `[A-Za-z_][A-Za-z0-9_-]*`

var (
	variableNameRe = regexp.MustCompile(`^` + variableName + `$`)

	// referenceRe is a reference at the start of a text.
	referenceRe = regexp.MustCompile(`^\$\{var\.(` + variableName + `)\}`)

	// referenceStartRe is where somebody meant a reference, a right or a
	// wrong one. With a second $ before it, it is a text: that $ goes away,
	// and the rest stays.
	referenceStartRe = regexp.MustCompile(`\$?\$\{\s*var\s*\.`)

	// startOfReferenceRe is such a place at the start of a text.
	startOfReferenceRe = regexp.MustCompile(`^\$\{\s*var\s*\.`)

	// closedReferenceRe and openReferenceRe are what an error shows of a wrong
	// reference (shownReference).
	closedReferenceRe = regexp.MustCompile(`^\$\{[A-Za-z0-9_.\[\] \t-]{0,40}\}`)
	openReferenceRe   = regexp.MustCompile(`^\$\{[ \t]*var[ \t]*\.[A-Za-z0-9_.\[\]-]{0,40}`)
)

// variables are the values of the variables block of a plan. A nil *variables
// replaces nothing: it is the one of a file that is no part of a plan.
type variables struct {
	// values are the values by their names: scalars and lists of scalars,
	// with the text that was written. It is nil without a block.
	values map[string]*yaml.Node
	// used are the names that some text referred to.
	used map[string]bool
	// items and text are what take has counted: the items of lists, and the
	// bytes of texts.
	items, text int
}

// variablesOf reads the variables block of a YAML or JSON plan.
func variablesOf(doc *yaml.Node) (*variables, error) {
	v := &variables{used: map[string]bool{}}

	pairs := mappingPairs(doc)

	at := slices.IndexFunc(pairs, func(kv keyPair) bool { return kv.key.Value == variablesKey })
	if at < 0 {
		return v, nil
	}

	block := resolveNode(pairs[at].value)
	if !isNull(block) && block.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s: expected a block", atLine(variablesKey, pairs[at].key.Line))
	}

	v.values = map[string]*yaml.Node{}

	if err := givenTwice(block); err != nil {
		return nil, err
	}

	// An own key comes before a merged one, and it is the one that counts.
	for _, kv := range mappingPairs(block) {
		name := resolveNode(kv.key).Value
		if _, ok := v.values[name]; ok {
			continue
		}

		if err := v.add(name, kv.shown(), kv.value, kv.key.Line); err != nil {
			return nil, err
		}
	}

	return v, nil
}

// givenTwice refuses a name that a block has twice. The decoder, which does
// it for the other keys of a plan, never sees the block.
func givenTwice(block *yaml.Node) error {
	if block == nil || block.Kind != yaml.MappingNode {
		return nil
	}

	lines := map[string]int{}

	for i := 0; i+1 < len(block.Content); i += 2 {
		k := block.Content[i]

		name := resolveNode(k).Value
		if first, ok := lines[name]; ok {
			return fmt.Errorf("%s: given 2 times (lines %d and %d)", join(variablesKey, name), first, k.Line)
		}

		lines[name] = k.Line
	}

	return nil
}

// variablesOfHCL reads the variables block of an HCL plan and takes it out of
// the file. The decoder of HCL would turn the numbers into other ones than are
// written: 0755 into 493, and 1.10 into 1.1.
func variablesOfHCL(file *ast.File) (*variables, error) {
	v := &variables{used: map[string]bool{}}

	list, ok := file.Node.(*ast.ObjectList)
	if !ok {
		return v, nil
	}

	var blocks, rest []*ast.ObjectItem

	for _, item := range list.Items {
		if len(item.Keys) > 0 && hclKey(item.Keys[0]) == variablesKey {
			blocks = append(blocks, item)
		} else {
			rest = append(rest, item)
		}
	}

	if len(blocks) == 0 {
		return v, nil
	}

	list.Items = rest
	v.values = map[string]*yaml.Node{}

	for _, block := range blocks {
		// variables "net" { ... }, and in JSON a block of blocks only.
		if len(block.Keys) > 1 {
			name := hclKey(block.Keys[1])

			return nil, v.add(name, shownName(name), &yaml.Node{Kind: yaml.MappingNode}, block.Pos().Line)
		}
	}

	if len(blocks) > 1 {
		return nil, fmt.Errorf("%s: block given %d times", variablesKey, len(blocks))
	}

	body, ok := blocks[0].Val.(*ast.ObjectType)
	if !ok {
		return nil, fmt.Errorf("%s: expected a block", variablesKey)
	}

	for _, item := range body.List.Items {
		name := hclKey(item.Keys[0])
		if _, ok := v.values[name]; ok {
			return nil, fmt.Errorf("%s: given 2 times (lines %d and %d)", join(variablesKey, name), v.values[name].Line, item.Pos().Line)
		}

		// With a label (net "x" { ... }) the value is always a block.
		value, err := hclValue(item.Val)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", atLine(join(variablesKey, name), item.Pos().Line), err)
		}

		if err := v.add(name, shownName(name), value, item.Pos().Line); err != nil {
			return nil, err
		}

		v.values[name].Line = item.Pos().Line
	}

	return v, nil
}

// hclKey is a key or a label of HCL.
func hclKey(k *ast.ObjectKey) string {
	name, err := hclText(k.Token)
	if err != nil {
		return ""
	}

	return name
}

// hclValue is a value of HCL as a node, with its numbers as they are written.
func hclValue(val ast.Node) (*yaml.Node, error) {
	switch val := val.(type) {
	case *ast.ObjectType:
		return &yaml.Node{Kind: yaml.MappingNode}, nil
	case *ast.ListType:
		res := &yaml.Node{Kind: yaml.SequenceNode}

		for _, item := range val.List {
			n, err := hclValue(item)
			if err != nil {
				return nil, err
			}

			res.Content = append(res.Content, n)
		}

		return res, nil
	case *ast.LiteralType:
		switch {
		case val.Token.Type != token.STRING && val.Token.Type != token.HEREDOC:
			return &yaml.Node{Kind: yaml.ScalarNode, Value: val.Token.Text}, nil
		case val.Token.Text == "": // the null of a plan in JSON
			return nil, nil
		}

		text, err := hclText(val.Token)
		if err != nil {
			return nil, err
		}

		return textNode(text), nil
	}

	return nil, fmt.Errorf("the value cannot be read: %s", variableForms)
}

// hclText is the text of a token. The library panics, with the text in the
// message, at an escape that it has let through before (\400).
func hclText(t token.Token) (text string, err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("the text has an escape that HCL does not know")
		}
	}()

	text, ok := t.Value().(string)
	if !ok {
		return t.Text, nil
	}

	return text, nil
}

// add tests a variable and keeps it. shown is its name for an error, and line is
// where the name is, 0 where the format does not tell it.
func (v *variables) add(name, shown string, value *yaml.Node, line int) error {
	if !variableNameRe.MatchString(name) {
		return fmt.Errorf("%s: %s is not the name of a variable: a name begins with a letter or _, then it has letters, digits, _ and -",
			atLine(variablesKey, line), shown)
	}

	path := join(variablesKey, name)
	if shown == notShown {
		path = join(variablesKey, "")
	}

	from := resolveNode(value)

	if err := v.take(name, from, atLine(path, line)); err != nil {
		return err
	}

	if from == nil || from.Kind != yaml.SequenceNode {
		res, err := variableScalar(from, atLine(path, line))
		if err != nil {
			return err
		}

		v.values[name] = res

		return nil
	}

	list := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}

	for i, item := range from.Content {
		itemLine := 0
		if item != nil {
			itemLine = item.Line
		}

		at := atLine(fmt.Sprintf("%s[%d]", path, i), itemLine)

		n := resolveNode(item)
		if n != nil && n.Kind == yaml.SequenceNode {
			return fmt.Errorf("%s: the value is a list in a list: %s", at, variableForms)
		}

		res, err := variableScalar(n, at)
		if err != nil {
			return err
		}

		list.Content = append(list.Content, res)
	}

	v.values[name] = list

	return nil
}

// take counts the value of a variable that is to come to the place at, before
// it uses memory there. It is an error above the limits.
func (v *variables) take(name string, value *yaml.Node, at string) error {
	if value == nil {
		return nil
	}

	v.items += len(value.Content)
	v.text += len(value.Value)

	for _, item := range value.Content {
		if item = resolveNode(item); item != nil {
			v.text += len(item.Value)
		}
	}

	if v.items <= maxVariables.items && v.text <= maxVariables.text {
		return nil
	}

	return fmt.Errorf("%s: with the variable %q here the plan is too large: in all places together, the variables can give %d items of lists and %d MiB of text",
		at, name, maxVariables.items, maxVariables.text>>20)
}

// variableScalar is a value of a variable, or an item of its list, in a form
// that every place can take: a text in quotes, a number or a boolean as it is
// written. An error does not show the value.
func variableScalar(n *yaml.Node, at string) (*yaml.Node, error) {
	switch {
	case isNull(n):
		return nil, fmt.Errorf("%s: the variable has no value: %s", at, variableForms)
	case n.Kind != yaml.ScalarNode:
		return nil, fmt.Errorf("%s: the value is a block: %s", at, variableForms)
	}

	tag := n.ShortTag()

	switch tag {
	case "!!str", "!!timestamp": // a date is a text here
		if referenceStartRe.MatchString(n.Value) {
			return nil, fmt.Errorf("%s: a variable cannot use another variable: write the whole value here", at)
		}

		return textNode(n.Value), nil
	case "!!int", "!!float", "!!bool":
		res := &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: n.Value}

		// With a written tag the value can be another one: !!int abc.
		if err := res.Decode(new(any)); err == nil {
			return res, nil
		}
	}

	// Any other tag can be a password without quotes.
	if !slices.Contains(yamlTags, tag) {
		tag = "of another format"
	}

	return nil, fmt.Errorf("%s: the value has the tag %s: %s", at, tag, variableForms)
}

// replace returns what stands in place of a text: a longer text, or the value
// of a variable with its type. It is false for a text that stays as it is.
// path names the key in an error, and inList is true for an item of a list.
// An error shows no value.
func (v *variables) replace(text, path string, inList bool) (*yaml.Node, bool, error) {
	if v == nil || !referenceStartRe.MatchString(text) {
		return nil, false, nil
	}

	var res strings.Builder

	rest := text

	for {
		at := referenceStartRe.FindStringIndex(rest)
		if at == nil {
			res.WriteString(rest)

			return textNode(res.String()), true, nil
		}

		res.WriteString(rest[:at[0]])

		if strings.HasPrefix(rest[at[0]:], "$$") {
			res.WriteString(rest[at[0]+1 : at[1]])
			rest = rest[at[1]:]

			continue
		}

		rest = rest[at[0]:]

		ref := referenceRe.FindStringSubmatch(rest)
		if ref == nil {
			return nil, false, fmt.Errorf("%s: %w", path, notReference(rest))
		}

		value, err := v.value(ref[1])
		if err != nil {
			return nil, false, fmt.Errorf("%s: %w", path, err)
		}

		form := formOfValue(value)

		switch {
		case ref[0] == text && inList && value.Kind == yaml.SequenceNode:
			return nil, false, fmt.Errorf("%s: the variable %q is a list, and a list cannot be an item of a list: write %q in place of the whole list",
				path, ref[1], ref[0])
		case ref[0] != text && form != formText && form != formNumber:
			return nil, false, fmt.Errorf("%s: the variable %q is %s, and only a text or a number can be a part of a longer text", path, ref[1], form)
		}

		if ref[0] != text {
			if err := formInText(ref[1], value.Value, path); err != nil {
				return nil, false, err
			}
		}

		if err := v.take(ref[1], value, path); err != nil {
			return nil, false, err
		}

		if ref[0] == text {
			return cloneNode(value), true, nil
		}

		res.WriteString(value.Value)
		rest = rest[len(ref[0]):]
	}
}

// formInText refuses a variable with a form such as !enc: in a longer text. No
// key reads the form there, and the node or the cluster would get the encrypted
// text or the name of a file as the secret. Some keys take a form with a space
// before it.
func formInText(name, value, path string) error {
	form := valueForm(strings.TrimSpace(value))
	if form == "" {
		return nil
	}

	orElse := ""
	if form == encryptedForm {
		orElse = ", or encrypt the whole text. In a text that has to keep the encrypted value, such as a script that writes a file, " +
			"write the encrypted value itself here"
	}

	return fmt.Errorf("%s: the variable %q begins with %q, which is read only at the beginning of a value, not in a longer text: give \"${var.%s}\" alone as the value of a key%s",
		path, name, form, name, orElse)
}

// replaceFor is replace for a key of the type t. A value that does not fit
// there is an error that names the variable: the decoder would find it too, and
// show the value.
func (v *variables) replaceFor(text string, t reflect.Type, path string, inList, isHCL bool) (*yaml.Node, bool, error) {
	value, changed, err := v.replace(text, path, inList)
	if err != nil || !changed {
		return nil, false, err
	}

	// Without a reference it is a text of the plan, such as $${var.name}.
	ref := firstReference(text)
	if ref == "" || fits(value, t, isHCL) {
		return value, true, nil
	}

	name := referenceRe.FindStringSubmatch(ref)[1]
	has, takes := formOfValue(value), formOfType(t)

	switch {
	case ref != text:
		return nil, false, fmt.Errorf("%s: %q in a longer text gives a text, and this key takes %s", path, ref, takes)
	case has == takes:
		return nil, false, fmt.Errorf("%s: the number in the variable %q is out of the range of this key", path, name)
	case has != formList && t.Kind() == reflect.Slice && fits(value, t.Elem(), isHCL):
		return nil, false, fmt.Errorf("%s: the variable %q is %s, and this key takes %s: write [%q]", path, name, has, takes, ref)
	}

	return nil, false, fmt.Errorf("%s: the variable %q is %s, and this key takes %s", path, name, has, takes)
}

// firstReference is the first reference in a text, "" when it has none.
func firstReference(text string) string {
	for {
		at := referenceStartRe.FindStringIndex(text)
		if at == nil {
			return ""
		}

		if ref := referenceRe.FindString(text[at[0]:]); ref != "" {
			return ref
		}

		text = text[at[1]:]
	}
}

// notReference is the error of a text that begins with a wrong reference.
func notReference(text string) error {
	what := "this"
	if shown := shownReference(text); shown != "" {
		what = fmt.Sprintf("%q", shown)
	}

	return fmt.Errorf("%s is not a reference to a variable: the form is ${var.name}, without spaces, "+
		"and a name has only letters, digits, _ and -. For a text that stays as it is, write $${ in place of ${", what)
}

// fits reports whether a key of the type t takes a value.
func fits(value *yaml.Node, t reflect.Type, isHCL bool) bool {
	// YAML takes the texts yes, no, on and off for a boolean, HCL does not.
	if isHCL && t.Kind() == reflect.Bool && formOfValue(value) != formBool {
		return false
	}

	return value.Decode(reflect.New(t).Interface()) == nil
}

// replaceIn returns a YAML or JSON document whose keys are those of the type t
// with the values of the variables in place of their references. It is a copy
// where something changed: a text of another language, which stays, can be the
// same anchor as an ordinary one.
func (v *variables) replaceIn(doc *yaml.Node, t reflect.Type) (*yaml.Node, error) {
	if v == nil {
		return doc, nil
	}

	w := replaceWalk{done: map[replaced]*yaml.Node{}, text: func(n *yaml.Node, t reflect.Type, path string, inList bool) (*yaml.Node, bool, error) {
		return v.replaceFor(n.Value, t, atLine(path, n.Line), inList, false)
	}}

	return w.walk(doc, t, "", false)
}

// escapeReferences gives each text of a written plan that looks like a
// reference the second $ that the text had in its file, so that the plan loads
// to the same one again.
func escapeReferences(plan *yaml.Node) (*yaml.Node, error) {
	w := replaceWalk{done: map[replaced]*yaml.Node{}, text: func(n *yaml.Node, _ reflect.Type, _ string, _ bool) (*yaml.Node, bool, error) {
		escaped := *n
		escaped.Value = referenceStartRe.ReplaceAllStringFunc(n.Value, func(start string) string { return "$" + start })

		return &escaped, escaped.Value != n.Value, nil
	}}

	return w.walk(plan, reflect.TypeFor[DeploymentPlan](), "", false)
}

// replaced is a node at a place of one kind. An anchor that is used many times
// is walked once for each kind.
type replaced struct {
	node   *yaml.Node
	typ    reflect.Type
	inList bool
}

// replaceWalk goes through a document along the types of its keys.
type replaceWalk struct {
	done map[replaced]*yaml.Node
	// text gives what stands in place of an ordinary text with a ${, false
	// when it stays. t is the type of its key.
	text func(n *yaml.Node, t reflect.Type, path string, inList bool) (*yaml.Node, bool, error)
}

var anyType = reflect.TypeFor[any]()

// walk returns what stands in place of a node at a key of the type t, the node
// itself when nothing changes in it.
func (w *replaceWalk) walk(n *yaml.Node, t reflect.Type, path string, inList bool) (*yaml.Node, error) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	at := replaced{node: n, typ: t, inList: inList}
	if res, ok := w.done[at]; ok {
		return res, nil
	}

	// An anchor that contains itself comes back here and stays as it is. The
	// decoder refuses it.
	w.done[at] = n

	res, err := w.replaceNode(n, t, path, inList)
	if err != nil {
		return nil, err
	}

	w.done[at] = res

	return res, nil
}

func (w *replaceWalk) replaceNode(n *yaml.Node, t reflect.Type, path string, inList bool) (*yaml.Node, error) {
	switch n.Kind {
	case yaml.DocumentNode:
		return w.children(n, func(int) (*yaml.Node, error) { return w.walk(n.Content[0], t, path, false) })
	case yaml.AliasNode:
		target, err := w.walk(n.Alias, t, path, inList)
		if err != nil || target == n.Alias {
			return n, err
		}

		res := *n
		res.Alias = target

		return &res, nil
	case yaml.ScalarNode:
		if n.ShortTag() != "!!str" || !strings.Contains(n.Value, "${") {
			return n, nil
		}

		value, changed, err := w.text(n, t, path, inList)
		if err != nil || !changed {
			return n, err
		}

		return value, nil
	case yaml.SequenceNode:
		if t.Kind() != reflect.Slice && t != anyType {
			return n, nil // the decoder says what is wrong
		}

		item := t
		if t != anyType {
			item = t.Elem()
		}

		return w.children(n, func(i int) (*yaml.Node, error) {
			return w.walk(n.Content[i], item, fmt.Sprintf("%s[%d]", path, i), true)
		})
	case yaml.MappingNode:
		return w.children(n, func(i int) (*yaml.Node, error) {
			if i%2 == 0 {
				return n.Content[i], nil // the names of keys stay
			}

			return w.valueOf(n.Content[i-1], n.Content[i], t, path)
		})
	}

	return n, nil
}

// valueOf is walk for the value of a key of a mapping of the type t.
func (w *replaceWalk) valueOf(k, v *yaml.Node, t reflect.Type, path string) (*yaml.Node, error) {
	if k.ShortTag() == mergeTag {
		// The keys of a merged mapping are keys of this one.
		if v.Kind != yaml.SequenceNode {
			return w.walk(v, t, path, false)
		}

		return w.children(v, func(i int) (*yaml.Node, error) { return w.walk(v.Content[i], t, path, false) })
	}

	at := join(path, k.Value)

	switch t.Kind() {
	case reflect.Struct:
		f, ok := fieldByTag(t, k.Value)

		switch {
		case !ok || isContent(f):
			return v, nil
		case t == reflect.TypeFor[DeploymentPlan]() && k.Value == variablesKey:
			// They are read, and nobody needs them in the plan.
			return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null", Line: v.Line, Column: v.Column}, nil
		}

		value, err := w.walk(v, f.Type, at, false)
		if err != nil {
			return nil, err
		}

		return value, checkEmptyCard(k.Value, value, at)
	case reflect.Map:
		return w.walk(v, t.Elem(), at, false)
	case reflect.Interface:
		return w.walk(v, t, at, false)
	}

	return v, nil
}

// children returns a node with other children, the node itself when each child
// stays.
func (w *replaceWalk) children(n *yaml.Node, child func(i int) (*yaml.Node, error)) (*yaml.Node, error) {
	res := n

	for i, c := range n.Content {
		changed, err := child(i)
		if err != nil {
			return nil, err
		}

		if changed == c {
			continue
		}

		if res == n {
			clone := *n
			clone.Content = slices.Clone(n.Content)
			res = &clone
		}

		res.Content[i] = changed
	}

	return res, nil
}

// value is the value of a variable, which counts as used from now on.
func (v *variables) value(name string) (*yaml.Node, error) {
	if value, ok := v.values[name]; ok {
		v.used[name] = true

		return value, nil
	}

	has := "the plan has no variables block"

	if v.values != nil {
		has = "the variables block of the plan is empty"
	}

	if len(v.values) > 0 {
		var names []string
		for _, n := range slices.Sorted(maps.Keys(v.values)) {
			names = append(names, fmt.Sprintf("%q", n))
		}

		has = "it has " + strings.Join(names, ", ")
	}

	return nil, fmt.Errorf("the plan has no variable %q (%s)", name, has)
}

// unused are the names that no text referred to, in order.
func (v *variables) unused() []string {
	if v == nil {
		return nil
	}

	var res []string

	for _, name := range slices.Sorted(maps.Keys(v.values)) {
		if !v.used[name] {
			res = append(res, name)
		}
	}

	return res
}

// variableWarnings are the variables that nothing uses. The one of a plan that
// was written for many regions can be used in the files of another region.
func (p *DeploymentPlan) variableWarnings() []string {
	var res []string

	for _, name := range p.unusedVariables {
		w := fmt.Sprintf("variables: %q is not used in the plan", name)

		if dir := p.Inventory.Dir; dir != "" {
			w += fmt.Sprintf(" or in the files of its region (%s); the plans of other regions may use a variable of this name", dir)
		}

		res = append(res, w)
	}

	return res
}

// The forms of a value, for the messages.
const (
	formText   = "a text"
	formNumber = "a number"
	formBool   = "true or false"
	formList   = "a list"
	formBlock  = "a block"
)

// formOfValue says what the value of a variable is, without the value.
func formOfValue(n *yaml.Node) string {
	if n.Kind == yaml.SequenceNode {
		return formList
	}

	switch n.ShortTag() {
	case "!!str":
		return formText
	case "!!bool":
		return formBool
	}

	return formNumber
}

// formOfType says what a key of the type t takes.
func formOfType(t reflect.Type) string {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	switch t.Kind() {
	case reflect.String:
		return formText
	case reflect.Bool:
		return formBool
	case reflect.Struct, reflect.Map:
		return formBlock
	case reflect.Slice:
		items := map[string]string{formText: "texts", formNumber: "numbers", formBlock: "blocks"}[formOfType(t.Elem())]
		if items == "" {
			return formList
		}

		return formList + " of " + items
	}

	return formNumber
}

// shownReference is a wrong reference for an error, "" when there is nothing to
// show. It has only characters that a reference can have. At another one it
// ends, and without a } at the first space already: what comes after it is
// another text of the file, which can be a secret.
func shownReference(text string) string {
	if shown := closedReferenceRe.FindString(text); shown != "" {
		return shown
	}

	return openReferenceRe.FindString(text)
}

// atLine names a key in an error, with its line where the format tells it.
func atLine(path string, line int) string {
	if line == 0 {
		return where(path)
	}

	return fmt.Sprintf("%s (line %d)", where(path), line)
}
