// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// legacyRepo is fleetRepo with a namespace legacy in the fleet and an
// _ignore.hcl of the region eu holding paths.
func legacyRepo(paths string) fstest.MapFS {
	repo := fleetRepo()
	repo["platform/workbook/fleet/namespaces/legacy/jobs/old.norca.hcl"] = &fstest.MapFile{Data: []byte(`job "old" {}`)}
	repo["platform/workbook/fleet/namespaces/legacy/variables/cfg.var.hcl"] = &fstest.MapFile{Data: []byte(`variable "cfg" {}`)}
	repo[regionDir+"/"+ignoreFile] = &fstest.MapFile{Data: []byte("paths = " + paths + "\n")}

	return repo
}

// _ignore.hcl drops a file of a layer, and a directory ending in / drops
// everything below it; an entry that matches nothing is a warning.
func TestIgnore_File(t *testing.T) {
	t.Parallel()

	repo := legacyRepo(`["cluster/quotas/apps.quota.hcl", "namespaces/legacy/", "cluster/x.hcl"]`)
	delete(repo, regionDir+"/cluster/quotas/apps.quota.hcl")

	tr, err := LoadAt(repo, regionDir)
	if err != nil {
		t.Fatal(err)
	}

	if clusterFile(tr, "cluster/quotas/apps.quota.hcl") != nil {
		t.Fatal("the ignored quota of the fleet is in the workbook")
	}

	for _, ns := range tr.Namespaces {
		if ns.Name == "legacy" {
			t.Fatalf("the ignored namespace legacy is in the workbook: %+v", ns)
		}
	}

	if !slices.Contains(tr.Warnings, "_ignore.hcl: cluster/x.hcl is in no layer") {
		t.Fatalf("warnings %v", tr.Warnings)
	}

	// Only the root directory holds _ignore.hcl: a layer's would be read as
	// the root's, and one in a directory of the root is refused too.
	const want = "_ignore.hcl is read only in the root directory"

	repo["platform/workbook/fleet/"+ignoreFile] = &fstest.MapFile{Data: []byte("paths = []\n")}
	if _, err := LoadAt(repo, regionDir); err == nil || !strings.Contains(err.Error(), "../../fleet/_ignore.hcl: "+want) {
		t.Fatalf("an _ignore.hcl of a layer: %v", err)
	}

	fsys := sampleTree()
	fsys["cluster/"+ignoreFile] = &fstest.MapFile{Data: []byte("paths = []\n")}
	if _, err := Load(fsys); err == nil || !strings.Contains(err.Error(), "cluster/_ignore.hcl: "+want) {
		t.Fatalf("an _ignore.hcl of cluster/: %v", err)
	}
}

// _ignore.hcl applies before the paths are checked: a file of the fleet
// that the region leaves out can't fail the region, whether it differs only
// by case from a file of the region, is a file where the region has a
// directory, or has a name a checkout refuses. Drafts are not checked
// across layers either, as walk does not check them.
func TestIgnore_BeforeTheChecks(t *testing.T) {
	t.Parallel()

	const fleet = "platform/workbook/fleet/"

	repo := legacyRepo(`["cluster/acl/policies/EU-ops.acl.hcl", "cluster/quotas/a:b.quota.hcl", "namespaces/apps/jobs"]`)
	repo[fleet+"cluster/acl/policies/EU-ops.acl.hcl"] = &fstest.MapFile{Data: []byte(`acl_policy "EU-ops" {}`)}
	repo[fleet+"cluster/quotas/a:b.quota.hcl"] = &fstest.MapFile{Data: []byte(`quota "a" {}`)}
	repo[fleet+"namespaces/apps/jobs"] = &fstest.MapFile{Data: []byte("a file where the region has a directory")}
	delete(repo, fleet+"namespaces/apps/jobs/api.norca.hcl")
	repo[regionDir+"/namespaces/apps/jobs/web.norca.hcl"] = &fstest.MapFile{Data: []byte(`job "web" {}`)}
	// Drafts: two that differ only by case, and a file of the fleet where
	// the region has a directory, whose later layer wins.
	repo[fleet+"cluster/_Notes.md"] = &fstest.MapFile{Data: []byte("fleet notes")}
	repo[regionDir+"/cluster/_notes.md"] = &fstest.MapFile{Data: []byte("eu notes")}
	repo[fleet+"cluster/_old"] = &fstest.MapFile{Data: []byte("a draft file")}
	repo[regionDir+"/cluster/_old/x.quota.hcl"] = &fstest.MapFile{Data: []byte(`quota "x" {}`)}

	tr, err := LoadAt(repo, regionDir)
	if err != nil {
		t.Fatal(err)
	}

	if clusterFile(tr, "cluster/acl/policies/eu-ops.acl.hcl") == nil || clusterFile(tr, "cluster/acl/policies/EU-ops.acl.hcl") != nil {
		t.Fatal("the region's policy is not the one in the workbook")
	}

	if len(tr.Warnings) != 0 {
		t.Fatalf("warnings %v", tr.Warnings)
	}

	// Not left out, the same files fail the region.
	repo[regionDir+"/"+ignoreFile] = &fstest.MapFile{Data: []byte("paths = []\n")}
	if _, err := LoadAt(repo, regionDir); err == nil || !strings.Contains(err.Error(), "differ only by case") ||
		!strings.Contains(err.Error(), "namespaces/apps/jobs is a file in the layer ../../fleet and a directory in the layer .") {
		t.Fatalf("without _ignore.hcl: %v", err)
	}

	// A workbook without layers: a name a checkout refuses is not checked
	// when _ignore.hcl leaves it out.
	fsys := sampleTree()
	fsys["cluster/quotas/a:b.quota.hcl"] = &fstest.MapFile{Data: []byte(`quota "a" {}`)}
	fsys[ignoreFile] = &fstest.MapFile{Data: []byte(`paths = ["cluster/quotas/a:b.quota.hcl"]` + "\n")}

	if _, err := Load(fsys); err != nil {
		t.Fatalf("a refused name left out: %v", err)
	}
}

// The entries of _ignore.hcl are exact paths or directories ending in /,
// below the root, with no globs.
func TestIgnore_Entries(t *testing.T) {
	t.Parallel()

	for paths, want := range map[string]string{
		`["cluster/*.quota.hcl"]`:     `_ignore.hcl: "cluster/*.quota.hcl": an exact path or a directory ending in /, no globs`,
		`["/cluster/a.quota.hcl"]`:    `_ignore.hcl: "/cluster/a.quota.hcl": a path below the root of the workbook`,
		`["cluster/../workbook.hcl"]`: `_ignore.hcl: "cluster/../workbook.hcl": a path below the root of the workbook`,
		`["cluster\\a.quota.hcl"]`:    `_ignore.hcl: "cluster\\a.quota.hcl": a path below the root of the workbook`,
		`["workbook.hcl"]`:            `_ignore.hcl: "workbook.hcl": the manifest is never ignored`,
		`["a.hcl", "a.hcl"]`:          `_ignore.hcl: "a.hcl" is named twice`,
	} {
		if _, err := LoadAt(legacyRepo(paths), regionDir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("paths = %s: got %v, want %q", paths, err, want)
		}
	}

	if _, err := LoadAt(legacyRepo(`["x"]`+"\nother = 1"), regionDir); err == nil || !strings.Contains(err.Error(), `unknown key "other"`) {
		t.Errorf("an unknown key: %v", err)
	}

	// A directory written without the / matches no file: the warning says
	// how to write it.
	tr, err := LoadAt(legacyRepo(`["namespaces/legacy"]`), regionDir)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Contains(tr.Warnings, "_ignore.hcl: namespaces/legacy is in no layer; it is a directory: namespaces/legacy/") {
		t.Fatalf("warnings %v", tr.Warnings)
	}
}

// An object of an ignored file that is applied is handled as one of a
// removed file: the orphan report lists the release of an ignored namespace
// directory, and only a run with --prune removes it.
func TestIgnore_AppliedObjectIsLeftOver(t *testing.T) {
	t.Parallel()

	tr, err := LoadAt(legacyRepo(`["namespaces/legacy/"]`), regionDir)
	if err != nil {
		t.Fatal(err)
	}

	stacks, err := Build(tr, "eu", nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	api := statusAPI{
		"/v1/releases": `[{"Namespace":"apps","Name":"workbook-apps","Spec":{"owner":{"kind":"stack","namespace":"apps","name":"workbook-ns-apps"}}},` +
			`{"Namespace":"legacy","Name":"workbook-legacy","Spec":{"owner":{"kind":"stack","namespace":"legacy","name":"workbook-ns-legacy"}}}]`,
		"/v1/rigger/stack/plan": `{"Plan":{"stack":"workbook-ns-legacy","region":"eu","releases":[` +
			`{"release":{"namespace":"legacy","name":"workbook-legacy"},"action":"remove","module":{"name":"workbook-legacy"}}]}}`,
		"/v1/release/workbook-legacy": `{"Status":{"resources":[{"type":"job","name":"old"}]}}`,
	}

	orphans, err := (&Runner{Client: api, Tree: "eu"}).Orphans(context.Background(), stacks, "eu")
	if err != nil {
		t.Fatal(err)
	}

	if len(orphans) != 1 || orphans[0].Release != "workbook-legacy" || orphans[0].Owner != "legacy/workbook-ns-legacy" {
		t.Fatalf("orphans %+v, want the release of the ignored namespace", orphans)
	}

	for _, tt := range []struct {
		name   string
		guards Guards
		apply  bool
	}{
		{name: "left over without prune", guards: Guards{}},
		{name: "deleted with prune", guards: Guards{Prune: true, PruneJobs: true}, apply: true},
	} {
		r := &Runner{Client: api, Tree: "eu", Guards: tt.guards}

		plans, err := r.Plan(context.Background(), OrphanStacks(orphans, "eu"))
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}

		if p := plans[0]; HasChanges(p) != tt.apply || p.Blocked != nil {
			t.Fatalf("%s: changes %v, blocked %v; want changes %v", tt.name, HasChanges(p), p.Blocked, tt.apply)
		}
	}
}
