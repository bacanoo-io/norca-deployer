// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// This program asks the agent of Norca how it reads its configuration, and
// writes the answers into three places of internal/takeover:
//
//   - agentkeys.txt: each key of the configuration with its type, and what
//     happens to it when two files have it. The program finds the keys in the
//     types of the agent, and the rest by merging small files.
//   - agentdefaults.txt: the values of the agent for the keys that no file has. What
//     it only decides later, where it uses the value, is not in it.
//   - testdata/agent/<case>/want.json: the settings that the agent has after it
//     read the files of the case. The tests compare with them. The files of the
//     cases with the name mixed are written by this program too.
//
// It needs the packages of the agent, and with them some hundred modules. So it
// is no part of the module of the deployer (a testdata directory is none), and it
// runs in the module of Norca:
//
//	cd ../norca/norca
//	go run <this directory>/main.go <the directory internal/takeover>
//
// Run it again when the configuration of the agent changes.
package main

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/command/agent"
)

func main() {
	if len(os.Args) != 2 {
		fail(fmt.Errorf("usage: main.go <the directory internal/takeover>"))
	}
	out := os.Args[1]
	keys := findKeys()
	var b strings.Builder
	b.WriteString("# The keys of the configuration of the agent. testdata/gen/main.go writes this file.\n")
	b.WriteString("# <key> <type> [<what happens to it when two files have it>]\n")
	for _, k := range keys {
		b.WriteString(strings.TrimSpace(k.path()+" "+k.kind+" "+k.rule(keys)) + "\n")
	}
	if err := os.WriteFile(filepath.Join(out, "agentkeys.txt"), []byte(b.String()), 0o644); err != nil {
		fail(err)
	}
	if err := os.WriteFile(filepath.Join(out, "agentdefaults.txt"), []byte(defaults(keys)), 0o644); err != nil {
		fail(err)
	}
	if err := writeMixed(filepath.Join(out, "testdata", "agent"), keys); err != nil {
		fail(err)
	}
	cases, err := filepath.Glob(filepath.Join(out, "testdata", "agent", "*"))
	if err != nil {
		fail(err)
	}
	for _, dir := range cases {
		if err := writeWant(dir); err != nil {
			fail(fmt.Errorf("%s: %w", dir, err))
		}
	}
}

// defaults are the keys that have a value without a file, each with it as a file would
// have it.
func defaults(keys []key) string {
	// The defaults for Consul are those of its library, which reads the environment.
	for _, v := range os.Environ() {
		if name, _, _ := strings.Cut(v, "="); strings.HasPrefix(name, "CONSUL_") || strings.HasPrefix(name, "VAULT_") {
			_ = os.Unsetenv(name)
		}
	}
	c := agent.DefaultConfig()
	var b strings.Builder
	b.WriteString("# The values of the agent for keys that no file has. testdata/gen/main.go writes this file.\n")
	for _, k := range keys {
		if k.kind == "block" || k.kind == "labeled" {
			continue
		}
		v := k.find(c)
		if !v.IsValid() || v.IsZero() || v.Kind() == reflect.Slice && v.Len() == 0 {
			// Only a zero of a key with this rule says more than no value. A pointer that
			// is not set is not in the file: the place that uses it knows what the agent
			// does without it.
			if k.rule(keys) != "zero" || !slices.Contains([]string{"bool", "int", "float", "string"}, k.kind) || !v.IsValid() && k.field.Kind() == reflect.Pointer {
				continue
			}
			if !v.IsValid() {
				v = reflect.Zero(k.field)
			}
		}
		if d, ok := v.Interface().(time.Duration); ok {
			v = reflect.ValueOf(d.String())
		}
		data, err := json.Marshal(v.Interface())
		if err != nil {
			fail(err)
		}
		b.WriteString(k.path() + " " + string(data) + "\n")
	}
	return b.String()
}

// writeMixed writes cases with the keys of the agent: three files that have
// about half of the keys each. The choice is the same in each run.
func writeMixed(dir string, keys []key) error {
	r := rand.New(rand.NewPCG(1, 2))
	for c := range 4 {
		files := filepath.Join(dir, fmt.Sprintf("mixed%d", c+1), "files")
		if err := os.MkdirAll(files, 0o755); err != nil {
			return err
		}
		for f := range 3 {
			var b strings.Builder
			b.WriteString("# testdata/gen/main.go writes this file.\n")
			mix(&b, r, "", keys)
			if err := os.WriteFile(filepath.Join(files, fmt.Sprintf("%d.hcl", f)), []byte(b.String()), 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

// mix writes some of the keys that are in the block parent.
func mix(b *strings.Builder, r *rand.Rand, parent string, keys []key) {
	for _, k := range keys {
		name, ok := strings.CutPrefix(k.path(), parent)
		if !ok || strings.Contains(name, ".") {
			continue
		}
		switch k.kind {
		case "block":
			if r.IntN(4) > 0 {
				b.WriteString(name + " {\n")
				mix(b, r, k.path()+".", keys)
				b.WriteString("}\n")
			}
		case "labeled":
			for _, label := range []string{"one", "two"} {
				if r.IntN(2) == 0 {
					fmt.Fprintf(b, "%s %q {\n", name, label)
					mix(b, r, k.path()+".", keys)
					b.WriteString("}\n")
				}
			}
		default:
			first, second, zero := k.values()
			// See under.
			if k.path() == "client.template.max_stale" {
				b.WriteString(name + " " + first + "\n")
			} else if r.IntN(2) == 0 {
				b.WriteString(name + " " + []string{first, second, zero}[r.IntN(3)] + "\n")
			}
		}
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}

// key is a key of the configuration: the names of its blocks and its own.
type key struct {
	names []string
	// labels says which of the names are blocks with a label.
	labels []bool
	kind   string
	// field is its type.
	field reflect.Type
}

func (k key) path() string { return strings.Join(k.names, ".") }

// findKeys walks the types of the agent.
func findKeys() []key {
	var res []key
	var walk func(t reflect.Type, at key)
	walk = func(t reflect.Type, at key) {
		for i := range t.NumField() {
			f := t.Field(i)
			name, option := nameOf(f)
			if name == "" || option == "key" {
				continue
			}
			k := key{names: append(slices.Clone(at.names), name), labels: slices.Clone(at.labels), field: f.Type}
			ft := f.Type
			for ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			switch ft.Kind() {
			case reflect.Struct:
				k.kind, k.labels = "block", append(k.labels, false)
				res = append(res, k)
				walk(ft, k)
				continue
			case reflect.Slice:
				et := ft.Elem()
				for et.Kind() == reflect.Pointer {
					et = et.Elem()
				}
				if et.Kind() == reflect.Struct {
					k.kind, k.labels = "labeled", append(k.labels, true)
					res = append(res, k)
					walk(et, k)
					continue
				}
				k.kind = "list"
			case reflect.Map:
				k.kind = "values"
				if ft.Elem().Kind() == reflect.String {
					k.kind = "texts"
				}
			case reflect.Bool:
				k.kind = "bool"
			case reflect.String:
				k.kind = "string"
			case reflect.Float64, reflect.Float32:
				k.kind = "float"
			case reflect.Int, reflect.Int64, reflect.Uint, reflect.Uint64, reflect.Int32, reflect.Uint32, reflect.Uint8:
				k.kind = "int"
			default:
				fail(fmt.Errorf("%s has the type %s, which this program does not know", k.path(), ft))
			}
			k.labels = append(k.labels, false)
			res = append(res, k)
		}
	}
	walk(reflect.TypeFor[agent.Config](), key{})
	return res
}

// file is a configuration with one key.
func (k key) file(value string) string { return k.under("one", k.names[len(k.names)-1]+" "+value) }

// under is a text in the block of the key, whose blocks with a label have this one.
func (k key) under(label, text string) string {
	last := len(k.names) - 1
	var b strings.Builder
	for i, n := range k.names[:last] {
		b.WriteString(n)
		if k.labels[i] {
			b.WriteString(` "` + label + `"`)
		}
		b.WriteString(" {\n")
	}
	b.WriteString(text + "\n" + strings.Repeat("}\n", last))
	// The agent leaves out a template block that has nothing beside wait_bounds.
	if strings.HasPrefix(k.path(), "client.template.wait_bounds") {
		b.WriteString("client {\n template {\n max_stale = \"3h\"\n}\n}\n")
	}
	return b.String()
}

// rule finds out by a merge what the agent does with a key that two files have.
// Without a rule the value of the later file counts, unless it is a zero (false,
// 0, "", an empty list).
//
//	zero     also a zero of the later file counts
//	true     a true stays, whatever the later file says
//	append   a list gets the values of both files
//	add      a map gets the keys of both files
//
// For a block without a rule the keys of both files count:
//
//	replace  the block of the later file takes the place of the other one
//
// For blocks with a label without a rule those of both files count, and the
// keys of two with the same label too:
//
//	append   two with the same label stay two
//	list     those of the later file take the place of all others
//	entry    one of the later file takes the place of the one with its label
func (k key) rule(keys []key) string {
	merged := func(files ...string) string {
		c, err := merge(files)
		if err != nil {
			fail(fmt.Errorf("%s: %w", k.path(), err))
		}
		return k.shown(c)
	}
	switch k.kind {
	case "block":
		return k.blockRule(keys)
	case "labeled":
		one := k.children(keys)[0]
		first, _, _ := one.values()
		text := one.names[len(one.names)-1] + " " + first
		c, err := merge([]string{one.under("one", text), one.under("two", text)})
		if err != nil {
			fail(err)
		}
		if n := k.count(c); n == 1 {
			return "list"
		}
		if c, err = merge([]string{one.under("one", text), one.under("one", text)}); err != nil {
			fail(err)
		}
		if k.count(c) == 2 {
			return "append"
		}
		if k.blockRule(keys) == "replace" {
			return "entry"
		}
		return ""
	}
	for _, p := range keys {
		if p.kind == "labeled" && strings.HasPrefix(k.path(), p.path()+".") && p.rule(keys) == "append" {
			return "" // the two blocks stay two
		}
	}
	first, second, zero := k.values()
	a, b := merged(k.file(first)), merged(k.file(second))
	if a == b {
		fail(fmt.Errorf("%s: the agent does not keep the value", k.path()))
	}
	got := merged(k.file(first), k.file(second))
	var rule string
	switch both := strings.Contains(got, trim(a)) && strings.Contains(got, trim(b)); {
	case got == b:
	case got == a && k.kind == "bool":
		return "true"
	case k.kind == "list" && both:
		return "append"
	case (k.kind == "texts" || k.kind == "values") && both:
		return "add"
	default:
		fail(fmt.Errorf("%s: %s and %s become %s, which has no rule", k.path(), a, b, got))
	}
	if z := merged(k.file(zero)); z != a && merged(k.file(first), k.file(zero)) == z {
		rule = "zero"
	}
	return rule
}

// children are the keys in a block, those in its blocks behind its own.
func (k key) children(keys []key) []key {
	var own, others []key
	for _, c := range keys {
		if !strings.HasPrefix(c.path(), k.path()+".") || c.kind == "block" || c.kind == "labeled" {
			continue
		}
		if len(c.names) == len(k.names)+1 {
			own = append(own, c)
		} else {
			others = append(others, c)
		}
	}
	return append(own, others...)
}

// blockRule looks whether a key of the first file is still there when the
// second file has the block with another key.
func (k key) blockRule(keys []key) string {
	children := k.children(keys)
	if len(children) == 0 {
		return ""
	}
	one := children[0]
	first, _, _ := one.values()
	files := []string{one.file(first)}
	if len(children) > 1 {
		two := children[len(children)-1]
		_, second, _ := two.values()
		label := "one"
		if k.kind == "block" {
			label = "two"
		}
		files = append(files, two.under(label, two.names[len(two.names)-1]+" "+second))
	} else {
		files = append(files, one.under("one", ""))
	}
	c, err := merge(files)
	if err != nil {
		fail(err)
	}
	alone, err := merge(files[:1])
	if err != nil {
		fail(err)
	}
	if one.shown(c) != one.shown(alone) {
		return "replace"
	}
	return ""
}

func trim(s string) string { return strings.Trim(s, "[]{}") }

func (k key) values() (first, second, zero string) {
	switch k.kind {
	case "bool":
		return "= true", "= false", "= false"
	case "int", "float":
		return "= 5", "= 6", "= 0"
	case "list":
		return `= ["1h"]`, `= ["2h"]`, "= []"
	case "texts", "values":
		return "{\n a = \"1h\"\n}", "{\n b = \"2h\"\n}", "{}"
	}
	return `= "1h"`, `= "2h"`, `= ""`
}

// merge reads the files as the agent does, each one after the other.
func merge(files []string) (*agent.Config, error) {
	dir, err := os.MkdirTemp("", "agentkeys")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	res := &agent.Config{}
	for i, text := range files {
		p := filepath.Join(dir, fmt.Sprintf("%d.hcl", i))
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			return nil, err
		}
		c, err := agent.LoadConfig(p)
		if err != nil {
			return nil, err
		}
		res = res.Merge(c)
	}
	return res, nil
}

// shown is the value of the key in a configuration.
func (k key) shown(c *agent.Config) string {
	v := k.find(c)
	if !v.IsValid() {
		return "<none>"
	}
	data, err := json.Marshal(v.Interface())
	if err != nil {
		fail(err)
	}
	return string(data)
}

// count is how many blocks with a label a configuration has.
func (k key) count(c *agent.Config) int {
	v := k.find(c)
	if !v.IsValid() {
		return 0
	}
	return v.Len()
}

func (k key) find(c *agent.Config) reflect.Value {
	v := reflect.ValueOf(c)
	for _, n := range k.names {
		v = follow(v)
		if v.IsValid() && v.Kind() == reflect.Slice {
			if v.Len() == 0 {
				return reflect.Value{}
			}
			v = follow(v.Index(0))
		}
		if !v.IsValid() {
			return v
		}
		v = fieldOf(v, n)
	}
	return follow(v)
}

func follow(v reflect.Value) reflect.Value {
	for v.IsValid() && v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	return v
}

// nameOf is the name of a field in a file, "" for one that no file can have.
func nameOf(f reflect.StructField) (name, option string) {
	tag := f.Tag.Get("hcl")
	if own := f.Tag.Get("hcl1"); own != "" {
		tag = own
	}
	name, option, _ = strings.Cut(tag, ",")
	if name == "-" || option == "unusedKeys" || !f.IsExported() {
		return "", ""
	}
	return name, option
}

func fieldOf(v reflect.Value, name string) reflect.Value {
	for i := range v.NumField() {
		if n, _ := nameOf(v.Type().Field(i)); n == name {
			return valueOf(v, i)
		}
	}
	return reflect.Value{}
}

// valueOf is the value that the agent works with. A time is a text in the file,
// and the agent has it in a field beside the text, which it does not always
// merge with it.
func valueOf(v reflect.Value, i int) reflect.Value {
	field, text := v.Field(i), v.Field(i)
	base, ok := strings.CutSuffix(v.Type().Field(i).Name, "HCL")
	if !ok || text.Kind() != reflect.String {
		return field
	}
	sibling := v.FieldByName(base)
	if !sibling.IsValid() {
		return field
	}
	d, isTime := follow(sibling), false
	if d.IsValid() {
		_, isTime = d.Interface().(time.Duration)
	}
	if !isTime || d.Int() == 0 {
		return field
	}
	return reflect.ValueOf(time.Duration(d.Int()).String())
}

// writeWant writes what the agent has after it read the files of a case. The
// file args has the arguments of -config; without it that is the directory files.
func writeWant(dir string) error {
	args := []string{"files"}
	if list, err := os.ReadFile(filepath.Join(dir, "args")); err == nil {
		args = strings.Fields(string(list))
	}
	res := &agent.Config{}
	for _, a := range args {
		c, err := agent.LoadConfig(filepath.Join(dir, a))
		if err != nil {
			return err
		}
		res = res.Merge(c)
	}
	want := tree(reflect.ValueOf(res))
	data, err := json.MarshalIndent(want, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "want.json"), append(data, '\n'), 0o644)
}

// tree is a configuration with the names of its keys, without what is not set.
func tree(v reflect.Value) any {
	v = follow(v)
	switch v.Kind() {
	case reflect.Invalid:
		return nil
	case reflect.Struct:
		res := map[string]any{}
		for i := range v.NumField() {
			f := v.Type().Field(i)
			name, option := nameOf(f)
			if name == "" || option == "key" {
				continue
			}
			field := valueOf(v, i)
			// A pointer that is set counts with a zero too.
			if field.Kind() != reflect.Pointer && field.IsZero() {
				continue
			}
			if value := tree(field); value != nil {
				res[name] = value
			}
		}
		if len(res) == 0 {
			return nil
		}
		return res
	case reflect.Slice:
		if v.Len() == 0 {
			return nil
		}
		et := v.Type().Elem()
		for et.Kind() == reflect.Pointer {
			et = et.Elem()
		}
		if et.Kind() == reflect.Struct {
			// Two can have the same label.
			res := map[string][]any{}
			for i := range v.Len() {
				e := follow(v.Index(i))
				res[labelOf(e)] = append(res[labelOf(e)], tree(e))
			}
			return res
		}
		var res []any
		for i := range v.Len() {
			res = append(res, v.Index(i).Interface())
		}
		return res
	case reflect.Map:
		if v.Len() == 0 {
			return nil
		}
		names := v.MapKeys()
		sort.Slice(names, func(i, j int) bool { return names[i].String() < names[j].String() })
		res := map[string]any{}
		for _, n := range names {
			res[n.String()] = v.MapIndex(n).Interface()
		}
		return res
	}
	return v.Interface()
}

func labelOf(v reflect.Value) string {
	for i := range v.NumField() {
		if strings.HasSuffix(v.Type().Field(i).Tag.Get("hcl"), ",key") {
			return v.Field(i).String()
		}
	}
	return ""
}
