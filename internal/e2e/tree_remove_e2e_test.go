// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package e2e

import (
	"bytes"
	"cmp"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestRemoveNamespace removes a namespace from a tree: its file in cluster/
// and its directory below namespaces/ go, and tree apply --prune
// --prune-data uninstalls the stack of the directory first and then has
// workbook-cluster delete the namespace, which the servers allow once the
// stack's releases are gone (its ended operations go with the namespace).
// NORCA_E2E_WORKBOOK=1, NORCA_ADDR.
func TestRemoveNamespace(t *testing.T) {
	if os.Getenv("NORCA_E2E_WORKBOOK") == "" {
		t.Skip("NORCA_E2E_WORKBOOK is not set")
	}
	n := &norca{t: t, addr: cmp.Or(os.Getenv("NORCA_ADDR"), "http://127.0.0.1:4646")}
	if code, body := n.do(http.MethodGet, "/v1/agent/self", nil); code != http.StatusOK {
		t.Fatalf("the agent at %s: %d %s", n.addr, code, body)
	}
	bin := buildDeployer(t)

	root := t.TempDir()
	write := func(name, body string) {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	variable := func(name, path string) string {
		return fmt.Sprintf("variable %q {\n  path = %q\n\n  items {\n    level = \"info\"\n  }\n}\n", name, path)
	}
	write("workbook.hcl", "workbook {\n  name    = \"remove\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n")
	write("cluster/namespaces/keep.namespace.hcl", "namespace \"keep\" {}\n")
	write("cluster/namespaces/gone.namespace.hcl", "namespace \"gone\" {}\n")
	write("namespaces/keep/variables/a.var.hcl", variable("a", "app/a"))
	write("namespaces/gone/variables/b.var.hcl", variable("b", "app/b"))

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

	if out, err := tree("apply", "--yes"); err != nil {
		t.Fatalf("apply: %v\n%s", err, out)
	}
	if !n.exists("/v1/namespace/gone") || !n.exists("/v1/var/app/b?namespace=gone") {
		t.Fatal("the namespace gone or its Variable was not created")
	}

	// The namespace goes from the tree.
	if err := os.Remove(filepath.Join(root, "cluster/namespaces/gone.namespace.hcl")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "namespaces/gone")); err != nil {
		t.Fatal(err)
	}

	// The plan names the stack of the directory before workbook-cluster.
	out, err := tree("plan")
	if err != nil && !strings.Contains(err.Error(), "exit status") {
		t.Fatalf("plan: %v\n%s", err, out)
	}
	orphan, cluster := strings.Index(out, "workbook-ns-gone"), strings.Index(out, "workbook-cluster")
	if orphan < 0 || cluster < 0 || orphan > cluster {
		t.Fatalf("the plan does not uninstall workbook-ns-gone before workbook-cluster:\n%s", out)
	}

	if out, err := tree("apply", "--yes", "--prune", "--prune-data"); err != nil {
		t.Fatalf("apply --prune: %v\n%s", err, tail(out))
	}
	if n.exists("/v1/namespace/gone") {
		t.Fatal("the namespace gone is still there")
	}
	if !n.exists("/v1/namespace/keep") || !n.exists("/v1/var/app/a?namespace=keep") {
		t.Fatal("the namespace keep or its Variable went too")
	}
	if out, err := tree("plan", "--detailed-exitcode"); err != nil {
		t.Fatalf("the workbook is not in sync after the removal: %v\n%s", err, tail(out))
	}
}
