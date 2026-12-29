// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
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
// spoils an output in JSON. So no package that an apply uses prints by itself: the
// test follows the imports of this one. The places that name the standard output
// or error are those that use it when nobody gave another writer.
func TestNoDirectPrint(t *testing.T) {
	allowed := map[string]bool{
		"internal/engine/output.go: os.Stdout": true, "internal/state/state.go: os.Stdout": true, "internal/platform/step/exec.go: os.Stdout": true,
		"internal/platform/scripts/scripts.go: os.Stdout": true,
		"internal/artifacts/artifacts.go: os.Stdout":      true, // Resolver.SetLog
		"internal/connector/hostkeys.go: os.Stderr":       true, // HostKeys.OnNew
	}
	const module = "github.com/bacanoo-io/norca-deployer/"
	root, seen, fset := filepath.Join("..", ".."), map[string]bool{}, token.NewFileSet()
	var look func(dir string)
	look = func(dir string) {
		if seen[dir] {
			return
		}
		seen[dir] = true
		files, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(dir), "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("%s: %d files, %v", dir, len(files), err)
		}
		for _, name := range files {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			for _, imp := range file.Imports {
				if pkg, ok := strings.CutPrefix(strings.Trim(imp.Path.Value, `"`), module); ok {
					look(pkg)
				}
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
				used := x.Name + "." + s.Sel.Name
				switch used {
				case "fmt.Print", "fmt.Printf", "fmt.Println", "os.Stdout", "os.Stderr", "log.Print", "log.Printf", "log.Println":
				default:
					return true
				}
				if !allowed[dir+"/"+filepath.Base(name)+": "+used] {
					t.Errorf("%s: %s", fset.Position(n.Pos()), used)
				}
				return true
			})
		}
	}
	look("internal/engine")
	for _, dir := range []string{"internal/artifacts", "internal/connector", "internal/gitops", "internal/host", "internal/state", "internal/platform/step"} {
		if !seen[dir] {
			t.Errorf("%s was not looked at", dir)
		}
	}
}
