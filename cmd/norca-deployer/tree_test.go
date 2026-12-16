// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The tree commands are in the help and run without any switch in the
// environment.
func TestTreeCommandIsListed(t *testing.T) {
	code, stdout, stderr := execute(t, "workbook")
	if code != exitOK || !strings.Contains(stdout, "applied as Rigger stacks") || stderr != "" {
		t.Fatalf("workbook = %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	_, help, _ := execute(t, "--help")
	if !strings.Contains(help, "\n  workbook ") {
		t.Fatalf("workbook is not listed in the help:\n%s", help)
	}
}

// tree build writes the stacks of a tree to a directory; the resolved value
// of a secret item is not among the files.
func TestTreeBuildCommand(t *testing.T) {
	t.Setenv("APP_DB_PASSWORD", "s3cret")

	dir := t.TempDir()
	files := map[string]string{
		"workbook.hcl":                          "workbook {\n  name    = \"acme\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n",
		"cluster/namespaces/apps.namespace.hcl": "namespace \"apps\" {}\n",
		"namespaces/apps/jobs/api.norca.hcl":    "job \"api\" {}\n",
		"namespaces/apps/secrets/api/db.hcl":    "items = {\n  password = \"!env:APP_DB_PASSWORD\"\n}\n",
	}
	for name, content := range files {
		p := filepath.Join(dir, "workbook", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	out := filepath.Join(dir, "out")

	code, stdout, stderr := execute(t, "workbook", "build", "-d", filepath.Join(dir, "workbook"), "--region", "eu-1", "--out", out, "--values-env", "APP_*")
	if code != exitOK || !strings.Contains(stdout, "workbook-ns-apps: 5 files") {
		t.Fatalf("workbook build = %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	for _, name := range []string{"workbook-cluster/stack.hcl", "workbook-ns-apps/stack.hcl", "workbook-ns-apps/modules/workbook-apps/api.norca.hcl", "workbook-ns-apps/secrets.hcl", "workbook-ns-apps/variables.hcl"} {
		data, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "s3cret") {
			t.Fatalf("%s holds the secret value", name)
		}
	}

	// Without --values-env the variable is not read.
	code, _, stderr = execute(t, "workbook", "build", "-d", filepath.Join(dir, "workbook"), "--region", "eu-1", "--out", out)
	if code != exitError || !strings.Contains(stderr, "not allowed") {
		t.Fatalf("workbook build without --values-env = %d, stderr %q", code, stderr)
	}
}

// workbook watch refuses a --region that is not the region of the watched
// binding: every region is its own cluster, and the endpoint of one region
// never serves a binding of another.
func TestTreeWatchRefusesTheEndpointOfAnotherRegion(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "norca-workbook.hcl")
	data := "region \"eu-1\" {\n  address = \"http://127.0.0.1:1\"\n}\n\n" +
		"region \"us-1\" {\n  address = \"http://127.0.0.1:2\"\n}\n\n" +
		"watch {\n  binding \"platform\" {\n    region = \"eu-1\"\n\n" +
		"    forgejo {\n      url    = \"https://git.example.com/acme/platform.git\"\n      branch = \"main\"\n    }\n  }\n}\n"
	if err := os.WriteFile(cfg, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	// A watcher that took the flag would serve until stopped: the refusal
	// comes at the start, or the test fails at its deadline.
	type result struct {
		code   int
		stderr string
	}
	done := make(chan result, 1)
	go func() {
		code, _, stderr := execute(t, "workbook", "watch", "--config", cfg, "--region", "us-1")
		done <- result{code, stderr}
	}()
	var code int
	var stderr string
	select {
	case r := <-done:
		code, stderr = r.code, r.stderr
	case <-time.After(30 * time.Second):
		t.Fatal("workbook watch took --region us-1 for the binding of eu-1 and runs")
	}
	want := "--region us-1: the binding platform is of the region eu-1: every region is its own cluster; " +
		"watch it with the region block of eu-1"
	if code != exitUsage || !strings.Contains(stderr, want) {
		t.Fatalf("workbook watch = %d, stderr %q, want %q", code, stderr, want)
	}
}
