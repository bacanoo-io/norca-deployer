// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/values"
)

// encryptedPassword is an encrypted value of the tests' resolver.
const encryptedPassword = crypto.EncryptedPrefix + "cGFzc3dvcmQ="

// testResolver decrypts encryptedPassword.
func testResolver() *values.Resolver {
	return &values.Resolver{Decrypt: func(v string) (string, error) {
		if v != encryptedPassword {
			return "", errors.New("unknown value")
		}

		return "s3cret", nil
	}}
}

// mustParse fails the test when data is no HCL.
func mustParse(t *testing.T, name string, data []byte) {
	t.Helper()

	if _, diags := hclsyntax.ParseConfig(data, name, hcl.InitialPos); diags.HasErrors() {
		t.Fatalf("%s is no HCL: %s\n%s", name, diags.Error(), data)
	}
}

func TestBuild(t *testing.T) {
	t.Parallel()

	fsys := sampleTree()
	fsys["namespaces/apps/secrets/api/db.hcl"] = &fstest.MapFile{Data: []byte(
		"items = {\n  user = \"api\"\n  password = \"" + encryptedPassword + "\"\n  token = \"!generate:api-token\"\n  odd = \"${not a template}\"\n}\n\noverwrite = true\n")}

	tr, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}

	stacks, err := Build(tr, "eu-1", nil, testResolver())
	if err != nil {
		t.Fatal(err)
	}

	// stack_order names workbook-ns-apps; workbook-shared is always first.
	names := []string{}
	for _, s := range stacks {
		names = append(names, s.Name)
	}

	if strings.Join(names, " ") != "workbook-shared workbook-ns-apps workbook-ns-web" {
		t.Fatalf("stacks %v", names)
	}

	shared, apps := stacks[0], stacks[1]

	if shared.Namespace != defaultNamespace || apps.Namespace != "apps" || apps.Region != "eu-1" {
		t.Fatalf("stacks %+v %+v", shared, apps)
	}

	wantStack := "rigger {\n  name      = \"workbook-ns-apps\"\n  namespace = \"apps\"\n  region    = \"eu-1\"\n}\n\nmodule \"workbook-apps\" {\n  source = \"./modules/workbook-apps\"\n}\n"
	if got := string(apps.Files["stack.hcl"]); got != wantStack {
		t.Fatalf("stack.hcl =\n%s\nwant\n%s", got, wantStack)
	}

	if got := string(apps.Files["modules/workbook-apps/metadata.hcl"]); got != "module {\n  name = \"workbook-apps\"\n}\n" {
		t.Fatalf("metadata.hcl =\n%s", got)
	}

	if string(apps.Files["modules/workbook-apps/api.norca.hcl"]) != `job "api" {}` || apps.Files["modules/workbook-apps/api-config.var.hcl"] == nil {
		t.Fatalf("files %v", keys(apps.Files))
	}

	secrets := string(apps.Files["secrets.hcl"])
	for _, want := range []string{`secret "api/db"`, `"user"     = "api"`, `"password" = var.workbook_secret_1`, `"token"    = "!generate:api-token"`, `"odd"      = "$${not a template}"`, "overwrite = true"} {
		if !strings.Contains(secrets, want) {
			t.Errorf("secrets.hcl has no %q:\n%s", want, secrets)
		}
	}

	if strings.Contains(secrets, "s3cret") || strings.Contains(string(apps.Files["variables.hcl"]), "s3cret") {
		t.Fatal("a resolved secret value is in the files of the stack")
	}

	if !strings.Contains(string(apps.Files["variables.hcl"]), "variable \"workbook_secret_1\" {\n  sensitive = true\n}") {
		t.Fatalf("variables.hcl =\n%s", apps.Files["variables.hcl"])
	}

	if apps.Values["workbook_secret_1"] != "s3cret" || len(apps.Sensitive) != 1 {
		t.Fatalf("values %v, sensitive %v", apps.Values, apps.Sensitive)
	}

	for _, s := range stacks {
		for name, data := range s.Files {
			if strings.HasSuffix(name, ".hcl") && !strings.HasPrefix(name, "modules/") {
				mustParse(t, s.Name+"/"+name, data)
			}
		}
	}
}

func TestBuild_SharedStack(t *testing.T) {
	t.Parallel()

	tr, err := Load(fstest.MapFS{
		"workbook.hcl":                         {Data: []byte("workbook {\n  name    = \"acme\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n")},
		"shared/namespaces/apps.namespace.hcl": {Data: []byte(`namespace "apps" {}`)},
	})
	if err != nil {
		t.Fatal(err)
	}

	stacks, err := Build(tr, "eu-1", nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	if SharedStack != "workbook-shared" || len(stacks) != 1 || stacks[0].Name != "workbook-shared" {
		t.Fatalf("SharedStack %q, stacks %v", SharedStack, stacks)
	}

	s := stacks[0]
	if s.release != "workbook-shared" || s.Namespace != defaultNamespace || !IsGeneratedStack(s.Name) {
		t.Fatalf("stack %+v", s)
	}

	wantStack := "rigger {\n  name      = \"workbook-shared\"\n  namespace = \"default\"\n  region    = \"eu-1\"\n}\n\n" +
		"module \"workbook-shared\" {\n  source = \"./modules/workbook-shared\"\n}\n"
	if got := string(s.Files["stack.hcl"]); got != wantStack {
		t.Fatalf("stack.hcl =\n%s\nwant\n%s", got, wantStack)
	}

	if s.Files["modules/workbook-shared/apps.namespace.hcl"] == nil {
		t.Fatalf("files %v", keys(s.Files))
	}
}

// A namespace named shared does not collide with the shared stack: its stack
// is workbook-ns-shared, and its release workbook-shared is in the namespace
// shared, while the shared stack's release of the same name is in default.
func TestBuild_NamespaceShared(t *testing.T) {
	t.Parallel()

	tr, err := Load(fstest.MapFS{
		"workbook.hcl":                           {Data: []byte("workbook {\n  name    = \"acme\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n")},
		"shared/namespaces/shared.namespace.hcl": {Data: []byte(`namespace "shared" {}`)},
		"namespaces/shared/jobs/api.norca.hcl":   {Data: []byte(`job "api" {}`)},
	})
	if err != nil {
		t.Fatal(err)
	}

	stacks, err := Build(tr, "eu-1", nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(stacks) != 2 {
		t.Fatalf("stacks %v", stacks)
	}

	shared, ns := stacks[0], stacks[1]
	if shared.Name != SharedStack || shared.Namespace != defaultNamespace || shared.release != "workbook-shared" {
		t.Fatalf("the shared stack %s in %s, release %s", shared.Name, shared.Namespace, shared.release)
	}

	if ns.Name != "workbook-ns-shared" || ns.Namespace != "shared" || ns.release != "workbook-shared" {
		t.Fatalf("the namespace stack %s in %s, release %s", ns.Name, ns.Namespace, ns.release)
	}
}

func TestBuild_Refused(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		edit func(fstest.MapFS)
		want string
	}{
		{
			name: "two files of one name in a stack",
			edit: func(f fstest.MapFS) { f["namespaces/apps/other/api.norca.hcl"] = &fstest.MapFile{Data: []byte("x")} },
			want: `are both the job "api" of the stack workbook-ns-apps`,
		},
		{
			name: "a secret value that does not resolve",
			edit: func(f fstest.MapFS) {
				f["namespaces/apps/secrets/api/db.hcl"] = &fstest.MapFile{Data: []byte("items = {\n  token = \"!env:NORCA_TOKEN\"\n}\n")}
			},
			want: "item token",
		},
		{
			name: "a secret without items",
			edit: func(f fstest.MapFS) {
				f["namespaces/apps/secrets/api/db.hcl"] = &fstest.MapFile{Data: []byte("overwrite = true\n")}
			},
			want: "a secret has items",
		},
		{
			name: "stack_order names no stack",
			edit: func(f fstest.MapFS) {
				f["workbook.hcl"] = &fstest.MapFile{Data: []byte(strings.Replace(goodManifest, "workbook-ns-apps", "workbook-ns-none", 1))}
			},
			want: "stack_order: workbook-ns-none is not a stack of the workbook",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fsys := sampleTree()
			tt.edit(fsys)

			tr, err := Load(fsys)
			if err != nil {
				t.Fatal(err)
			}

			_, err = Build(tr, "eu-1", nil, testResolver())
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Build error %v, want one with %q", err, tt.want)
			}
		})
	}
}

func keys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	return out
}

// authMethodFile is an OIDC auth method whose client secret is secret.
func authMethodFile(secret string) []byte {
	return []byte("auth_method \"okta\" {\n  type = \"OIDC\"\n\n  config {\n    oidc_client_id     = \"norca\"\n    oidc_client_secret = \"" +
		secret + "\"\n  }\n}\n")
}

// The client secret of an auth method given as a value form is resolved
// by the deployer and travels as a sensitive value: a variable of the
// stack, handed to the implicit module, never in a file of the stack.
func TestBuild_AuthMethodSecret(t *testing.T) {
	t.Parallel()

	fsys := sampleTree()
	fsys["shared/acl/auth-methods/okta.auth.hcl"] = &fstest.MapFile{Data: authMethodFile(encryptedPassword)}

	tr, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}

	stacks, err := Build(tr, "eu-1", nil, testResolver())
	if err != nil {
		t.Fatal(err)
	}

	shared := stacks[0]
	for name, data := range shared.Files {
		if strings.Contains(string(data), "s3cret") || strings.Contains(string(data), encryptedPassword) {
			t.Fatalf("%s holds the client secret:\n%s", name, data)
		}
	}

	auth := string(shared.Files["modules/workbook-shared/okta.auth.hcl"])
	if !strings.Contains(auth, "oidc_client_secret = var.workbook_secret_1") || !strings.Contains(auth, `oidc_client_id     = "norca"`) {
		t.Fatalf("okta.auth.hcl =\n%s", auth)
	}

	wantModuleVars := "variable \"workbook_secret_1\" {\n  type      = string\n  sensitive = true\n}\n"
	if got := string(shared.Files["modules/workbook-shared/variables.hcl"]); got != wantModuleVars {
		t.Fatalf("variables.hcl of the module =\n%s\nwant\n%s", got, wantModuleVars)
	}

	if got := string(shared.Files["variables.hcl"]); got != "variable \"workbook_secret_1\" {\n  sensitive = true\n}\n" {
		t.Fatalf("variables.hcl of the stack =\n%s", got)
	}

	if !strings.Contains(string(shared.Files["stack.hcl"]), "values = {\n    workbook_secret_1 = var.workbook_secret_1\n  }") {
		t.Fatalf("stack.hcl =\n%s", shared.Files["stack.hcl"])
	}

	if shared.Values["workbook_secret_1"] != "s3cret" || len(shared.Sensitive) != 1 || len(tr.Warnings) != 0 {
		t.Fatalf("values %v, sensitive %v, warnings %v", shared.Values, shared.Sensitive, tr.Warnings)
	}

	for name, data := range shared.Files {
		if strings.HasSuffix(name, ".hcl") {
			mustParse(t, name, data)
		}
	}
}

// A client secret in plain text stays where it is, with a warning; one the
// servers would generate is refused; an auth method without one is sent
// as it is.
func TestBuild_AuthMethodSecretForms(t *testing.T) {
	t.Parallel()

	build := func(t *testing.T, data []byte) (*Tree, []*Stack, error) {
		t.Helper()

		fsys := sampleTree()
		fsys["shared/acl/auth-methods/okta.auth.hcl"] = &fstest.MapFile{Data: data}

		tr, err := Load(fsys)
		if err != nil {
			t.Fatal(err)
		}

		stacks, err := Build(tr, "eu-1", nil, testResolver())

		return tr, stacks, err
	}

	t.Run("plain text", func(t *testing.T) {
		t.Parallel()

		tr, stacks, err := build(t, authMethodFile("plain"))
		if err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(string(stacks[0].Files["modules/workbook-shared/okta.auth.hcl"]), `"plain"`) || len(stacks[0].Values) != 0 {
			t.Fatalf("files %v values %v", keys(stacks[0].Files), stacks[0].Values)
		}

		if len(tr.Warnings) != 1 || !strings.Contains(tr.Warnings[0], "oidc_client_secret is in plain text") {
			t.Fatalf("warnings %v", tr.Warnings)
		}
	})

	t.Run("generated", func(t *testing.T) {
		t.Parallel()

		if _, _, err := build(t, authMethodFile("!generate:okta")); err == nil || !strings.Contains(err.Error(), "can't generate the client secret") {
			t.Fatalf("err = %v", err)
		}
	})

	// The config as an object attribute or a dynamic block is sent as it
	// is: a value form in it would reach the servers as its own text (the
	// ciphertext or "!env:NAME" as the client secret), so it is refused
	// (doc/errors.md 4.2).
	for name, data := range map[string]string{
		"a value form in the config attribute":        "auth_method \"okta\" {\n  type   = \"OIDC\"\n  config = {\n    oidc_client_secret = \"" + encryptedPassword + "\"\n  }\n}\n",
		"an environment form in the config attribute": "auth_method \"okta\" {\n  type   = \"OIDC\"\n  config = { oidc_client_secret = \"!env:OKTA_SECRET\" }\n}\n",
		"a value form in a dynamic config":            "auth_method \"okta\" {\n  type = \"OIDC\"\n  dynamic \"config\" {\n    for_each = [1]\n    content {\n      oidc_client_secret = \"!env:OKTA_SECRET\"\n    }\n  }\n}\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if _, _, err := build(t, []byte(data)); err == nil || !strings.Contains(err.Error(), "write the config of an auth method as a block") {
				t.Fatalf("err = %v", err)
			}
		})
	}

	t.Run("plain text in the config attribute", func(t *testing.T) {
		t.Parallel()

		tr, _, err := build(t, []byte("auth_method \"okta\" {\n  type   = \"OIDC\"\n  config = { oidc_client_secret = \"plain\" }\n}\n"))
		if err != nil {
			t.Fatal(err)
		}

		if len(tr.Warnings) != 1 || !strings.Contains(tr.Warnings[0], "oidc_client_secret is in plain text") {
			t.Fatalf("warnings %v", tr.Warnings)
		}
	})

	t.Run("no secret", func(t *testing.T) {
		t.Parallel()

		data := []byte("auth_method \"okta\" {\n  type = \"JWT\"\n}\n")

		tr, stacks, err := build(t, data)
		if err != nil || len(tr.Warnings) != 0 {
			t.Fatalf("err %v warnings %v", err, tr.Warnings)
		}

		if string(stacks[0].Files["modules/workbook-shared/okta.auth.hcl"]) != string(data) || stacks[0].Files["variables.hcl"] != nil {
			t.Fatalf("files %v", keys(stacks[0].Files))
		}
	})
}

// volumeFile is a CSI volume of apps whose secrets block holds these lines.
func volumeFile(secrets string) []byte {
	return []byte("volume \"data\" {\n  type        = \"csi\"\n  plugin_id   = \"ebs\"\n  external_id = \"vol-1\"\n\n  secrets {\n" +
		secrets + "  }\n}\n")
}

// The secrets of a CSI volume given as value forms are resolved by the
// deployer and travel as sensitive values, as the client secret of an auth
// method does; one in plain text stays, with a warning; one the servers
// would generate is refused.
func TestBuild_VolumeSecrets(t *testing.T) {
	t.Parallel()

	build := func(t *testing.T, data []byte) (*Tree, *Stack, error) {
		t.Helper()

		fsys := sampleTree()
		fsys["namespaces/apps/volumes/data.volume.hcl"] = &fstest.MapFile{Data: data}

		tr, err := Load(fsys)
		if err != nil {
			t.Fatal(err)
		}

		stacks, err := Build(tr, "eu-1", nil, testResolver())

		for _, s := range stacks {
			if s.Name == "workbook-ns-apps" {
				return tr, s, err
			}
		}

		return tr, nil, err
	}

	t.Run("value forms", func(t *testing.T) {
		t.Parallel()

		_, _, err := build(t, volumeFile("  token = \""+encryptedPassword+"\"\n  user  = \"!env:NORCA_TEST_UNSET_VOLUME_USER\"\n"))
		if err == nil || !strings.Contains(err.Error(), "secrets.user") {
			t.Fatalf("an unset variable is not refused: %v", err)
		}

		tr, apps, err := build(t, volumeFile("  token = \""+encryptedPassword+"\"\n  region = \"eu\"\n"))
		if err != nil {
			t.Fatal(err)
		}

		for name, data := range apps.Files {
			if strings.Contains(string(data), "s3cret") || strings.Contains(string(data), encryptedPassword) {
				t.Fatalf("%s holds the secret:\n%s", name, data)
			}

			if strings.HasSuffix(name, ".hcl") {
				mustParse(t, name, data)
			}
		}

		vol := string(apps.Files["modules/workbook-apps/data.volume.hcl"])
		if !strings.Contains(vol, "token  = var.workbook_secret_1") || !strings.Contains(vol, `region = "eu"`) || !strings.Contains(vol, `external_id = "vol-1"`) {
			t.Fatalf("data.volume.hcl =\n%s", vol)
		}

		if apps.Values["workbook_secret_1"] != "s3cret" || len(apps.Sensitive) != 1 {
			t.Fatalf("values %v, sensitive %v", apps.Values, apps.Sensitive)
		}

		if len(tr.Warnings) != 1 || !strings.Contains(tr.Warnings[0], "secrets.region is in plain text") {
			t.Fatalf("warnings %v", tr.Warnings)
		}

		if !strings.Contains(string(apps.Files["stack.hcl"]), "workbook_secret_1 = var.workbook_secret_1") {
			t.Fatalf("stack.hcl =\n%s", apps.Files["stack.hcl"])
		}
	})

	t.Run("generated", func(t *testing.T) {
		t.Parallel()

		if _, _, err := build(t, volumeFile("  token = \"!generate:data\"\n")); err == nil || !strings.Contains(err.Error(), "can't generate the secrets.token of a CSI volume") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("secrets as an attribute", func(t *testing.T) {
		t.Parallel()

		data := []byte("volume \"data\" {\n  type = \"csi\"\n  secrets = {\n    token = \"" + encryptedPassword + "\"\n  }\n}\n")
		if _, _, err := build(t, data); err == nil || !strings.Contains(err.Error(), "write the secrets of a CSI volume as a block") {
			t.Fatalf("err = %v", err)
		}

		tr, apps, err := build(t, []byte("volume \"data\" {\n  type    = \"csi\"\n  secrets = { token = \"plain\" }\n}\n"))
		if err != nil || !strings.Contains(string(apps.Files["modules/workbook-apps/data.volume.hcl"]), `"plain"`) ||
			len(tr.Warnings) != 1 || !strings.Contains(tr.Warnings[0], "secrets.token is in plain text") {
			t.Fatalf("err %v warnings %v", err, tr.Warnings)
		}
	})

	t.Run("no secrets", func(t *testing.T) {
		t.Parallel()

		data := []byte("volume \"data\" {\n  type      = \"csi\"\n  plugin_id = \"ebs\"\n}\n")

		_, apps, err := build(t, data)
		if err != nil || string(apps.Files["modules/workbook-apps/data.volume.hcl"]) != string(data) {
			t.Fatalf("err %v files %v", err, keys(apps.Files))
		}
	})
}
