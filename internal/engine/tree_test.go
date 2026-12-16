// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// treeDir is a tree with a namespace and, when policy is set, the ACL
// policy of that name.
func treeDir(t *testing.T, policy string) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"workbook.hcl":                          "workbook {\n  name    = \"prod\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n",
		"cluster/namespaces/apps.namespace.hcl": "namespace \"apps\" {}\n",
	}
	if policy != "" {
		files["cluster/acl/policies/"+policy+".acl.hcl"] = "policy \"" + policy + "\" {\n  rules = \"node { policy = \\\"read\\\" }\"\n}\n"
	}
	for name, data := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// The tree line of a plan: the tree is planned through the first server in
// the plan's region, after the rigger section; a policy the plan has too
// stops it before anything is sent.
func TestDeployTree(t *testing.T) {
	dir := treeDir(t, "")
	r, first, api := bootstrapRunner(t, bootstrapPlan+"\nworkbook:\n  path: "+filepath.ToSlash(dir)+"\n  mode: plan-only\n")
	api.answers["GET /v1/agent/self"] = "< HTTP/1.1 200 OK\n" + `{"config":{"Region":"eu"}}`
	api.answers["GET /v1/agent/members"] = "< HTTP/1.1 200 OK\n" + `{"Members":[{"Name":"s1","Status":"alive","Tags":{"role":"nomad","region":"eu","norca_vsn":"0.3.0"}}]}`
	api.answers["GET /v1/releases"] = "< HTTP/1.1 200 OK\n[]"
	api.answers["PUT /v1/rigger/stack/plan"] = "< HTTP/1.1 200 OK\n" +
		`{"Plan":{"stack":"workbook-cluster","region":"eu","releases":[{"release":{"namespace":"default","name":"workbook-cluster"},"action":"install","module":{"name":"workbook-cluster"}}]}}`

	if err := r.deployTree(first, "token"); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(api.calls, func(c string) bool {
		return strings.HasPrefix(c, "PUT /v1/rigger/stack/plan") && strings.Contains(c, "region=eu")
	}) {
		t.Fatalf("calls %v", api.calls)
	}
	if slices.ContainsFunc(api.calls, func(c string) bool { return strings.HasPrefix(c, "PUT /v1/rigger/stack/apply") }) {
		t.Fatal("a plan-only workbook was applied")
	}

	// The policy audit of the plan is in the tree too.
	r, first, api = bootstrapRunner(t, bootstrapPlan+"\nworkbook:\n  path: "+filepath.ToSlash(treeDir(t, "audit"))+"\n")
	err := r.deployTree(first, "token")
	if err == nil || !strings.Contains(err.Error(), "the ACL policy audit is in security.acl.policies of the plan") {
		t.Fatalf("a conflict: %v", err)
	}
	if len(api.calls) != 0 {
		t.Fatalf("calls before the conflict was found: %v", api.calls)
	}

	// No management token: not applied.
	r, first, api = bootstrapRunner(t, bootstrapPlan+"\nworkbook:\n  path: "+filepath.ToSlash(dir)+"\n")
	if err := r.deployTree(first, ""); err != nil || len(api.calls) != 0 {
		t.Fatalf("without a token: %v, %v", err, api.calls)
	}
}

// A workbook outside the directory of the plan has no layer outside itself:
// the error names that bound, the workbook directory.
func TestDeployTree_LayerOutsideTheWorkbook(t *testing.T) {
	dir := treeDir(t, "")
	manifest := "workbook {\n  name    = \"prod\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n\nlayers = [\"../fleet\", \".\"]\n"
	if err := os.WriteFile(filepath.Join(dir, "workbook.hcl"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}

	r, first, api := bootstrapRunner(t, bootstrapPlan+"\nworkbook:\n  path: "+filepath.ToSlash(dir)+"\n  mode: plan-only\n")
	const want = "layers: ../fleet is outside the workbook directory, which is outside the directory of the plan"
	if err := r.deployTree(first, "token"); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %q", err, want)
	}
	if len(api.calls) != 0 {
		t.Fatalf("calls before the layer was refused: %v", api.calls)
	}
}
