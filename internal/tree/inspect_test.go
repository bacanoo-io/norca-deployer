// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

// graphTree is the sample tree with a written stack whose release web
// waits for db (depends_on) and reads cache (module.cache).
func graphTree(t *testing.T) (*Tree, []*Stack) {
	t.Helper()

	fsys := sampleTree()
	add := func(p, data string) { fsys[p] = &fstest.MapFile{Data: []byte(data)} }

	add("stacks/data/stack.hcl", "rigger {\n  name   = \"data\"\n  region = \"eu-1\"\n}\n\n"+
		"module \"db\" {\n  source = \"./modules/postgres\"\n}\n\n"+
		"module \"cache\" {\n  source = \"./modules/postgres\"\n}\n\n"+
		"module \"web\" {\n  source     = \"./modules/postgres\"\n  values     = { cache = module.cache.address }\n  depends_on = [module.db]\n}\n")
	add("modules/postgres/metadata.hcl", "module {\n  name = \"postgres\"\n}\n")

	tr, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}

	stacks, err := Build(tr, "eu-1", nil, testResolver())
	if err != nil {
		t.Fatal(err)
	}

	return tr, stacks
}

func TestGraph(t *testing.T) {
	t.Parallel()

	tr, stacks := graphTree(t)
	graph := Graph(tr, stacks)

	for format, want := range map[string][]string{
		"text":    {"1. workbook-cluster", "   - workbook-cluster", "2. workbook-ns-apps", "   - workbook-apps", "4. data", "   - web (after cache, db)"},
		"dot":     {`"data/db" -> "data/web";`, `"data/cache" -> "data/web";`, `"workbook-cluster/workbook-cluster" -> "workbook-ns-apps/workbook-apps" [style=dashed];`},
		"mermaid": {"flowchart LR", "data__db --> data__web", "workbook_ns_apps__ -.-> workbook_ns_web__"},
	} {
		var out bytes.Buffer
		if err := RenderGraph(&out, graph, format); err != nil {
			t.Fatal(err)
		}

		for _, w := range want {
			if !strings.Contains(out.String(), w) {
				t.Errorf("%s has no %q:\n%s", format, w, out.String())
			}
		}
	}

	if err := RenderGraph(&bytes.Buffer{}, graph, "svg"); err == nil {
		t.Error("an unknown format is not refused")
	}
}

func TestTouchedBy(t *testing.T) {
	t.Parallel()

	tr, stacks := graphTree(t)

	touched := TouchedBy(tr, stacks, []string{
		"cluster/acl/policies/developer.acl.hcl",
		"namespaces/apps/jobs/api.norca.hcl",
		"namespaces/apps/secrets/api/db.hcl",
		"modules/postgres/metadata.hcl",
		"workbook.hcl",
		"_ignore.hcl",
		"README.md",
	})

	want := []string{
		"cluster/acl/policies/developer.acl.hcl [workbook-cluster] acl-policy",
		"namespaces/apps/jobs/api.norca.hcl [workbook-ns-apps] job",
		"namespaces/apps/secrets/api/db.hcl [workbook-ns-apps] secret",
		"modules/postgres/metadata.hcl [data] ",
		"workbook.hcl [workbook-cluster workbook-ns-apps workbook-ns-web data] ",
		"_ignore.hcl [workbook-cluster workbook-ns-apps workbook-ns-web data] ",
		"README.md [] ",
	}

	if len(touched) != len(want) {
		t.Fatalf("%d paths touched, want %d", len(touched), len(want))
	}

	for i, tc := range touched {
		got := tc.Path + " [" + strings.Join(tc.Stacks, " ") + "] " + tc.Kind
		if got != want[i] {
			t.Errorf("touched %d = %q, want %q", i, got, want[i])
		}
	}
}

func TestRunner_RunsAndDrift(t *testing.T) {
	t.Parallel()

	api := statusAPI{"/v1/objects/rigger.norca.io/Operation": `[` +
		`{"Name":"op-1","Spec":{"stack":"workbook-ns-apps","action":"apply"},"Status":{"phase":"Succeeded","startedAt":"2026-11-28T10:00:00Z"}},` +
		`{"Name":"op-2","Spec":{"stack":"workbook-ns-apps","action":"destroy"},"Status":{"phase":"Failed","startedAt":"2026-11-28T11:00:00Z","error":"in use"}},` +
		`{"Name":"op-3","Spec":{"stack":"other","action":"apply"},"Status":{"phase":"Running","startedAt":"2026-11-28T12:00:00Z"}}]`}
	r := &Runner{Client: api, Tree: "acme"}

	runs, err := r.Runs(context.Background(), []*Stack{testStack()})
	if err != nil || len(runs) != 2 || runs[0].Name != "op-2" || runs[1].Name != "op-1" {
		t.Fatalf("runs %+v, %v", runs, err)
	}

	var out bytes.Buffer

	RenderRuns(&out, runs)

	if !strings.Contains(out.String(), "destroy   Failed       op-2: in use") {
		t.Errorf("runs:\n%s", out.String())
	}

	states := []*StackState{{Stack: "workbook-ns-apps", Status: &gitops.StackStatus{Releases: []gitops.ReleaseStatus{
		{Revision: gitops.Revision{Release: gitops.ReleaseRef{Namespace: "apps", Name: "workbook-apps"}, Number: 3}},
	}}}}

	out.Reset()

	if RenderDrift(&out, states) || !strings.Contains(out.String(), "no drift") {
		t.Errorf("no drift:\n%s", out.String())
	}

	states[0].Status.Releases[0].Drift = []gitops.Drift{{Kind: "job", Name: "api", Detail: "modified"}}

	out.Reset()

	if !RenderDrift(&out, states) || !strings.Contains(out.String(), "~ job api: modified") {
		t.Errorf("drift:\n%s", out.String())
	}
}
