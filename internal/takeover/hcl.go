// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// planWriter writes the structs of a plan as a file in HCL. It leaves out what is empty.
type planWriter struct {
	text strings.Builder

	// extraBlocks writes the texts in another language, such as extra, as blocks. A text
	// that a block cannot have needs a plan without them.
	extraBlocks bool
}

func (w *planWriter) write(s string) { w.text.WriteString(s) }

func (w *planWriter) String() string { return w.text.String() }

// body writes the keys of a struct.
func (w *planWriter) body(v reflect.Value, indent string) {
	for i := range v.NumField() {
		f := v.Type().Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if !f.IsExported() || name == "-" || v.Field(i).IsZero() {
			continue
		}
		if name == "" { // a struct whose keys belong to this one
			w.body(v.Field(i), indent)
			continue
		}
		w.key(name, v.Field(i), f.Tag.Get("plan") == "content", indent)
	}
}

func (w *planWriter) key(name string, v reflect.Value, content bool, indent string) {
	if v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	switch {
	case v.Kind() == reflect.Struct:
		w.write(indent + name + " {\n")
		w.body(v, indent+"  ")
		w.write(indent + "}\n")
	case v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Struct:
		if v.Type().Elem() == reflect.TypeFor[config.BackupDestinationConfig]() {
			name = "destination" // the block that HCL repeats for the list of YAML
		}
		for i := range v.Len() {
			w.key(name, v.Index(i), false, indent)
		}
	case content && w.extraBlocks:
		w.write(indent + name + " {\n")
		for line := range strings.Lines(strings.TrimSuffix(v.String(), "\n") + "\n") {
			if line != "\n" {
				line = indent + "  " + line
			}
			w.write(line)
		}
		w.write(indent + "}\n")
	case content:
		w.write(indent + name + " = " + quoteHCL(v.String()) + "\n")
	default:
		w.write(indent + name + " = " + planValue(v, indent) + "\n")
	}
}

// planValue is a value as it stands after a key.
func planValue(v reflect.Value, indent string) string {
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		return planValue(v.Elem(), indent)
	case reflect.String:
		// The deployer looks for its variables in a text. A second sign says that there is none.
		return quoteHCL(variableRe.ReplaceAllStringFunc(v.String(), func(s string) string { return "$" + s }))
	case reflect.Slice:
		items := make([]string, v.Len())
		for i := range items {
			items[i] = planValue(v.Index(i), indent)
		}
		return "[" + strings.Join(items, ", ") + "]"
	case reflect.Map:
		if v.Len() == 0 {
			return "{}"
		}
		values := map[string]string{}
		for _, k := range v.MapKeys() {
			values[k.String()] = planValue(v.MapIndex(k), indent+"  ")
		}
		var b strings.Builder
		b.WriteString("{\n")
		for _, k := range slices.Sorted(maps.Keys(values)) {
			b.WriteString(indent + "  " + quoteHCL(k) + " = " + values[k] + "\n")
		}
		return b.String() + indent + "}"
	}
	return fmt.Sprint(v.Interface())
}

var variableRe = regexp.MustCompile(`\$\{\s*var\s*\.`)

// quoteHCL is a text for a file of a plan, which two parsers read. The older one has no
// escape for the start of a template, and so its first sign is written as a number.
func quoteHCL(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteString(`\` + string(r))
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < ' ' || r == 0x7f, (r == '$' || r == '%') && strings.HasPrefix(s[i+1:], "{"):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
