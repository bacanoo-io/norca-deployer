// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/tree"
)

// tree init writes a skeleton that tree validate accepts, refuses to run
// twice, and keeps an existing startup configuration; tree validate
// reports a broken file in text and in JSON with exit code 1.
func TestTreeInitAndValidate(t *testing.T) {
	t.Setenv("NORCA_DEPLOYER_WORKBOOK_CONFIG", "")

	dir := t.TempDir()
	treeDir := filepath.Join(dir, "acme")
	config := filepath.Join(dir, "norca-workbook.hcl")

	code, stdout, stderr := execute(t, "workbook", "init", "-d", treeDir, "--config", config)
	if code != exitOK || !strings.Contains(stdout, "workbook.hcl") || !strings.Contains(stdout, "norca-workbook.hcl") {
		t.Fatalf("init = %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	for _, name := range []string{"workbook.hcl", "README.md", ".gitattributes", ".gitignore"} {
		if _, err := os.Stat(filepath.Join(treeDir, name)); err != nil {
			t.Errorf("init wrote no %s: %v", name, err)
		}
	}

	if code, _, stderr := execute(t, "workbook", "init", "-d", treeDir, "--config", config); code != exitError || !strings.Contains(stderr, "has a workbook.hcl already") {
		t.Fatalf("a second init = %d, stderr %q", code, stderr)
	}

	// The template is a startup configuration the tree commands read.
	code, stdout, stderr = execute(t, "workbook", "validate", "-d", treeDir, "--config", config)
	if code != exitOK || !strings.Contains(stdout, "Workbook acme is valid: 0 stacks") {
		t.Fatalf("validate of the skeleton = %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	write := func(name, data string) {
		p := filepath.Join(treeDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write("cluster/namespaces/apps.namespace.hcl", "namespace \"apps\" {}\n")
	write("namespaces/apps/jobs/api.norca.hcl", "job \"api\" {}\n")
	write("namespaces/web/jobs/site.norca.hcl", "job \"site\" {}\n")

	code, stdout, _ = execute(t, "workbook", "validate", "-d", treeDir, "--config", config)
	if code != exitOK || !strings.Contains(stdout, "3 stacks (workbook-cluster, workbook-ns-apps, workbook-ns-web)") {
		t.Fatalf("validate = %d, stdout %q", code, stdout)
	}

	// --stack and --namespace narrow the stacks; an unknown one is a usage
	// error.
	out := filepath.Join(dir, "built")
	code, stdout, stderr = execute(t, "workbook", "build", "-d", treeDir, "--config", config, "--out", out)
	if code != exitOK || !strings.Contains(stdout, "workbook-ns-web") {
		t.Fatalf("build = %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	write("namespaces/apps/jobs/broken.norca.hcl", "job \"broken\" {\n")

	code, _, stderr = execute(t, "workbook", "validate", "-d", treeDir, "--config", config)
	if code != exitError || !strings.Contains(stderr, "broken.norca.hcl:") {
		t.Fatalf("validate of a broken file = %d, stderr %q", code, stderr)
	}

	code, stdout, stderr = execute(t, "workbook", "validate", "-d", treeDir, "--config", config, "--format", "json")
	if code != exitError || stderr != "" {
		t.Fatalf("validate --format json of a broken file = %d, stderr %q", code, stderr)
	}

	var doc struct {
		Schema string
		Valid  bool
		Errors []string
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil || doc.Schema != validateSchema || doc.Valid || len(doc.Errors) == 0 {
		t.Fatalf("validate JSON %+v, %v\n%s", doc, err, stdout)
	}
}

// workbook validate of a region's workbook in a Git checkout reads the fleet
// layer of its manifest from the checkout, less what its _ignore.hcl drops;
// a layer outside the checkout is refused.
func TestTreeValidateLayers(t *testing.T) {
	t.Setenv("NORCA_DEPLOYER_WORKBOOK_CONFIG", "")

	repo := t.TempDir()
	region := filepath.Join(repo, "workbook", "regions", "eu")
	config := filepath.Join(repo, "norca-workbook.hcl")

	write := func(name, data string) {
		p := filepath.Join(repo, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if code, stdout, stderr := execute(t, "workbook", "init", "-d", region, "--config", config); code != exitOK {
		t.Fatalf("init = %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	manifest, err := os.ReadFile(filepath.Join(region, "workbook.hcl"))
	if err != nil {
		t.Fatal(err)
	}

	write(".git/HEAD", "ref: refs/heads/main\n")
	write("workbook/regions/eu/workbook.hcl", string(manifest)+"\nlayers = [\"../../fleet\", \".\"]\n")
	write("workbook/fleet/cluster/namespaces/apps.namespace.hcl", "namespace \"apps\" {}\n")
	write("workbook/fleet/namespaces/apps/jobs/api.norca.hcl", "job \"api\" {}\n")
	write("workbook/fleet/namespaces/legacy/jobs/old.norca.hcl", "job \"old\" {}\n")
	write("workbook/regions/eu/_ignore.hcl", "paths = [\"namespaces/legacy/\"]\n")

	code, stdout, stderr := execute(t, "workbook", "validate", "-d", region, "--config", config)
	if code != exitOK || !strings.Contains(stdout, "2 stacks (workbook-cluster, workbook-ns-apps)") {
		t.Fatalf("validate = %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	write("workbook/regions/eu/workbook.hcl", string(manifest)+"\nlayers = [\"../../../../fleet\", \".\"]\n")

	code, _, stderr = execute(t, "workbook", "validate", "-d", region, "--config", config)
	if code != exitError || !strings.Contains(stderr, "layers: ../../../../fleet is outside the repository") {
		t.Fatalf("validate of a layer outside the checkout = %d, stderr %q", code, stderr)
	}
}

func TestTreeFlags_Narrow(t *testing.T) {
	t.Parallel()

	f := &treeFlags{onlyStacks: []string{"data"}, onlyNamespaces: []string{"apps"}}
	stacks := []*tree.Stack{{Name: "workbook-cluster"}, {Name: "workbook-ns-apps"}, {Name: "workbook-ns-web"}, {Name: "data"}}

	got, err := f.narrow(stacks)
	if err != nil || len(got) != 2 || got[0].Name != "workbook-ns-apps" || got[1].Name != "data" {
		t.Fatalf("narrow = %v, %v", got, err)
	}

	f.onlyStacks = []string{"nope"}
	if _, err := f.narrow(stacks); err == nil || !isUsageError(err) || !strings.Contains(err.Error(), "no stack of the workbook: nope") {
		t.Fatalf("an unknown stack: %v", err)
	}

	// A namespace directory that is gone: an error, unless the command
	// plans (goneOK), which looks for the releases of its stack.
	f = &treeFlags{onlyNamespaces: []string{"apps", "old"}}
	if _, err := f.narrow(stacks); err == nil || !strings.Contains(err.Error(), "no stack of the workbook: workbook-ns-old") {
		t.Fatalf("a gone namespace without goneOK: %v", err)
	}

	f.goneOK = true
	got, err = f.narrow(stacks)
	if err != nil || len(got) != 1 || got[0].Name != "workbook-ns-apps" || !slices.Equal(f.goneStacks, []string{"workbook-ns-old"}) {
		t.Fatalf("narrow with goneOK = %v, %v, gone %v", got, err, f.goneStacks)
	}

	f.onlyStacks = []string{"nope"}
	if _, err := f.narrow(stacks); err == nil || !strings.Contains(err.Error(), "no stack of the workbook: nope") {
		t.Fatalf("a written stack is never gone: %v", err)
	}
}

// validate --changed-since lists what changed since a Git ref, by stack.
func TestTreeValidateChangedSince(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	t.Setenv("NORCA_DEPLOYER_WORKBOOK_CONFIG", "")

	dir := t.TempDir()
	write := func(name, data string) {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	write("workbook.hcl", "workbook {\n  name    = \"acme\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n")
	write("cluster/namespaces/apps.namespace.hcl", "namespace \"apps\" {}\n")
	write("namespaces/apps/jobs/api.norca.hcl", "job \"api\" {}\n")
	git("init", "-q")
	git("add", ".")
	git("commit", "-q", "-m", "first")

	write("namespaces/apps/jobs/api.norca.hcl", "job \"api\" {\n  type = \"service\"\n}\n")
	write("namespaces/apps/variables/cfg.var.hcl", "variable \"cfg\" {}\n")

	code, _, stderr := execute(t, "workbook", "validate", "-d", dir, "--config", filepath.Join(dir, "none.hcl"), "--changed-since", "HEAD")
	if code != exitError || !strings.Contains(stderr, "none.hcl") {
		t.Fatalf("a named configuration that is missing = %d, stderr %q", code, stderr)
	}

	code, stdout, stderr := execute(t, "workbook", "validate", "-d", dir, "--changed-since", "HEAD")
	want := "Changed since HEAD:\n  stack workbook-ns-apps\n    namespaces/apps/jobs/api.norca.hcl (job)\n    namespaces/apps/variables/cfg.var.hcl (variable)\n"
	if code != exitOK || !strings.Contains(stdout, want) {
		t.Fatalf("validate --changed-since = %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	if code, _, stderr := execute(t, "workbook", "validate", "-d", dir, "--changed-since", "no-such-ref"); code != exitError || !strings.Contains(stderr, "git diff") {
		t.Fatalf("an unknown ref = %d, stderr %q", code, stderr)
	}
}

// validate --changed-since of a region's workbook lists the changes of its
// fleet layer too: a region whose fleet changed is changed. A fleet file the
// region has itself, or leaves out, changes nothing of the region.
func TestTreeValidateChangedSinceInALayer(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	t.Setenv("NORCA_DEPLOYER_WORKBOOK_CONFIG", "")

	dir := t.TempDir()
	region := filepath.Join(dir, "workbook", "regions", "eu")
	write := func(name, data string) {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	write("workbook/regions/eu/workbook.hcl", "workbook {\n  name    = \"eu\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n\nlayers = [\"../../fleet\", \".\"]\n")
	write("workbook/regions/eu/_ignore.hcl", "paths = [\"namespaces/legacy/\"]\n")
	write("workbook/regions/eu/cluster/quotas/apps.quota.hcl", "quota \"apps\" {}\n")
	write("workbook/fleet/cluster/namespaces/apps.namespace.hcl", "namespace \"apps\" {}\n")
	write("workbook/fleet/cluster/quotas/apps.quota.hcl", "quota \"apps\" {}\n")
	write("workbook/fleet/namespaces/apps/jobs/api.norca.hcl", "job \"api\" {}\n")
	write("workbook/fleet/namespaces/legacy/jobs/old.norca.hcl", "job \"old\" {}\n")
	git("init", "-q")
	git("add", ".")
	git("commit", "-q", "-m", "first")

	// Only the fleet changes: a job the region takes, a quota the region
	// has itself, and a namespace the region leaves out.
	write("workbook/fleet/namespaces/apps/jobs/api.norca.hcl", "job \"api\" {\n  type = \"service\"\n}\n")
	write("workbook/fleet/cluster/quotas/apps.quota.hcl", "quota \"apps\" {\n  description = \"fleet\"\n}\n")
	write("workbook/fleet/namespaces/legacy/jobs/old.norca.hcl", "job \"old\" {\n  type = \"batch\"\n}\n")

	code, stdout, stderr := execute(t, "workbook", "validate", "-d", region, "--changed-since", "HEAD")
	want := "Changed since HEAD:\n  stack workbook-ns-apps\n    ../../fleet/namespaces/apps/jobs/api.norca.hcl (job)\n"
	if code != exitOK || !strings.HasSuffix(stdout, want) {
		t.Fatalf("validate --changed-since = %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}
