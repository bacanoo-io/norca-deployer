// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
)

// sampleTree is a tree with objects outside the namespaces, two namespaces and a secret.
func sampleTree() fstest.MapFS {
	return fstest.MapFS{
		"workbook.hcl":                                 {Data: []byte(goodManifest)},
		"README.md":                                    {Data: []byte("the workbook")},
		"shared/namespaces/apps.namespace.hcl":         {Data: []byte(`namespace "apps" {}`)},
		"shared/acl/policies/developer.acl.hcl":        {Data: []byte(`policy "developer" {}`)},
		"namespaces/apps/jobs/api.norca.hcl":           {Data: []byte(`job "api" {}`)},
		"namespaces/apps/variables/api-config.var.hcl": {Data: []byte(`variable "api-config" {}`)},
		"namespaces/apps/secrets/api/db.hcl":           {Data: []byte("items = {\n  user = \"api\"\n}\n")},
		"namespaces/apps/_draft.norca.hcl":             {Data: []byte("not read")},
		"namespaces/web/jobs/site.norca.hcl":           {Data: []byte(`job "site" {}`)},
	}
}

func TestLoad(t *testing.T) {
	t.Parallel()

	tr, err := Load(sampleTree())
	if err != nil {
		t.Fatal(err)
	}

	if len(tr.Shared) != 2 || len(tr.Namespaces) != 2 || len(tr.Warnings) != 0 {
		t.Fatalf("workbook %+v", tr)
	}

	apps := tr.Namespaces[0]
	if apps.Name != "apps" || len(apps.Files) != 2 || len(apps.Secrets) != 1 || apps.Secrets[0].Name != "api/db" {
		t.Fatalf("namespace apps %+v", apps)
	}

	kinds := map[string]string{}
	for _, f := range append(tr.Shared, apps.Files...) {
		kinds[f.Name] = f.Kind
	}

	if kinds["apps"] != KindNamespace || kinds["developer"] != KindACLPolicy || kinds["api"] != KindJob || kinds["api-config"] != KindVariable {
		t.Fatalf("kinds %v", kinds)
	}
}

func TestLoad_SharedDir(t *testing.T) {
	t.Parallel()

	tr, err := Load(fstest.MapFS{
		"workbook.hcl":                    {Data: []byte(goodManifest)},
		"shared/acl/policies/dev.acl.hcl": {Data: []byte(`policy "dev" {}`)},
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(tr.Shared) != 1 {
		t.Fatalf("shared files %+v", tr.Shared)
	}

	if f := tr.Shared[0]; f.Path != "shared/acl/policies/dev.acl.hcl" || f.Kind != KindACLPolicy || f.Name != "dev" {
		t.Fatalf("shared file %+v", f)
	}
}

// TestLoad_OldDirsRefused: shared/ was global/ (the released v0.1.0 read
// it) and then cluster/; a workbook with either is told the new name, once
// for each directory however many files it has.
func TestLoad_OldDirsRefused(t *testing.T) {
	t.Parallel()

	for _, dir := range []string{"global", "cluster"} {
		t.Run(dir, func(t *testing.T) {
			t.Parallel()

			want := "the directory " + dir + "/ is now shared/"

			_, err := Load(fstest.MapFS{
				"workbook.hcl":                              {Data: []byte(goodManifest)},
				dir + "/x.acl.hcl":                          {Data: []byte(`policy "x" {}`)},
				dir + "/namespaces/apps.namespace.hcl":      {Data: []byte(`namespace "apps" {}`)},
				"shared/namespaces/web.namespace.hcl":       {Data: []byte(`namespace "web" {}`)},
				"namespaces/apps/jobs/api.unknown-kind.hcl": {Data: []byte(`job "api" {}`)},
			})
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("got %v, want %q", err, want)
			}

			if n := strings.Count(err.Error(), want); n != 1 {
				t.Fatalf("the refusal is said %d times, want once: %v", n, err)
			}

			if !strings.Contains(err.Error(), "api.unknown-kind.hcl") {
				t.Fatalf("the other errors of the workbook are not reported: %v", err)
			}
		})
	}

	// Both old directories: each is named once.
	_, err := Load(fstest.MapFS{
		"workbook.hcl":      {Data: []byte(goodManifest)},
		"global/x.acl.hcl":  {Data: []byte(`policy "x" {}`)},
		"global/y.acl.hcl":  {Data: []byte(`policy "y" {}`)},
		"cluster/x.acl.hcl": {Data: []byte(`policy "x" {}`)},
		"cluster/y.acl.hcl": {Data: []byte(`policy "y" {}`)},
	})
	if err == nil || strings.Count(err.Error(), "the directory global/ is now shared/") != 1 ||
		strings.Count(err.Error(), "the directory cluster/ is now shared/") != 1 {
		t.Fatalf("both old directories: %v", err)
	}

	// Only a top-level directory is an old name: a namespace cluster and a
	// directory cluster/ below shared/ still load.
	tr, err := Load(fstest.MapFS{
		"workbook.hcl": {Data: []byte(goodManifest)},
		"shared/namespaces/cluster.namespace.hcl": {Data: []byte(`namespace "cluster" {}`)},
		"shared/cluster/x.acl.hcl":                {Data: []byte(`policy "x" {}`)},
		"namespaces/cluster/jobs/api.norca.hcl":   {Data: []byte(`job "api" {}`)},
	})
	if err != nil {
		t.Fatalf("a namespace cluster and shared/cluster/: %v", err)
	}

	if len(tr.Shared) != 2 || len(tr.Namespaces) != 1 || tr.Namespaces[0].Name != "cluster" {
		t.Fatalf("shared files %+v, namespaces %+v", tr.Shared, tr.Namespaces)
	}
}

func TestLoad_Warnings(t *testing.T) {
	t.Parallel()

	fsys := sampleTree()
	fsys["shared/quotas/developer.acl.hcl"] = &fstest.MapFile{Data: []byte(`policy "developer" {}`)}

	tr, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}

	if len(tr.Warnings) != 1 || !strings.Contains(tr.Warnings[0], "a acl-policy in quotas/") {
		t.Fatalf("warnings %v", tr.Warnings)
	}
}

func TestLoad_Refused(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		path string
		want string
	}{
		{name: "a role in a namespace", path: "namespaces/apps/acl/dev.role.hcl", want: "a acl-role does not belong in namespaces/"},
		{name: "a node pool in a namespace", path: "namespaces/apps/pools/gpu.pool.hcl", want: "a node-pool does not belong in namespaces/"},
		{name: "a Consul KV key without kv/_kv.hcl", path: "kv/app/config", want: "the keys of kv/ need kv/_kv.hcl"},
		{name: "a file directly in stacks/", path: "stacks/stack.hcl", want: "a file of stacks/ is in the directory of its stack"},
		{name: "a stack name in capitals", path: "stacks/Data/stack.hcl", want: `"Data": lower case letters`},
		{name: "a volume in shared/", path: "shared/volumes/a.volume.hcl", want: "a volume does not belong in shared/"},
		{name: "a scheduler configuration in a namespace", path: "namespaces/apps/operator/a.scheduler.hcl", want: "a scheduler-config does not belong in namespaces/"},
		{name: "an autopilot configuration in a namespace", path: "namespaces/apps/operator/a.autopilot.hcl", want: "a autopilot-config does not belong in namespaces/"},
		{name: "an admin network policy in a namespace", path: "namespaces/apps/network-policies/a.admin-network.hcl", want: "a admin-network-policy does not belong in namespaces/"},
		{name: "a network policy in shared/", path: "shared/network-policies/a.network.hcl", want: "a network-policy does not belong in shared/"},
		{name: "an intention in shared/", path: "shared/intentions/a.intention.hcl", want: "a service-intention does not belong in shared/"},
		{name: "an extension of no kind", path: "namespaces/apps/jobs/api.hcl", want: "the extension names no kind (.norca.hcl, .namespace.hcl, .quota.hcl, .pool.hcl, .acl.hcl, .role.hcl"},
		{name: "a job in shared/", path: "shared/jobs/api.norca.hcl", want: "a job does not belong in shared/"},
		{name: "a namespace in a namespace", path: "namespaces/apps/ns/x.namespace.hcl", want: "a namespace does not belong in namespaces/"},
		{name: "an unknown directory", path: "regions/eu-1/scheduler.json", want: "regions/ is not a directory of a workbook"},
		{name: "a bad namespace name", path: "namespaces/Apps_1/jobs/a.norca.hcl", want: `namespace "Apps_1"`},
		{name: "a file right below namespaces/", path: "namespaces/a.norca.hcl", want: "in the directory of its namespace"},
		{name: "a character Windows refuses", path: "namespaces/apps/jobs/a:b.norca.hcl", want: `the character ':'`},
		{name: "a name Windows reserves", path: "namespaces/apps/jobs/con.norca.hcl", want: "con is a reserved name on Windows"},
		{name: "a trailing dot", path: "namespaces/apps/jobs./x.norca.hcl", want: "does not end with a dot"},
		{name: "an _ignore.hcl below the root", path: "shared/_ignore.hcl", want: "shared/_ignore.hcl: _ignore.hcl is read only in the root directory"},
		{name: "a namespace name too long for its stack", path: "namespaces/" + strings.Repeat("a", 52) + "/jobs/a.norca.hcl", want: "at most 51, so that its stack workbook-ns-"},
		{name: "a path too long", path: "namespaces/apps/jobs/" + strings.Repeat("a", 230) + ".norca.hcl", want: "characters long, at most 240"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fsys := sampleTree()
			fsys[tt.path] = &fstest.MapFile{Data: []byte("x")}

			_, err := Load(fsys)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Load error %v, want one with %q", err, tt.want)
			}
		})
	}
}

// The longest namespace name makes a stack name of 63 characters, the
// longest Rigger takes.
func TestLoad_LongestNamespace(t *testing.T) {
	t.Parallel()

	name := strings.Repeat("a", 51)
	fsys := sampleTree()
	fsys["namespaces/"+name+"/jobs/a.norca.hcl"] = &fstest.MapFile{Data: []byte(`job "a" {}`)}

	tr, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}

	found := false
	for _, ns := range tr.Namespaces {
		found = found || ns.Name == name
	}

	if stack := NamespaceStack(name); !found || len(stack) != 63 {
		t.Fatalf("namespace found: %t, stack %s has %d characters, want 63", found, stack, len(stack))
	}
}

// Two paths that differ only by case break a checkout on a file system that
// ignores case, so they are refused everywhere.
func TestLoad_CaseCollision(t *testing.T) {
	t.Parallel()

	fsys := sampleTree()
	fsys["namespaces/apps/jobs/API.norca.hcl"] = &fstest.MapFile{Data: []byte("x")}

	_, err := Load(fsys)
	if err == nil || !strings.Contains(err.Error(), "differ only by case") {
		t.Fatalf("Load error %v", err)
	}
}

// A symbolic link in the tree is refused, never followed.
func TestLoad_SymbolicLink(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need privileges on Windows")
	}

	dir := t.TempDir()
	for name, f := range sampleTree() {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, f.Data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "namespaces/apps/jobs/passwd.norca.hcl")); err != nil {
		t.Fatal(err)
	}

	_, err := Load(os.DirFS(dir))
	if err == nil || !strings.Contains(err.Error(), "a symbolic link") {
		t.Fatalf("Load error %v", err)
	}
}

// The ACL roles, auth methods and binding rules, the node pools and the
// admin network policies are kinds of shared/, the network policies and
// intentions kinds of a namespace, by their extensions, in the directories
// of design §4.
func TestLoad_SharedKinds(t *testing.T) {
	t.Parallel()

	fsys := sampleTree()
	fsys["shared/acl/roles/developer.role.hcl"] = &fstest.MapFile{Data: []byte(`role "developer" {}`)}
	fsys["shared/acl/auth-methods/okta.auth.hcl"] = &fstest.MapFile{Data: []byte(`auth_method "okta" {}`)}
	fsys["shared/acl/binding-rules/developers.binding.hcl"] = &fstest.MapFile{Data: []byte(`binding_rule "developers" {}`)}
	fsys["shared/node-pools/gpu.pool.hcl"] = &fstest.MapFile{Data: []byte(`node_pool "gpu" {}`)}
	fsys["shared/network-policies/baseline.admin-network.hcl"] = &fstest.MapFile{Data: []byte(`admin_network_policy "baseline" {}`)}
	fsys["namespaces/apps/network-policies/db.network.hcl"] = &fstest.MapFile{Data: []byte(`network_policy "db" {}`)}
	fsys["namespaces/apps/intentions/web-to-api.intention.hcl"] = &fstest.MapFile{Data: []byte(`intention "web-to-api" {}`)}
	fsys["namespaces/apps/volumes/data.volume.hcl"] = &fstest.MapFile{Data: []byte(`id = "data"`)}
	fsys["shared/operator/default.scheduler.hcl"] = &fstest.MapFile{Data: []byte(`scheduler_config {}`)}
	fsys["shared/operator/default.autopilot.hcl"] = &fstest.MapFile{Data: []byte(`autopilot_config {}`)}

	tr, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}

	if len(tr.Warnings) != 0 {
		t.Fatalf("warnings %v", tr.Warnings)
	}

	got := map[string]string{}
	for _, f := range tr.Shared {
		got[f.Path] = f.Kind + " " + f.Name
	}

	for _, ns := range tr.Namespaces {
		for _, f := range ns.Files {
			got[f.Path] = f.Kind + " " + f.Name
		}
	}

	for p, want := range map[string]string{
		"namespaces/apps/network-policies/db.network.hcl":     KindNetworkPolicy + " db",
		"namespaces/apps/intentions/web-to-api.intention.hcl": KindServiceIntention + " web-to-api",
		"shared/acl/roles/developer.role.hcl":                 KindACLRole + " developer",
		"shared/acl/auth-methods/okta.auth.hcl":               KindACLAuthMethod + " okta",
		"shared/acl/binding-rules/developers.binding.hcl":     KindACLBindingRule + " developers",
		"shared/node-pools/gpu.pool.hcl":                      KindNodePool + " gpu",
		"shared/network-policies/baseline.admin-network.hcl":  KindAdminNetworkPolicy + " baseline",
		"namespaces/apps/volumes/data.volume.hcl":             KindVolume + " data",
		"shared/operator/default.scheduler.hcl":               KindSchedulerConfig + " default",
		"shared/operator/default.autopilot.hcl":               KindAutopilotConfig + " default",
	} {
		if got[p] != want {
			t.Errorf("%s = %q, want %q", p, got[p], want)
		}
	}
}

// The directory decides the namespace of a file of namespaces/<ns>/: a
// namespace attribute that names another one is refused, else the object
// would land in that namespace, past the owners of the directory
// (doc/errors.md 4.9).
func TestLoad_ANamespaceOtherThanTheDirectory(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, path, data, want string
	}{
		{name: "a job of another namespace", path: "namespaces/apps/jobs/api.norca.hcl",
			data: "job \"api\" {\n  namespace = \"prod\"\n}\n", want: `namespace "prod" in a file of namespaces/apps/`},
		{name: "a volume of another namespace", path: "namespaces/apps/volumes/data.volume.hcl",
			data: "volume \"data\" {\n  namespace = \"prod\"\n}\n", want: `namespace "prod" in a file of namespaces/apps/`},
		{name: "a namespace that is no literal", path: "namespaces/apps/jobs/api.norca.hcl",
			data: "job \"api\" {\n  namespace = \"${\"pr\"}od\"\n}\n", want: "namespaces/apps/"},
		{name: "the namespace of the directory", path: "namespaces/apps/jobs/api.norca.hcl",
			data: "job \"api\" {\n  namespace = \"apps\"\n}\n"},
		{name: "no namespace", path: "namespaces/apps/jobs/api.norca.hcl",
			data: "job \"api\" {}\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fsys := sampleTree()
			fsys[tt.path] = &fstest.MapFile{Data: []byte(tt.data)}

			_, err := Load(fsys)
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Load error %v, want one with %q", err, tt.want)
			}
		})
	}
}
