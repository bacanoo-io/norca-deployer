// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// What a runner says goes to its Out alone, also from the parts of a node that
// other packages provision, and is the same text as on the standard output.
func TestRunner_Out(t *testing.T) {
	prepare := func(out *bytes.Buffer) string {
		plan := loadPlan(t, previewPlan+`
scripts:
  - {name: hello, phase: pre_install, inline: "echo hello"}
`)
		r := previewRunner(t, plan)
		if out != nil {
			r.Out = out
		}
		tg := r.targets(plan.Inventory.Masters, true)[0]
		h := newPreviewHost(plan, tg.node.Arch, debianProbe)
		h.fresh = true
		h.answer = func(cmd string) (string, error, bool) {
			return "hello\n", nil, strings.Contains(cmd, "timeout")
		}
		r.connect = func(*config.NodeConfig) (connector.Connector, error) { return h, nil }
		return captureStdout(t, func() {
			if err := r.prepareNode(tg); err != nil {
				t.Fatal(err)
			}
		})
	}
	var out bytes.Buffer
	if got := prepare(&out); got != "" {
		t.Errorf("on the standard output: %q", got)
	}
	for _, want := range []string{"Connecting (", "Running script hello", "       | hello\n", "Provisioned (changed)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in:\n%s", want, out.String())
		}
	}
	if got := prepare(nil); got != out.String() {
		t.Errorf("without Out:\n%s\nwith it:\n%s", got, out.String())
	}
}

// A print past Runner.Out reaches the user of a command that only reads, and
// spoils an output in JSON. The places that name the standard output are those
// that use it when nobody gave another writer.
func TestNoDirectPrint(t *testing.T) {
	allowed := map[string]bool{
		"engine/output.go: os.Stdout": true, "state/state.go: os.Stdout": true, "platform/step/exec.go: os.Stdout": true,
		"platform/scripts/scripts.go: os.Stdout": true,
	}
	for _, dir := range []string{"engine", "platform", "state"} {
		err := filepath.WalkDir(filepath.Join("..", dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(n ast.Node) bool {
				s, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				x, ok := s.X.(*ast.Ident)
				if !ok {
					return true
				}
				name := x.Name + "." + s.Sel.Name
				switch name {
				case "fmt.Print", "fmt.Printf", "fmt.Println", "os.Stdout", "os.Stderr":
				default:
					return true
				}
				rel, _ := filepath.Rel("..", path)
				if !allowed[fmt.Sprintf("%s: %s", filepath.ToSlash(rel), name)] {
					t.Errorf("%s: %s", fset.Position(n.Pos()), name)
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
