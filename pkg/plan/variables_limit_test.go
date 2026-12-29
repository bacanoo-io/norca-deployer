// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// limitPlan is a plan with one variable, and with refs keys in the values of a
// binding that have the text use. block has more lines of the variables block.
func limitPlan(format Format, value, block, use string, refs int) string {
	var keys []string
	for i := range refs {
		keys = append(keys, fmt.Sprintf("k%d", i))
	}
	var b strings.Builder
	switch format {
	case FormatHCL:
		b.WriteString("variables {\n  v = " + value + "\n" + block + "}\ninventory {\n  masters {\n    host = \"10.0.0.1\"\n  }\n}\n" +
			"gitops {\n  enabled = true\n  binding \"w\" {\n    forgejo {\n      url = \"https://git.example.com/w.git\"\n    }\n    values {\n")
		for _, k := range keys {
			b.WriteString("      " + k + " = " + use + "\n")
		}
		b.WriteString("    }\n  }\n}\n")
	case FormatJSON:
		b.WriteString(`{"variables": {"v": ` + value + `}, "inventory": {"masters": [{"host": "10.0.0.1"}]}, "gitops": {"enabled": true, "bindings": [` +
			`{"name": "w", "forgejo": {"url": "https://git.example.com/w.git"}, "values": {"": 0`)
		for _, k := range keys {
			b.WriteString(`, "` + k + `": ` + use)
		}
		b.WriteString("}}]}}")
	default:
		b.WriteString("variables:\n  v: " + value + "\n" + block + keysPlanHead +
			"gitops:\n  enabled: true\n  bindings:\n    - name: w\n      forgejo: {url: \"https://git.example.com/w.git\"}\n      values:\n")
		for _, k := range keys {
			b.WriteString("        " + k + ": " + use + "\n")
		}
	}
	return b.String()
}

// smallLimit makes the limit about a sixteenth for a test, which cannot be a
// parallel one. TestParse_VariablesAtLimit has the real one.
func smallLimit(t *testing.T) {
	t.Helper()
	was := maxVariables
	maxVariables = variableLimit{items: 18_000, text: 1 << 20}
	t.Cleanup(func() { maxVariables = was })
}

// limitInError is the limit as an error has it.
func limitInError() string {
	return fmt.Sprintf("%d items of lists and %d MiB of text", maxVariables.items, maxVariables.text>>20)
}

// listOf is a list of n numbers, which every format reads.
func listOf(n int) string { return "[" + strings.TrimSuffix(strings.Repeat("7, ", n), ", ") + "]" }

// A region of 10,000 clients is the size that a plan has to load, and each of
// them can have a few lists from variables.
func TestVariables_LimitFitsRegion(t *testing.T) {
	const clients, items = 10_000, 29

	v := &variables{values: map[string]*yaml.Node{}, used: map[string]bool{}}
	list := &yaml.Node{Kind: yaml.SequenceNode}
	for range items {
		list.Content = append(list.Content, textNode(strings.Repeat("a", 50)))
	}
	if err := v.add("l", "", list, 1); err != nil {
		t.Fatal(err)
	}
	for i := range clients {
		if _, _, err := v.replace("${var.l}", "k", false); err != nil {
			t.Fatalf("client %d: %v", i, err)
		}
	}
}

// A plan at the real limit loads. HCL needs the most time for its size.
func TestParse_VariablesAtLimit(t *testing.T) {
	lists, text := listOf(maxVariables.items/20), `"`+strings.Repeat("a", maxVariables.text/16)+`"`
	for _, tt := range []struct {
		name   string
		format Format
		value  string
		refs   int
	}{
		{"lists, hcl", FormatHCL, lists, 19},
		{"lists, yaml", FormatYAML, lists, 19},
		{"texts, yaml", FormatYAML, text, 15},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mustParse(t, tt.format, limitPlan(tt.format, tt.value, "", `"${var.v}"`, tt.refs))
		})
	}
}

// What the variables bring into a plan has a limit, in every format. The plan
// at the limit loads, and one more reference is an error with its key.
func TestParse_VariablesLimit(t *testing.T) {
	smallLimit(t)
	items, text := listOf(maxVariables.items/20), `"`+strings.Repeat("a", maxVariables.text/16)+`"`
	tests := []struct {
		name       string
		value, use string
		fit        int // so many references fit beside the variable itself
	}{
		{"lists", items, `"${var.v}"`, 19},
		{"texts", text, `"${var.v}"`, 15},
		{"longer texts", text, `"a ${var.v}"`, 15},
		{"many in one text", text, `"${var.v}${var.v}${var.v}"`, 5},
	}
	for _, tt := range tests {
		for _, format := range []Format{FormatHCL, FormatYAML, FormatJSON} {
			t.Run(tt.name+", "+string(format), func(t *testing.T) {
				mustParse(t, format, limitPlan(format, tt.value, "", tt.use, tt.fit))

				_, err := Parse([]byte(limitPlan(format, tt.value, "", tt.use, tt.fit+1)), format, "")
				if err == nil {
					t.Fatal("no error above the limit")
				}
				// HCL has the keys in their order: k10 is before k2.
				key := fmt.Sprintf("values.k%d", tt.fit)
				if format == FormatHCL && tt.fit > 9 {
					key = "values.k9"
				}
				for _, want := range []string{key, `the variable "v"`, limitInError()} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("the error %.300q does not have %q", err, want)
					}
				}
			})
		}
	}
}

// The variables block counts too: an alias is short, as a reference is.
func TestParse_VariablesLimitOfAliases(t *testing.T) {
	smallLimit(t)
	block := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "  a%d: *v\n", i)
		}
		return b.String()
	}
	for name, value := range map[string]string{
		"list": "&v " + listOf(maxVariables.items/10),
		"text": "&v " + strings.Repeat("a", maxVariables.text/10),
	} {
		t.Run(name, func(t *testing.T) {
			mustParse(t, FormatYAML, limitPlan(FormatYAML, value, block(9), "", 0))

			_, err := Parse([]byte(limitPlan(FormatYAML, value, block(10), "", 0)), FormatYAML, "")
			if err == nil || !strings.Contains(err.Error(), "variables.a9 (line 12): ") || !strings.Contains(err.Error(), limitInError()) {
				t.Errorf("got %.300v", err)
			}
		})
	}

	// An alias in a list is short too.
	list := "&v " + strings.Repeat("a", maxVariables.text/10)
	_, err := Parse([]byte(limitPlan(FormatYAML, list, "  l: [*v, *v, *v, *v, *v, *v, *v, *v, *v, *v]\n", "", 0)), FormatYAML, "")
	if err == nil || !strings.Contains(err.Error(), "variables.l (line 3): ") {
		t.Errorf("aliases in a list: %.300v", err)
	}
}

// The limit is the one of the plan with all files of its inventory.
func TestLoadFromFile_VariablesLimitOfInventory(t *testing.T) {
	smallLimit(t)
	for _, ext := range []string{"yaml", "hcl"} {
		t.Run(ext, func(t *testing.T) {
			file := func(first, n int) string {
				var b strings.Builder
				for i := range n {
					if ext == "hcl" {
						fmt.Fprintf(&b, "clients {\n  host = \"10.0.1.%d\"\n  client_settings {\n    drivers = \"${var.l}\"\n  }\n}\n", first+i)
					} else {
						fmt.Fprintf(&b, "  - {host: 10.0.1.%d, client_settings: {drivers: \"${var.l}\"}}\n", first+i)
					}
				}
				if ext == "hcl" {
					return b.String()
				}
				return "clients:\n" + b.String()
			}
			load := func(n int) error {
				_, err := loadDir(t, map[string]string{
					"us-east/cluster.hcl":        "variables {\n  l = [\"docker\"" + strings.Repeat(`, "docker"`, maxVariables.items/10-1) + "]\n}\n" + dirPlan,
					"inventory/us-east/m.yaml":   "masters: [{host: 10.0.0.1}]\n",
					"inventory/us-east/a." + ext: file(1, 4),
					"inventory/us-east/b." + ext: file(5, n),
				})
				return err
			}
			// Four in the first file, five in the second one, and the variable.
			if err := load(5); err != nil && strings.Contains(err.Error(), limitInError()) {
				t.Errorf("at the limit: %.300v", err)
			}
			err := load(6)
			if err == nil {
				t.Fatal("no error above the limit")
			}
			for _, want := range []string{"us-east/b." + ext + ": ", "clients[5].client_settings.drivers", limitInError()} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the error %.300q does not have %q", err, want)
				}
			}
		})
	}
}

// The error comes before the memory is used.
func TestVariables_LimitUsesNoMemory(t *testing.T) {
	allocated := func(f func()) int {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		f()
		runtime.ReadMemStats(&after)
		return int(after.TotalAlloc - before.TotalAlloc)
	}

	// A copy of the list needs more than 2 MB, and one of the text 16 MiB. The regular expressions
	// need some 100 kB now and then: with -race they often lose the memory that they keep.
	const little = 1 << 20

	list := &yaml.Node{Kind: yaml.SequenceNode}
	for range maxVariables.items + 1 {
		list.Content = append(list.Content, textNode("a"))
	}
	text := textNode(strings.Repeat("a", maxVariables.text+1))
	long := textNode(strings.Repeat("a", maxVariables.text/2+1))

	for name, f := range map[string]func(v *variables) error{
		"list":        func(v *variables) error { _, _, err := v.replace("${var.list}", "k", false); return err },
		"text":        func(v *variables) error { _, _, err := v.replace("a ${var.text}", "k", false); return err },
		"list, block": func(v *variables) error { return v.add("a", "", list, 1) },
	} {
		v := &variables{values: map[string]*yaml.Node{"list": list, "text": text}, used: map[string]bool{}}
		var err error
		if n := allocated(func() { err = f(v) }); err == nil || n > little {
			t.Errorf("%s: %d bytes before the error %v", name, n, err)
		}
	}

	// The first of two texts fits, and the second does not.
	v := &variables{values: map[string]*yaml.Node{"long": long}, used: map[string]bool{}}
	var err error
	if n := allocated(func() { _, _, err = v.replace("${var.long}${var.long}", "k", false) }); err == nil || n > maxVariables.text {
		t.Errorf("two texts: %d bytes before the error %v", n, err)
	}
}
