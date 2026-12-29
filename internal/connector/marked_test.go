// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// unmarkedIn are the places that may use a name which runs a command on a node
// and does not say whether it reads. A name that ends in "/" is a directory.
var unmarkedIn = map[string][]string{
	"ExecuteCommand": {"internal/connector/", "internal/sshtest/", "internal/platform/windowsdir/windowsdirtest/"},
	"ExecuteStdout":  {"internal/connector/", "internal/sshtest/"},
	// These run over a preview too: the probe of the facts reads, and the
	// others are for the private files of a call of the norca program.
	"ExecuteAsUser": {"internal/connector/", "internal/host/probe.go"},
	"Cleanup":       {"internal/connector/", "internal/engine/cli.go"},
	"Cleaner":       {"internal/connector/"},
	"BelowPreview":  {"internal/connector/", "internal/engine/cli.go"},
}

// onlyOfThePackage are the names that mean something else in other packages,
// such as Cleanup of a test: they count only as connector.Cleanup.
var onlyOfThePackage = []string{"Cleanup", "Cleaner"}

// unmarked returns the uses of a name of unmarkedIn in a file, where the file
// may not use it. It goes by the name and not by the type of the receiver. So
// it finds a call through a variable of any interface, a method that is stored
// in a variable, and an interface of the file's own with such a method.
func unmarked(fset *token.FileSet, file *ast.File, path string) []string {
	var res []string
	report := func(n ast.Node, format string, args ...any) {
		res = append(res, fmt.Sprintf("%s:%d: %s", path, fset.Position(n.Pos()).Line, fmt.Sprintf(format, args...)))
	}
	pkg := ""
	for _, i := range file.Imports {
		if p, err := strconv.Unquote(i.Path.Value); err != nil || !strings.HasSuffix(p, "/internal/connector") {
			continue
		}
		pkg = "connector"
		if i.Name != nil {
			pkg = i.Name.Name
		}
		if pkg == "." {
			report(i, "the package connector is imported with a dot, so its functions cannot be found")
		}
	}
	declared := map[*ast.Ident]bool{} // methods that implement a connection
	ofThePackage := map[*ast.Ident]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl:
			declared[n.Name] = true
		case *ast.SelectorExpr:
			if x, ok := n.X.(*ast.Ident); ok && pkg != "" && x.Name == pkg {
				ofThePackage[n.Sel] = true
			}
		case *ast.Ident:
			allowed, known := unmarkedIn[n.Name]
			if !known || declared[n] || slices.Contains(onlyOfThePackage, n.Name) && !ofThePackage[n] {
				return true
			}
			if !slices.ContainsFunc(allowed, func(a string) bool {
				return path == a || strings.HasSuffix(a, "/") && strings.HasPrefix(path, a)
			}) {
				report(n, "%s does not say whether the command reads or changes the node", n.Name)
			}
		}
		return true
	})
	return res
}

// Every command on a node goes through Query, QueryStdout, Change or
// ChangeStdout. Another call is refused by a preview, but only on the node.
// The files are parsed and not built, so that those of every system count.
func TestNoUnmarkedCommand(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	files := 0
	for _, dir := range []string{"cmd", "internal", "pkg"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			files++
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			for _, u := range unmarked(fset, file, filepath.ToSlash(rel)) {
				t.Error(u)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if files < 100 {
		t.Errorf("%d files were read: the test does not find the module", files)
	}
	for name, allowed := range unmarkedIn {
		for _, a := range allowed {
			if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(a))); err != nil {
				t.Errorf("%s is allowed in a place that is gone: %v", name, err)
			}
		}
	}
}

// The test of the module finds each way to run a command without a mark.
func TestUnmarked_FindsEachWay(t *testing.T) {
	const head = "package engine\n\nimport \"example.com/x/internal/connector\"\n\n"
	for name, tt := range map[string]struct {
		text string
		path string
		want int
	}{
		"marked calls": {text: head + `func f(c connector.Connector) {
	_, _ = connector.Query(c, "id")
	_, _ = connector.QueryStdout(c, "id")
	_, _ = connector.Change(c, "the id", "id")
	_ = c.Close()
}`},
		"a variable of the interface type": {want: 1, text: head + `func f(c connector.Connector) { _, _ = c.ExecuteCommand("id") }`},
		"a field": {want: 1, text: head + `type t struct{ conn connector.Connector }

func (x *t) f() { _, _ = x.conn.ExecuteCommand("id") }`},
		"the function for the standard output": {want: 1, text: head + `func f(c connector.Connector) { _, _ = connector.ExecuteStdout(c, "id") }`},
		"the method of a runner":               {want: 1, text: head + `func f(c connector.StdoutRunner) { _, _ = c.ExecuteStdout("id") }`},
		"a method in a variable":               {want: 1, text: head + `func f(c connector.Connector) { run := c.ExecuteCommand; _, _ = run("id") }`},
		"an interface of its own": {want: 2, text: "package engine\n\n" + `type runner interface{ ExecuteCommand(string) (string, error) }

func f(c runner) { _, _ = c.ExecuteCommand("id") }`},
		"another name of the package": {want: 1, text: "package engine\n\nimport conn \"example.com/x/internal/connector\"\n\n" +
			`func f(c conn.Connector) { _ = conn.Cleanup(c, "rm x") }`},
		"a dot import": {want: 2, text: "package engine\n\nimport . \"example.com/x/internal/connector\"\n\n" +
			`func f(c Connector) { _, _ = ExecuteStdout(c, "id") }`},
		"the login user outside the probe": {want: 1, text: head + `func f(c connector.Connector) { _, _ = connector.ExecuteAsUser(c, "id") }`},
		"the login user in the probe": {path: "internal/host/probe.go",
			text: head + `func f(c connector.Connector) { _, _ = connector.ExecuteAsUser(c, "id") }`},
		"the wrapped connection":         {want: 1, text: head + `func f(c connector.Connector) { _ = connector.BelowPreview(c) }`},
		"a cleanup of the package's own": {text: head + `func f(t interface{ Cleanup(func()) }) { t.Cleanup(func() {}) }`},
		"a connection": {text: head + `type fake struct{}

func (fake) ExecuteCommand(string) (string, error) { return "", nil }`},
	} {
		t.Run(name, func(t *testing.T) {
			path := tt.path
			if path == "" {
				path = "internal/engine/new.go"
			}
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, path, tt.text, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			if got := unmarked(fset, file, path); len(got) != tt.want {
				t.Errorf("%d uses, want %d: %q", len(got), tt.want, got)
			}
		})
	}
}
