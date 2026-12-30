// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/state"
)

// localWriters are the functions of this package that write files of the machine
// of the deployer without its store, and why a run that only reads writes nothing
// with them. "own": in the temporary directory of such a run. "refuses": it looks
// at Runner.reading, see TestReading_LocalWriters. "opens": it opens a file that is
// there for writing, to learn whether that works, and writes nothing into it, see the
// same test. "apply": only code that such a
// run does not reach calls it; the tests of a plan compare the directory of the plan.
var localWriters = map[string]string{
	"Runner.openReadOnly":   "own",
	"Runner.closeReadOnly":  "own",
	"NewMachines":           "own", // the host keys that an import sees first
	"Machines.Close":        "own",
	"removeOldReadDirs":     "own",
	"syncRiggerLock":        "own",
	"Runner.riggerStackDir": "own",

	"Runner.marker":      "refuses",
	"Runner.riggerNodes": "refuses",
	"setAside":           "refuses", // its callers, forgetEarlierCluster and savePKI

	"notWritable": "opens",

	"Runner.savePKI":              "apply",
	"Runner.saveLibvirtCA":        "apply",
	"Runner.issueLocalClientCert": "apply",
	// EnsureLinkCA with ReportOnly, see TestPreviewCluster_LinkCA.
	"createLinkRoot": "apply", "writeNewFile": "apply", "linkCADirFiles.moveNextToRoot": "apply",
	"linkCADirFiles.prepareNext": "apply", "linkCADirFiles.replaceRoot": "apply", "linkCADirFiles.writeRotation": "apply",
	"linkCADirFiles.moveNewKey": "apply", "linkCADirFiles.moveNewCert": "apply", "dropNextFile": "apply",
	// caRotationFiles has another disk when it is readOnly, see TestCARotationFiles_ReadOnly.
	"localCADisk.write": "refuses", "localCADisk.rename": "refuses", "localCADisk.remove": "refuses",
	"caRotationFiles.takeLock": "refuses", "lockFile": "refuses",
	// The commands pki issue-node-ca and pki issue-intermediate.
	"IssueNodeCA": "apply", "IssueIntermediate": "apply",
	// The command restore, which keeps its copy of the backup.
	"restoreRun.fetch": "apply", "restoreRun.forgetCopy": "apply", "restoreRun.storeAccess": "apply",
}

// Whoever adds a local write has to say why a plan does not do it.
func TestLocalWriters(t *testing.T) {
	writing := []string{"Mkdir", "MkdirAll", "MkdirTemp", "WriteFile", "Remove", "RemoveAll", "Rename", "Create", "CreateTemp",
		"OpenFile", "Chmod", "Chown", "Chtimes", "Symlink", "Link", "Truncate", "CopyFS"}
	writingState := []string{"MoveFile", "RemoveFile"}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			ast.Inspect(d, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if pkg, ok := sel.X.(*ast.Ident); ok && (pkg.Name == "os" && slices.Contains(writing, sel.Sel.Name) ||
					pkg.Name == "state" && slices.Contains(writingState, sel.Sel.Name)) {
					found[declName(d)] = true
				}
				return true
			})
		}
	}
	for name := range found {
		if localWriters[name] == "" {
			t.Errorf("%s writes local files: say in localWriters why a run that only reads does not", name)
		}
	}
	for name := range localWriters {
		if !found[name] {
			t.Errorf("%s writes no local file any more", name)
		}
	}
	if t.Failed() {
		t.Logf("found %q", slices.Sorted(maps.Keys(found)))
	}
}

func declName(d ast.Decl) string {
	f, ok := d.(*ast.FuncDecl)
	if !ok {
		return "a declaration"
	}
	if f.Recv == nil {
		return f.Name.Name
	}
	typ := f.Recv.List[0].Type
	if star, ok := typ.(*ast.StarExpr); ok {
		typ = star.X
	}
	return typ.(*ast.Ident).Name + "." + f.Name.Name
}

func TestReading_LocalWriters(t *testing.T) {
	r, _, _ := bootstrapRunner(t, bootstrapPlan+"\nrigger:\n  stack: |\n    rigger {\n      name = \"platform\"\n    }\n")
	files := map[string]string{
		riggerNodesFile: "old", "rigger-stack/" + riggerLockFile: "# lock\n", "rigger-stack/stack.hcl": "old",
	}
	for _, kind := range earlierClusterRecords {
		files[kind+"/a"] = "digest\n"
	}
	writeFiles(t, r.store.Path("."), files)
	before := dirTree(t, r.plan.BaseDir())
	if err := r.openReadOnly(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer r.closeReadOnly()

	_, save := r.marker("namespaces", "x")
	save("digest")
	if _, err := r.riggerNodes(r.plan.Rigger); err != nil {
		t.Error(err)
	}
	if err := r.forgetEarlierCluster(); !errors.Is(err, state.ErrReadOnly) {
		t.Errorf("forgetEarlierCluster: %v", err)
	}
	there, gone := r.store.Path(riggerNodesFile), r.store.Path("gone")
	if path, err := notWritable(there, gone, filepath.Join(gone, "a", "b")); path != "" || err != nil {
		t.Errorf("notWritable: %s: %v", path, err)
	}
	dir, err := r.riggerStackDir("", r.plan.Rigger.Stack)
	if err != nil {
		t.Fatal(err)
	}
	if err := syncRiggerLock(t.Context(), r.riggerPacker(), dir); err != nil {
		t.Error(err)
	}
	if rel, err := filepath.Rel(r.reading.dir, dir); err != nil || !filepath.IsLocal(rel) {
		t.Errorf("the stack is in %s", dir)
	}
	sameTree(t, before, dirTree(t, r.plan.BaseDir()))
	r.closeReadOnly()
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s stays: %v", dir, err)
	}
}
