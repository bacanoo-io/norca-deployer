// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestImport takes over a platform made through the API: a namespace, a
// quota, an admission policy, an object kind, an object of it and an external
// service, and with ACLs (NORCA_TOKEN, a management token) an ACL policy, a
// role, an auth method with a client secret, a binding rule, a node pool, an
// admin network policy, a network policy and an intention are imported as
// the files of a tree, the first apply takes them over unchanged, and the
// next plan has nothing to do. The client secret is in no file: the apply
// reads it from the environment. NORCA_E2E_WORKBOOK=1, NORCA_ADDR,
// NORCA_TOKEN.
func TestImport(t *testing.T) {
	if os.Getenv("NORCA_E2E_WORKBOOK") == "" {
		t.Skip("NORCA_E2E_WORKBOOK is not set")
	}
	n := &norca{t: t, addr: cmp.Or(os.Getenv("NORCA_ADDR"), "http://127.0.0.1:4646"), token: os.Getenv("NORCA_TOKEN")}
	acls := n.token != ""
	if code, body := n.do(http.MethodGet, "/v1/agent/self", nil); code != http.StatusOK {
		t.Fatalf("the agent at %s: %d %s", n.addr, code, body)
	}
	put := func(path string, body any) {
		t.Helper()
		if code, out := n.do(http.MethodPut, path, body); code != http.StatusOK {
			t.Fatalf("PUT %s: %d %s", path, code, out)
		}
	}

	put("/v1/namespace/imp", map[string]any{"Name": "imp", "Description": "made through the API"})
	put("/v1/quota", map[string]any{
		"Name": "small", "Description": "a small quota",
		"Limits": []map[string]any{{"Region": "global", "RegionLimit": map[string]any{"CPU": 1000, "MemoryMB": 512}}},
	})
	put("/v1/admission-policy/no-latest", map[string]any{
		"Name": "no-latest", "Description": "warns about a latest tag", "Action": "warn",
		"Match": map[string]any{"Resources": []string{"job"}},
		"Rules": []map[string]any{{"Expression": "true", "Message": "never shown"}},
	})
	put("/v1/object-kind/example.com/Widget", map[string]any{
		"Group": "example.com", "Kind": "Widget", "Namespaced": true, "Description": "a widget",
		"Schema": `{"type":"object","properties":{"spec":{"type":"object"}}}`,
	})
	put("/v1/object/example.com/Widget/widget-1?namespace=imp", map[string]any{
		"Group": "example.com", "Kind": "Widget", "Namespace": "imp", "Name": "widget-1",
		"Labels": map[string]string{"team": "a"}, "Spec": map[string]any{"size": 3, "colour": "blue"},
	})
	put("/v1/service/external/billing?namespace=imp", map[string]any{
		"Name": "billing", "Address": "10.0.0.5", "Port": 5432, "Tags": []string{"db"}, "Meta": map[string]string{"owner": "finance"},
	})
	put("/v1/node/pools", map[string]any{"Name": "imp-pool", "Description": "made through the API", "Meta": map[string]string{"tier": "imp"}})
	put("/v1/admin-network-policy/imp-no-metadata", map[string]any{
		"Name": "imp-no-metadata", "Priority": 10, "Namespaces": []string{"imp"},
		"Egress": []map[string]any{{"Name": "metadata", "Action": "deny", "Peers": []map[string]any{{"CIDR": []string{"169.254.169.254/32"}}}}},
	})
	put("/v1/network-policy/imp-db?namespace=imp", map[string]any{
		"Name": "imp-db", "Namespace": "imp", "Selector": map[string]string{"app": "db"},
		"Ingress": []map[string]any{{"Peers": []map[string]any{{"Selector": map[string]string{"app": "web"}}}, "Ports": []string{"5432/tcp"}}},
	})
	put("/v1/service-intention?namespace=imp", map[string]any{
		"Namespace": "imp", "Source": "web", "Destination": "db", "Action": "allow", "Description": "web to db",
	})
	const clientSecret = "imported-oidc-s3cret"
	if acls {
		put("/v1/acl/policy/imp-read", map[string]any{"Name": "imp-read", "Rules": `namespace "imp" { policy = "read" }`})
		put("/v1/acl/role", map[string]any{"Name": "imp-reader", "Description": "reads imp", "Policies": []map[string]string{{"Name": "imp-read"}}})
		put("/v1/acl/auth-method", map[string]any{
			"Name": "imp-sso", "Type": "OIDC", "MaxTokenTTL": "1h0m0s",
			"Config": map[string]any{
				"OIDCDiscoveryURL": "https://sso.example.com", "OIDCClientID": "norca", "OIDCClientSecret": clientSecret,
				"BoundAudiences": []string{"norca"}, "AllowedRedirectURIs": []string{"http://localhost:4649/oidc/callback"},
			},
		})
		put("/v1/acl/binding-rule", map[string]any{
			"AuthMethod": "imp-sso", "Selector": `"readers" in list.groups`, "BindType": "role", "BindName": "imp-reader",
		})
		// The apply sends the client secret from the environment.
		t.Setenv("NORCA_AUTH_IMP_SSO_CLIENT_SECRET", clientSecret)
	}

	// What the objects are before the takeover, to compare after it.
	type snapshot struct{ path, field string }
	reads := []snapshot{
		{"/v1/admission-policy/no-latest", "Rules"},
		{"/v1/object-kind/example.com/Widget", "Schema"},
		{"/v1/object/example.com/Widget/widget-1?namespace=imp", "Spec"},
		{"/v1/quota/small", "Limits"},
		{"/v1/node/pool/imp-pool", "Meta"},
		{"/v1/admin-network-policy/imp-no-metadata", "Egress"},
		{"/v1/network-policy/imp-db?namespace=imp", "Ingress"},
	}
	if acls {
		reads = append(reads, snapshot{"/v1/acl/role/name/imp-reader", "Policies"}, snapshot{"/v1/acl/auth-method/imp-sso", "Config"})
	}
	field := func(path, name string) string {
		code, body := n.do(http.MethodGet, path, nil)
		if code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, code, body)
		}
		var m map[string]any
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(m[name])
		return string(data)
	}
	before := map[string]string{}
	for _, r := range reads {
		before[r.path] = field(r.path, r.field)
	}

	bin := buildDeployer(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "workbook.hcl"), []byte("workbook {\n  name    = \"imported\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(t.TempDir(), "norca-workbook.hcl")
	if err := os.WriteFile(config, []byte(fmt.Sprintf("region \"global\" {\n  address   = %q\n  token_env = \"NORCA_TOKEN\"\n}\n\n"+
		"values {\n  env = [\"NORCA_AUTH_*\"]\n}\n", n.addr)), 0o600); err != nil {
		t.Fatal(err)
	}
	tree := func(args ...string) (string, error) {
		t.Helper()
		cmd := exec.Command(bin, append([]string{"workbook"}, append(args, "-d", root, "--config", config)...)...) //nolint:gosec // the binary the test built
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		err := cmd.Run()
		return out.String(), err
	}

	out, err := tree("import")
	if err != nil {
		t.Fatalf("import: %v\n%s", err, out)
	}
	t.Logf("import:\n%s", out)

	// The operator configurations are imported only when asked for.
	if _, err := os.Stat(filepath.Join(root, "cluster", "operator")); err == nil {
		t.Fatal("the default import wrote the operator configurations")
	}
	if out, err := tree("import", "--kind", "scheduler-config,autopilot-config"); err != nil {
		t.Fatalf("import of the operator configurations: %v\n%s", err, out)
	}
	files := []string{
		"cluster/namespaces/imp.namespace.hcl",
		"cluster/quotas/small.quota.hcl",
		"cluster/admission-policies/no-latest.admission.hcl",
		"cluster/object-kinds/widget-example-com.kind.hcl",
		"cluster/node-pools/imp-pool.pool.hcl",
		"cluster/network-policies/imp-no-metadata.admin-network.hcl",
		"namespaces/imp/objects/widget-1.object.hcl",
		"namespaces/imp/services/billing.external.hcl",
		"namespaces/imp/network-policies/imp-db.network.hcl",
		"namespaces/imp/intentions/web-to-db.intention.hcl",
		"cluster/operator/default.scheduler.hcl",
		"cluster/operator/default.autopilot.hcl",
	}
	if acls {
		files = append(files, "cluster/acl/policies/imp-read.acl.hcl", "cluster/acl/roles/imp-reader.role.hcl",
			"cluster/acl/auth-methods/imp-sso.auth.hcl", "cluster/acl/binding-rules/imp-sso-imp-reader.binding.hcl")
	}
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f)))
		if err != nil {
			t.Fatalf("import wrote no %s:\n%s", f, out)
		}
		t.Logf("%s:\n%s", f, data)
	}
	if strings.Contains(out, "rigger.norca.io") || strings.Contains(out, "norca.io/") {
		t.Errorf("import touched a kind of Norca:\n%s", out)
	}
	if acls && !strings.Contains(out, "NORCA_AUTH_IMP_SSO_CLIENT_SECRET") {
		t.Errorf("import warns of no client secret:\n%s", out)
	}
	// The client secret is in no file of the workbook.
	if err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		if err == nil && strings.Contains(string(data), clientSecret) {
			t.Errorf("%s holds the client secret", p)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if out, err := tree("validate"); err != nil {
		t.Fatalf("validate: %v\n%s", err, out)
	}
	// The imported objects belong to no release: the servers take them over
	// only when the run asks for it.
	if out, err := tree("apply", "--yes"); err == nil || !strings.Contains(out, "--adopt") {
		t.Fatalf("apply (the takeover) without --adopt: %v, want a refusal that names --adopt\n%s", err, tail(out))
	}
	if out, err := tree("apply", "--yes", "--adopt"); err != nil {
		t.Fatalf("apply (the takeover): %v\n%s", err, tail(out))
	}
	if out, err := tree("plan", "--detailed-exitcode"); err != nil {
		t.Fatalf("the plan after the takeover has changes: %v\n%s", err, out)
	}
	for _, r := range reads {
		if after := field(r.path, r.field); after != before[r.path] {
			t.Errorf("%s %s changed in the takeover:\nbefore %s\nafter  %s", r.path, r.field, before[r.path], after)
		}
	}
	if !n.exists("/v1/service/billing?namespace=imp") {
		t.Error("the external service billing is gone after the takeover")
	}
	if !n.exists("/v1/service-intention?namespace=imp&source=web&destination=db") {
		t.Error("the intention web -> db is gone after the takeover")
	}
}
