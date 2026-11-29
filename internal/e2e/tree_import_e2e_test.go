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
// service are imported as the files of a tree, the first apply takes them
// over unchanged, and the next plan has nothing to do. NORCA_E2E_WORKBOOK=1,
// NORCA_ADDR.
func TestImport(t *testing.T) {
	if os.Getenv("NORCA_E2E_WORKBOOK") == "" {
		t.Skip("NORCA_E2E_WORKBOOK is not set")
	}
	n := &norca{t: t, addr: cmp.Or(os.Getenv("NORCA_ADDR"), "http://127.0.0.1:4646")}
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

	// What the objects are before the takeover, to compare after it.
	type snapshot struct{ path, field string }
	reads := []snapshot{
		{"/v1/admission-policy/no-latest", "Rules"},
		{"/v1/object-kind/example.com/Widget", "Schema"},
		{"/v1/object/example.com/Widget/widget-1?namespace=imp", "Spec"},
		{"/v1/quota/small", "Limits"},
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
	if err := os.WriteFile(config, []byte(fmt.Sprintf("region \"global\" {\n  address = %q\n}\n", n.addr)), 0o600); err != nil {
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
	for _, f := range []string{
		"global/namespaces/imp.namespace.hcl",
		"global/quotas/small.quota.hcl",
		"global/admission-policies/no-latest.admission.hcl",
		"global/object-kinds/widget-example-com.kind.hcl",
		"namespaces/imp/objects/widget-1.object.hcl",
		"namespaces/imp/services/billing.external.hcl",
	} {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f)))
		if err != nil {
			t.Fatalf("import wrote no %s:\n%s", f, out)
		}
		t.Logf("%s:\n%s", f, data)
	}
	if strings.Contains(out, "rigger.norca.io") || strings.Contains(out, "norca.io/") {
		t.Errorf("import touched a kind of Norca:\n%s", out)
	}

	if out, err := tree("validate"); err != nil {
		t.Fatalf("validate: %v\n%s", err, out)
	}
	if out, err := tree("apply", "--yes"); err != nil {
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
}
