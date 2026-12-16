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
	"time"
)

// TestLargeNamespace measures the size of a namespace release (design
// G18) against a running agent: one namespace with many jobs is planned,
// and one with many Variables is planned and applied, with tree plan and
// tree apply of the binary. The timings and the size of the stack are
// logged (-v). A release takes at most 256 resources (Norca
// structs.MaxReleaseResources): a namespace of more objects is refused
// before anything is sent. NORCA_E2E_WORKBOOK=1, NORCA_ADDR; NORCA_E2E_JOBS
// and NORCA_E2E_VARIABLES set the sizes (default 250 each).
func TestLargeNamespace(t *testing.T) {
	if os.Getenv("NORCA_E2E_WORKBOOK") == "" {
		t.Skip("NORCA_E2E_WORKBOOK is not set")
	}
	n := &norca{t: t, addr: cmp.Or(os.Getenv("NORCA_ADDR"), "http://127.0.0.1:4646")}
	if code, body := n.do(http.MethodGet, "/v1/agent/self", nil); code != http.StatusOK {
		t.Fatalf("the agent at %s: %d %s", n.addr, code, body)
	}
	jobs := envInt(t, "NORCA_E2E_JOBS", 250)
	variables := envInt(t, "NORCA_E2E_VARIABLES", 250)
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
	write("workbook.hcl", "workbook {\n  name    = \"large\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n")
	write("cluster/namespaces/bigjobs.namespace.hcl", "namespace \"bigjobs\" {}\n")
	write("cluster/namespaces/bigvars.namespace.hcl", "namespace \"bigvars\" {}\n")
	size := 0
	for j := range jobs {
		body := fmt.Sprintf("job \"job%04d\" {\n  type        = \"service\"\n  datacenters = [\"*\"]\n\n  group \"g\" {\n    task \"t\" {\n      driver = \"raw_exec\"\n\n      config {\n        command = \"/bin/sleep\"\n        args    = [\"3600\"]\n      }\n\n      resources {\n        cpu    = 10\n        memory = 16\n      }\n    }\n  }\n}\n", j)
		size += len(body)
		write(fmt.Sprintf("namespaces/bigjobs/jobs/job%04d.norca.hcl", j), body)
	}
	t.Logf("workbook-ns-bigjobs: %d jobs, %d bytes of job files", jobs, size)
	size = 0
	for v := range variables {
		body := fmt.Sprintf("variable \"v%04d\" {\n  path = \"app/v%04d\"\n\n  items {\n    level = \"info\"\n    value = \"%s\"\n  }\n}\n", v, v, strings.Repeat("x", 64))
		size += len(body)
		write(fmt.Sprintf("namespaces/bigvars/variables/v%04d.var.hcl", v), body)
	}
	t.Logf("workbook-ns-bigvars: %d Variables, %d bytes of Variable files", variables, size)

	config := filepath.Join(t.TempDir(), "norca-workbook.hcl")
	if err := os.WriteFile(config, []byte(fmt.Sprintf("region \"global\" {\n  address = %q\n}\n\nlimits {\n  max_changes = 100000\n}\n", n.addr)), 0o600); err != nil {
		t.Fatal(err)
	}
	tree := func(args ...string) (string, time.Duration, error) {
		t.Helper()
		cmd := exec.Command(bin, append([]string{"workbook"}, append(args, "-d", root, "--config", config)...)...) //nolint:gosec // the binary the test built
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		start := time.Now()
		err := cmd.Run()
		return out.String(), time.Since(start), err
	}

	// The releases go at the end: the next test of the agent has a tree
	// whose workbook-cluster would otherwise find these namespaces to delete.
	t.Cleanup(func() {
		// The tree builds again for the destroy: the objects over the limit
		// go first.
		for v := variables; v < 257; v++ {
			_ = os.Remove(filepath.Join(root, fmt.Sprintf("namespaces/bigvars/variables/v%04d.var.hcl", v)))
		}
		for _, stack := range []string{"workbook-ns-bigvars", "workbook-cluster"} {
			if out, _, err := tree("destroy", "--stack", stack, "--yes"); err != nil {
				t.Logf("destroy %s: %v\n%s", stack, err, tail(out))
				// What keeps a namespace: the objects of Rigger left in it.
				for _, kind := range []string{"Release", "ReleaseRevision", "Operation"} {
					code, body := n.do(http.MethodGet, "/v1/objects/rigger.norca.io/"+kind+"?namespace=bigvars", nil)
					t.Logf("rigger.norca.io/%s in bigvars: %d %.300s", kind, code, body)
				}
			}
		}
	})

	// The namespaces first, then the plans of the two big stacks.
	if out, took, err := tree("apply", "--yes", "--stack", "workbook-cluster"); err != nil {
		t.Fatalf("workbook-cluster: %v\n%s", err, out)
	} else {
		t.Logf("apply workbook-cluster: %s", took.Round(time.Millisecond))
	}
	out, took, err := tree("plan", "--stack", "workbook-ns-bigjobs")
	if err != nil && !strings.Contains(err.Error(), "exit status 2") {
		t.Fatalf("plan workbook-ns-bigjobs: %v\n%s", err, tail(out))
	}
	t.Logf("plan workbook-ns-bigjobs (%d jobs): %s\n%s", jobs, took.Round(time.Millisecond), tail(out))

	out, took, err = tree("plan", "--stack", "workbook-ns-bigvars")
	if err != nil && !strings.Contains(err.Error(), "exit status 2") {
		t.Fatalf("plan workbook-ns-bigvars: %v\n%s", err, tail(out))
	}
	t.Logf("plan workbook-ns-bigvars (%d Variables): %s", variables, took.Round(time.Millisecond))

	out, took, err = tree("apply", "--yes", "--stack", "workbook-ns-bigvars")
	if err != nil {
		t.Fatalf("apply workbook-ns-bigvars: %v\n%s", err, tail(out))
	}
	t.Logf("apply workbook-ns-bigvars (%d Variables): %s", variables, took.Round(time.Millisecond))

	out, took, err = tree("plan", "--stack", "workbook-ns-bigvars", "--detailed-exitcode")
	if err != nil {
		t.Fatalf("re-plan workbook-ns-bigvars is not in sync: %v\n%s", err, tail(out))
	}
	t.Logf("re-plan workbook-ns-bigvars, in sync: %s", took.Round(time.Millisecond))

	// One object over the limit of a release: refused before anything is
	// sent.
	for v := variables; v < 257; v++ {
		write(fmt.Sprintf("namespaces/bigvars/variables/v%04d.var.hcl", v), fmt.Sprintf("variable \"v%04d\" {\n  path = \"app/v%04d\"\n\n  items {\n    level = \"info\"\n  }\n}\n", v, v))
	}
	out, _, err = tree("plan", "--stack", "workbook-ns-bigvars")
	if err == nil || !strings.Contains(out, "can hold at most 256") {
		t.Fatalf("257 objects: %v\n%s", err, tail(out))
	}
}

func envInt(t *testing.T, name string, def int) int {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	var n int
	if _, err := fmt.Sscan(v, &n); err != nil || n <= 0 {
		t.Fatalf("%s=%q", name, v)
	}
	return n
}

// tail is the last lines of a command's output.
func tail(out string) string {
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) > 12 {
		lines = lines[len(lines)-12:]
	}
	return strings.Join(lines, "\n")
}
