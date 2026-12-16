// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
)

// largeTree is a tree of namespaces namespaces with jobs jobs and
// variables Variables each.
func largeTree(namespaces, jobs, variables int) fstest.MapFS {
	fsys := fstest.MapFS{
		"workbook.hcl": {Data: []byte("workbook {\n  name    = \"large\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n")},
	}
	for n := range namespaces {
		ns := fmt.Sprintf("ns%03d", n)
		fsys["cluster/namespaces/"+ns+".namespace.hcl"] = &fstest.MapFile{Data: fmt.Appendf(nil, "namespace %q {\n  description = \"team %d\"\n}\n", ns, n)}
		for j := range jobs {
			fsys[fmt.Sprintf("namespaces/%s/jobs/job%03d.norca.hcl", ns, j)] = &fstest.MapFile{Data: fmt.Appendf(nil,
				"job \"job%03d\" {\n  type        = \"service\"\n  datacenters = [\"*\"]\n\n  group \"g\" {\n    count = 2\n\n    task \"t\" {\n      driver = \"docker\"\n\n      config {\n        image = \"registry.example/app:%d\"\n      }\n\n      resources {\n        cpu    = 100\n        memory = 128\n      }\n    }\n  }\n}\n", j, j)}
		}
		for v := range variables {
			fsys[fmt.Sprintf("namespaces/%s/variables/var%03d.var.hcl", ns, v)] = &fstest.MapFile{Data: fmt.Appendf(nil,
				"variable \"var%03d\" {\n  path = \"%s/app/var%03d\"\n\n  items {\n    level = \"info\"\n  }\n}\n", v, ns, v)}
		}
	}
	return fsys
}

// A tree of thousands of files loads and builds into one stack per
// namespace, each with its files.
func TestLargeTree(t *testing.T) {
	t.Parallel()

	fsys := largeTree(50, 40, 20) // 3051 files
	tr, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}
	stacks, err := Build(tr, "global", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(stacks) != 51 {
		t.Fatalf("%d stacks", len(stacks))
	}
	if err := CheckSyntax(stacks); err != nil {
		t.Fatal(err)
	}
}

// BenchmarkLoadBuild measures reading and building a large tree.
//
//	go test -run '^$' -bench LoadBuild -benchmem ./internal/tree
func BenchmarkLoadBuild(b *testing.B) {
	for _, size := range []struct{ namespaces, jobs, variables int }{{10, 20, 10}, {50, 40, 20}, {200, 50, 20}} {
		fsys := largeTree(size.namespaces, size.jobs, size.variables)
		b.Run(fmt.Sprintf("files=%d", len(fsys)), func(b *testing.B) {
			for b.Loop() {
				tr, err := Load(fsys)
				if err != nil {
					b.Fatal(err)
				}
				stacks, err := Build(tr, "global", nil, nil)
				if err != nil {
					b.Fatal(err)
				}
				if err := CheckSyntax(stacks); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// A namespace of more objects than one release takes is refused when the
// tree is built, before anything is sent.
func TestLargeNamespaceIsRefused(t *testing.T) {
	t.Parallel()

	tr, err := Load(largeTree(1, MaxReleaseResources, 1))
	if err != nil {
		t.Fatal(err)
	}
	_, err = Build(tr, "global", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "the stack workbook-ns-ns000 has 257 objects") || !strings.Contains(err.Error(), "at most 256") {
		t.Fatalf("Build: %v", err)
	}

	tr, err = Load(largeTree(1, MaxReleaseResources, 0))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Build(tr, "global", nil, nil); err != nil {
		t.Fatalf("256 objects: %v", err)
	}
}
