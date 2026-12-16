// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

// regionDir is the workbook of the region eu in fleetRepo.
const regionDir = "platform/workbook/regions/eu"

// layeredManifest is the manifest of a region workbook with the fleet as
// its lower layer.
const layeredManifest = `workbook {
  name    = "eu"
  version = "norca.io/workbook/v1alpha1"
}

layers = ["../../fleet", "."]
`

// fleetRepo is a repository with a fleet layer and the workbook of the
// region eu on top of it.
func fleetRepo() fstest.MapFS {
	return fstest.MapFS{
		"platform/workbook/fleet/cluster/quotas/apps.quota.hcl":         {Data: []byte(`quota "apps" { description = "fleet" }`)},
		"platform/workbook/fleet/cluster/namespaces/apps.namespace.hcl": {Data: []byte(`namespace "apps" {}`)},
		"platform/workbook/fleet/namespaces/apps/jobs/api.norca.hcl":    {Data: []byte(`job "api" {}`)},
		"platform/workbook/fleet/README.md":                             {Data: []byte("the fleet")},
		regionDir + "/workbook.hcl":                                     {Data: []byte(layeredManifest)},
		regionDir + "/cluster/quotas/apps.quota.hcl":                    {Data: []byte(`quota "apps" { description = "eu" }`)},
		regionDir + "/cluster/acl/policies/eu-ops.acl.hcl":              {Data: []byte(`policy "eu-ops" {}`)},
		"stacks/fleet/stack.hcl":                                        {Data: []byte("not part of the workbook")},
	}
}

// clusterFile is the file of cluster/ with the path p; nil without one.
func clusterFile(tr *Tree, p string) *File {
	for i := range tr.Cluster {
		if tr.Cluster[i].Path == p {
			return &tr.Cluster[i]
		}
	}

	return nil
}

// A later layer wins per path; a file of the fleet only is kept, a file of
// the region only is added.
func TestLayers_LaterWins(t *testing.T) {
	t.Parallel()

	merged, warnings, err := LayeredFS(fleetRepo(), regionDir, []string{"../../fleet", "."})
	if err != nil || len(warnings) != 0 {
		t.Fatalf("LayeredFS: %v, warnings %v", err, warnings)
	}

	data, err := fs.ReadFile(merged, "cluster/quotas/apps.quota.hcl")
	if err != nil || string(data) != `quota "apps" { description = "eu" }` {
		t.Fatalf("the quota of the merged workbook: %q, %v; want the region's", data, err)
	}

	tr, err := LoadAt(fleetRepo(), regionDir)
	if err != nil {
		t.Fatal(err)
	}

	if f := clusterFile(tr, "cluster/quotas/apps.quota.hcl"); f == nil || !strings.Contains(string(f.Data), `"eu"`) {
		t.Fatalf("the quota: %+v, want the region's", f)
	}

	if clusterFile(tr, "cluster/namespaces/apps.namespace.hcl") == nil {
		t.Fatal("the namespace of the fleet only is not kept")
	}

	if clusterFile(tr, "cluster/acl/policies/eu-ops.acl.hcl") == nil {
		t.Fatal("the policy of the region only is not added")
	}

	if len(tr.Namespaces) != 1 || tr.Namespaces[0].Name != "apps" || len(tr.Namespaces[0].Files) != 1 {
		t.Fatalf("namespaces %+v, want apps with the fleet's job", tr.Namespaces)
	}

	if tr.Manifest.Tree.Name != "eu" || len(tr.Cluster) != 3 {
		t.Fatalf("workbook %s with %d cluster files", tr.Manifest.Tree.Name, len(tr.Cluster))
	}
}

// Only the manifest of the root counts: a layer that has one is refused.
func TestLayers_ManifestOnlyRoot(t *testing.T) {
	t.Parallel()

	repo := fleetRepo()
	repo["platform/workbook/fleet/workbook.hcl"] = &fstest.MapFile{Data: []byte(goodManifest)}

	const want = "../../fleet: a layer holds no workbook.hcl; only the manifest of the root counts"

	if _, err := LoadAt(repo, regionDir); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %q", err, want)
	}
}

// A layer that is missing, or a file, is refused.
func TestLayers_NotADirectory(t *testing.T) {
	t.Parallel()

	for _, layer := range []string{"../../flet", "../../fleet/README.md"} {
		_, _, err := LayeredFS(fleetRepo(), regionDir, []string{layer, "."})
		if want := "layers: " + layer + " is not a directory"; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("layer %s: got %v, want %q", layer, err, want)
		}
	}
}

// Two paths of two layers that differ only by case are refused with the
// message of walk, which names both layers: merged, they would be two files
// a checkout on Windows can't hold.
func TestLayers_CaseClash(t *testing.T) {
	t.Parallel()

	repo := fleetRepo()
	repo["platform/workbook/fleet/cluster/acl/policies/Dev.acl.hcl"] = &fstest.MapFile{Data: []byte(`policy "dev" {}`)}
	repo[regionDir+"/cluster/acl/policies/dev.acl.hcl"] = &fstest.MapFile{Data: []byte(`policy "dev" {}`)}

	const want = "cluster/acl/policies/Dev.acl.hcl (layer ../../fleet) and cluster/acl/policies/dev.acl.hcl (layer .) differ only by case"

	if _, err := LoadAt(repo, regionDir); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %q", err, want)
	}
}

// A layer is a directory below the root of the repository: one that leaves
// it is refused, and so is any layer of a workbook read at the root of its
// file system (Load).
func TestLayers_OutsideRepository(t *testing.T) {
	t.Parallel()

	const want = "layers: ../../../../../fleet is outside the repository"

	if _, _, err := LayeredFS(fleetRepo(), regionDir, []string{"../../../../../fleet", "."}); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %q", err, want)
	}

	sub, err := fs.Sub(fleetRepo(), regionDir)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := Load(sub); err == nil || !strings.Contains(err.Error(), "layers: ../../fleet is outside the repository") {
		t.Fatalf("Load of the region alone: %v", err)
	}
}

// The manifest's layers are paths relative to the workbook, the root itself
// last, each once.
func TestLayers_ManifestRules(t *testing.T) {
	t.Parallel()

	for layers, want := range map[string]string{
		`["../../fleet"]`:                    `layers: the last layer is ".", the directory of the workbook itself`,
		`[".", "../../fleet"]`:               `layers: the last layer is ".", the directory of the workbook itself`,
		`[".", "."]`:                         `layers: the last layer is ".", the directory of the workbook itself`,
		`["../fleet", "../fleet", "."]`:      "layers: ../fleet is named twice",
		`["../fleet", "../x/../fleet", "."]`: "layers: ../x/../fleet is named twice",
		`["/srv/fleet", "."]`:                `layers: "/srv/fleet" is no path relative to the workbook, written with /`,
		`["C:/fleet", "."]`:                  `layers: "C:/fleet" is no path relative to the workbook, written with /`,
		`["..\\fleet", "."]`:                 `is no path relative to the workbook, written with /`,
		`["", "."]`:                          `layers: "" is no path relative to the workbook, written with /`,
	} {
		fsys := fstest.MapFS{"workbook.hcl": {Data: []byte(strings.Replace(layeredManifest, `["../../fleet", "."]`, layers, 1))}}
		if _, err := LoadManifest(fsys); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("layers = %s: got %v, want %q", layers, err, want)
		}
	}
}

// A layer is walked as the root is: its symbolic links are kept as links,
// which walk refuses, and its dot directories are left out.
func TestLayers_DotDirsAndLinks(t *testing.T) {
	t.Parallel()

	repo := fleetRepo()
	repo["platform/workbook/fleet/.git/config"] = &fstest.MapFile{Data: []byte("not read")}

	merged, _, err := LayeredFS(repo, regionDir, []string{"../../fleet", "."})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := fs.Stat(merged, ".git/config"); err == nil {
		t.Fatal("the .git directory of a layer is merged")
	}

	repo["platform/workbook/fleet/cluster/quotas/link.quota.hcl"] = &fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte("apps.quota.hcl")}

	if _, err := LoadAt(repo, regionDir); err == nil || !strings.Contains(err.Error(), "cluster/quotas/link.quota.hcl: a symbolic link") {
		t.Fatalf("a link of a layer: %v", err)
	}
}

// A file of one layer where another has a directory is refused.
func TestLayers_FileAndDirectory(t *testing.T) {
	t.Parallel()

	repo := fleetRepo()
	repo[regionDir+"/cluster/quotas"] = &fstest.MapFile{Data: []byte("a file")}
	delete(repo, regionDir+"/cluster/quotas/apps.quota.hcl")

	const want = "cluster/quotas is a directory in the layer ../../fleet and a file in the layer ."

	if _, _, err := LayeredFS(repo, regionDir, []string{"../../fleet", "."}); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %q", err, want)
	}
}

// A fetched workbook binding has the files of its layers in the fetch
// result, by their paths in the repository: its tree is the merged one.
func TestLayers_Fetched(t *testing.T) {
	t.Parallel()

	repo := fleetRepo()
	a := &BindingApplier{}

	files := map[string][]byte{}
	for name, f := range repo {
		if rel, ok := strings.CutPrefix(name, regionDir+"/"); ok {
			files[rel] = f.Data
		}
	}

	dirs, err := a.LayerDirs(regionDir, files)
	if err != nil || !slices.Equal(dirs, []string{"platform/workbook/fleet"}) {
		t.Fatalf("LayerDirs = %v, %v", dirs, err)
	}

	layers := map[string][]byte{}
	for name, f := range repo {
		if strings.HasPrefix(name, "platform/workbook/fleet/") {
			layers[name] = f.Data
		}
	}

	root, dir, err := fetchedFS(&gitops.FetchResult{Files: files, Subpath: regionDir, Layers: layers})
	if err != nil || dir != regionDir {
		t.Fatalf("fetchedFS: %s, %v", dir, err)
	}

	tr, err := LoadAt(root, dir)
	if err != nil {
		t.Fatal(err)
	}

	if clusterFile(tr, "cluster/namespaces/apps.namespace.hcl") == nil || len(tr.Namespaces) != 1 {
		t.Fatalf("the fleet's files are not in the fetched workbook: %+v", tr.Cluster)
	}

	// The manifest names a layer that leaves the repository: the run fails
	// before anything else is fetched.
	files["workbook.hcl"] = []byte(strings.Replace(layeredManifest, "../../fleet", "../../../../../fleet", 1))
	if _, err := a.LayerDirs(regionDir, files); err == nil || !strings.Contains(err.Error(), "layers: ../../../../../fleet is outside the repository") {
		t.Fatalf("a layer outside the repository: %v", err)
	}
}

// A local workbook's layers stay in its Git checkout: the nearest directory
// above it with .git.
func TestLocalRoot(t *testing.T) {
	t.Parallel()

	repo := writeRepo(t, fleetRepo())

	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	root, dir, bound, err := LocalRoot(filepath.Join(repo, filepath.FromSlash(regionDir)))
	if err != nil || root != realPath(t, repo) || dir != regionDir || bound != boundRepository {
		t.Fatalf("LocalRoot = %s, %s, %s, %v", root, dir, bound, err)
	}

	tr, err := LoadLocal(filepath.Join(repo, filepath.FromSlash(regionDir)))
	if err != nil {
		t.Fatal(err)
	}

	if clusterFile(tr, "cluster/namespaces/apps.namespace.hcl") == nil {
		t.Fatal("the fleet's namespace is not in the local workbook")
	}
}

// Outside a Git checkout the layers of a local workbook stay in its own
// directory: one above it is refused, with what to do.
func TestLocalRoot_NoCheckout(t *testing.T) {
	t.Parallel()

	repo := writeRepo(t, fleetRepo())
	region := filepath.Join(repo, filepath.FromSlash(regionDir))

	root, dir, bound, err := LocalRoot(region)
	if err != nil || dir != "." || bound != boundWorkbook || root != realPath(t, region) {
		t.Fatalf("LocalRoot = %s, %s, %s, %v", root, dir, bound, err)
	}

	const want = "layers: ../../fleet is outside the workbook directory; run inside a Git checkout to use layers above it"
	if _, err := LoadLocal(region); err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
}

// A layer whose path is or passes a symbolic link (on Windows, a junction)
// is refused: through it the layer could be any directory of the machine.
func TestLayers_SymbolicLink(t *testing.T) {
	t.Parallel()

	outside := writeRepo(t, fstest.MapFS{"cluster/quotas/x.quota.hcl": {Data: []byte(`quota "x" {}`)}})

	for name, tc := range map[string]struct {
		link, target string // the link in the repository, and where it points
		layers       string
		want         string
	}{
		"the layer":       {link: "platform/workbook/fleet", target: outside, layers: `["../../fleet", "."]`, want: "layers: ../../fleet is a symbolic link (the workbook has none)"},
		"a parent":        {link: "platform/shared", target: outside, layers: `["../../../shared/fleet", "."]`, want: "layers: ../../../shared is a symbolic link (the workbook has none)"},
		"inside the repo": {link: "platform/workbook/fleet", target: "", layers: `["../../fleet", "."]`, want: "layers: ../../fleet is a symbolic link (the workbook has none)"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			files := fstest.MapFS{regionDir + "/workbook.hcl": {Data: []byte(strings.Replace(layeredManifest, `["../../fleet", "."]`, tc.layers, 1))}}
			repo := writeRepo(t, files)

			if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}

			target := tc.target
			if target == "" {
				// A link to a directory of the repository is refused too.
				target = filepath.Join(repo, "platform", "real")
				if err := os.MkdirAll(target, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			if tc.link == "platform/shared" {
				if err := os.MkdirAll(filepath.Join(outside, "fleet"), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			linkDir(t, filepath.Join(repo, filepath.FromSlash(tc.link)), target)

			if _, err := LoadLocal(filepath.Join(repo, filepath.FromSlash(regionDir))); err == nil || err.Error() != tc.want {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

// writeRepo writes the files into a new temporary directory and returns it.
func writeRepo(t *testing.T, files fstest.MapFS) string {
	t.Helper()

	repo := t.TempDir()
	writeFiles(t, repo, files)

	return repo
}

// writeFiles writes the files below the directory dir.
func writeFiles(t *testing.T, dir string, files fstest.MapFS) {
	t.Helper()

	for name, f := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(p, f.Data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// The workbook of a node plan takes its layers from the directory of the
// plan; a workbook outside it has none outside itself.
func TestLocalRootIn(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	inside := filepath.Join(base, "platform", "workbook", "regions", "eu")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}

	root, dir, bound, err := LocalRootIn(base, inside)
	if err != nil || root != realPath(t, base) || dir != "platform/workbook/regions/eu" || bound != boundPlan {
		t.Fatalf("inside the plan: %s, %s, %s, %v", root, dir, bound, err)
	}

	outside := t.TempDir()

	root, dir, bound, err = LocalRootIn(base, outside)
	if err != nil || root != realPath(t, outside) || dir != "." || bound != boundOutsidePlan {
		t.Fatalf("outside the plan: %s, %s, %s, %v", root, dir, bound, err)
	}
}

// A link on the way to a local workbook is followed, as a junction on
// Windows is: above its checkout, and inside it. Its layers stay in the
// checkout the links lead to, another one too; a workbook they lead out of
// any checkout has no layer outside itself.
func TestLocalRoot_LinkedPath(t *testing.T) {
	t.Parallel()

	// A link above the checkout: base/via is base/real, the checkout is
	// base/real/repo.
	base := t.TempDir()
	repo := filepath.Join(base, "real", "repo")
	writeFiles(t, repo, fleetRepo())

	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	linkDir(t, filepath.Join(base, "via"), filepath.Join(base, "real"))

	tr, err := LoadLocal(filepath.Join(base, "via", "repo", filepath.FromSlash(regionDir)))
	if err != nil {
		t.Fatalf("through a link above the checkout: %v", err)
	}

	if clusterFile(tr, "cluster/namespaces/apps.namespace.hcl") == nil {
		t.Fatal("the fleet's namespace is not in the workbook read through a link")
	}

	// A link inside the checkout, on the way to the workbook: its layers are
	// read from where the workbook is.
	linkDir(t, filepath.Join(repo, "platform", "regions"), filepath.Join(repo, "platform", "workbook", "regions"))

	tr, err = LoadLocal(filepath.Join(repo, "platform", "regions", "eu"))
	if err != nil {
		t.Fatalf("through a link inside the checkout: %v", err)
	}

	if clusterFile(tr, "cluster/namespaces/apps.namespace.hcl") == nil {
		t.Fatal("the fleet's namespace is not in the workbook read through a link inside the checkout")
	}

	// A link into another checkout: the workbook takes its layers from the
	// checkout the link leads to.
	other := t.TempDir()
	writeFiles(t, other, fstest.MapFS{
		"platform/workbook/fleet/cluster/namespaces/other.namespace.hcl": {Data: []byte(`namespace "other" {}`)},
		regionDir + "/workbook.hcl":                                      {Data: []byte(layeredManifest)},
	})

	if err := os.Mkdir(filepath.Join(other, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	linkDir(t, filepath.Join(repo, "platform", "other"), filepath.Join(other, "platform", "workbook", "regions"))

	tr, err = LoadLocal(filepath.Join(repo, "platform", "other", "eu"))
	if err != nil {
		t.Fatalf("through a link into another checkout: %v", err)
	}

	if clusterFile(tr, "cluster/namespaces/other.namespace.hcl") == nil || clusterFile(tr, "cluster/namespaces/apps.namespace.hcl") != nil {
		t.Fatal("the workbook a link places into another checkout does not take that checkout's fleet")
	}

	// A link out of any checkout: the workbook is read, but no layer above it.
	elsewhere := t.TempDir()
	writeFiles(t, elsewhere, fstest.MapFS{"eu/workbook.hcl": {Data: []byte(layeredManifest)}})
	linkDir(t, filepath.Join(repo, "platform", "elsewhere"), elsewhere)

	const want = "layers: ../../fleet is outside the workbook directory; run inside a Git checkout to use layers above it"
	if _, err := LoadLocal(filepath.Join(repo, "platform", "elsewhere", "eu")); err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
}

// linkDir makes link a link to the directory target: on Windows a
// junction (mklink /J), as a worktree is often reached there and whatever
// right the account has; elsewhere a symbolic link. Without one the test is
// skipped.
func linkDir(t *testing.T, link, target string) {
	t.Helper()

	if runtime.GOOS == "windows" {
		out, err := exec.CommandContext(t.Context(), "cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
		if err != nil {
			t.Skipf("no junction can be made here (%v): %s", err, out)
		}

		return
	}

	if err := os.Symlink(target, link); err != nil {
		t.Skipf("no symbolic link can be made here: %v", err)
	}
}

// The target of a link is read as the system reads it: absolute as it is,
// rooted without a volume on the volume of the link, else below the
// directory of the link.
func TestLinkTarget(t *testing.T) {
	t.Parallel()

	cases := map[string]struct{ dir, target, want string }{
		"absolute": {dir: "/repo/platform", target: "/srv/fleet", want: "/srv/fleet"},
		"relative": {dir: "/repo/platform", target: "../shared/fleet", want: "/repo/shared/fleet"},
		"same":     {dir: "/repo/platform", target: "fleet", want: "/repo/platform/fleet"},
	}
	if runtime.GOOS == "windows" {
		cases = map[string]struct{ dir, target, want string }{
			"absolute":           {dir: `E:\repo\platform`, target: `D:\srv\fleet`, want: `D:\srv\fleet`},
			"rooted, no drive":   {dir: `E:\repo\platform`, target: `\srv\fleet`, want: `E:\srv\fleet`},
			"rooted, on a share": {dir: `\\host\share\repo`, target: `\srv\fleet`, want: `\\host\share\srv\fleet`},
			"relative":           {dir: `E:\repo\platform`, target: `..\shared\fleet`, want: `E:\repo\shared\fleet`},
			"same":               {dir: `E:\repo\platform`, target: `fleet`, want: `E:\repo\platform\fleet`},
		}
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if got := linkTarget(tc.dir, tc.target); got != tc.want {
				t.Fatalf("linkTarget(%q, %q) = %q, want %q", tc.dir, tc.target, got, tc.want)
			}
		})
	}
}

// An irregular entry is a link only when it reads as one: a junction does,
// another reparse point (a OneDrive placeholder) does not, and a layer in
// one is not refused.
func TestIsLink(t *testing.T) {
	t.Parallel()

	fsys := fstest.MapFS{
		"link":        {Mode: fs.ModeSymlink, Data: []byte("elsewhere")},
		"placeholder": {Mode: fs.ModeIrregular | fs.ModeDir},
		"dir":         {Mode: fs.ModeDir},
	}

	for name, want := range map[string]bool{"link": true, "placeholder": false, "dir": false} {
		info, err := fs.Lstat(fsys, name)
		if err != nil {
			t.Fatal(err)
		}

		if got := isLink(fsys, name, info); got != want {
			t.Errorf("isLink(%s) = %t, want %t", name, got, want)
		}
	}
}

// realPath is p with its links followed, as LocalRoot reports a directory.
func realPath(t *testing.T, p string) string {
	t.Helper()

	r, err := resolveLinks(p)
	if err != nil {
		t.Fatal(err)
	}

	return r
}

// A local stack of a plan is packed from the Git checkout that holds the
// plan, else from the directory of the plan, so that its modules may sit
// beside it; a stack outside them only from its own directory. A link on
// the way to the stack is followed.
func TestStackRootIn(t *testing.T) {
	t.Parallel()

	// Without a checkout: the directory of the plan.
	plan := t.TempDir()
	stack := filepath.Join(plan, "stacks", "platform")
	if err := os.MkdirAll(stack, 0o755); err != nil {
		t.Fatal(err)
	}
	root, rel, err := StackRootIn(plan, stack)
	if err != nil || root != realPath(t, plan) || rel != "stacks/platform" {
		t.Fatalf("StackRootIn = %s, %s, %v", root, rel, err)
	}

	// A plan in a checkout: the checkout, also for a stack beside the plan.
	repo := t.TempDir()
	plan = filepath.Join(repo, "deploy")
	stack = filepath.Join(repo, "stacks", "platform")
	for _, dir := range []string{filepath.Join(repo, ".git"), plan, stack} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	root, rel, err = StackRootIn(plan, stack)
	if err != nil || root != realPath(t, repo) || rel != "stacks/platform" {
		t.Fatalf("StackRootIn in a checkout = %s, %s, %v", root, rel, err)
	}

	// A stack outside: its own directory.
	outside := t.TempDir()
	root, rel, err = StackRootIn(plan, outside)
	if err != nil || root != realPath(t, outside) || rel != "." {
		t.Fatalf("StackRootIn outside = %s, %s, %v", root, rel, err)
	}

	// A link to the stack: where it leads, in the checkout.
	linkDir(t, filepath.Join(plan, "linked"), stack)
	root, rel, err = StackRootIn(plan, filepath.Join(plan, "linked"))
	if err != nil || root != realPath(t, repo) || rel != "stacks/platform" {
		t.Fatalf("StackRootIn through a link = %s, %s, %v", root, rel, err)
	}
}
