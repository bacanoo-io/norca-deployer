// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A setting without a key in the plan keeps its value on the way over the files, whatever signs
// it has.
func TestWrite_Extra(t *testing.T) {
	c, o := importable(t)
	values := []string{"${var.x}", "%{if}", "}", "{", "a\nb\n\nc", "<<EOT", "# x", "/* x", `\t`, `q"q`, "!env:HOME", " "}
	var text strings.Builder
	text.WriteString("client {\n")
	for i, v := range values {
		text.WriteString("odd" + strconv.Itoa(i) + " = " + strings.ReplaceAll(strconv.Quote(v), "{", `\u007b`) + "\n")
	}
	text.WriteString("}\n")
	c.Nodes[4].Config = append(c.Nodes[4].Config, ConfigFile{Path: "/etc/norca.d/z.hcl", Data: []byte(text.String())})
	res, err := Write(c, o)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := config.LoadFromFile(filepath.Join(o.Dir, PlanFile))
	if err != nil || res.NoProof != "" {
		t.Fatal(err, res.NoProof)
	}
	files := []ConfigFile{{Path: "extra", Data: []byte("client {\n" + loaded.Inventory.Clients[1].ClientSettings.Extra + "\n}\n")}}
	tree, err := ParseAgentConfig(files)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, l := range leavesOf(tree) {
		got[l.path] = l.node.Value
	}
	for i, v := range values {
		if s := got["client.odd"+strconv.Itoa(i)]; s != v {
			t.Errorf("got %q, want %q", s, v)
		}
	}
	// A block cannot have all of them.
	if text := filesOf(t, o.Dir)["inventory/eu/clients.hcl"]; !strings.Contains(text, "    extra = ") {
		t.Errorf("there is a block:\n%s", text)
	}
}
