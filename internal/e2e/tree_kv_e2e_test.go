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

// TestKV applies the keys of kv/ to the built-in Consul KV of a running
// agent (the variables backend of a dev agent without a system bus, or the
// bus when it runs one): a sync key, a create-only key and an inline entry
// are written; the next plan has nothing to do; a sync key changed by hand
// is drift that the next apply restores, a create-only key changed by hand
// is no drift; a removed key is deleted only with --prune-data; and import
// --kind kv-entry writes the keys no release owns. NORCA_E2E_WORKBOOK=1,
// NORCA_ADDR, NORCA_TOKEN (optional).
func TestKV(t *testing.T) {
	if os.Getenv("NORCA_E2E_WORKBOOK") == "" {
		t.Skip("NORCA_E2E_WORKBOOK is not set")
	}

	n := &norca{t: t, addr: cmp.Or(os.Getenv("NORCA_ADDR"), "http://127.0.0.1:4646"), token: os.Getenv("NORCA_TOKEN")}
	if code, body := n.do(http.MethodGet, "/v1/agent/self", nil); code != http.StatusOK {
		t.Fatalf("the agent at %s: %d %s", n.addr, code, body)
	}

	type kvList struct {
		Backend string
		Entries []struct {
			Key   string
			Value []byte
			Flags uint64
		}
	}

	read := func() (string, map[string]string) {
		t.Helper()

		code, body := n.do(http.MethodGet, "/v1/consul-kv?namespace=default&path=consul/kv&backend="+
			cmp.Or(os.Getenv("NORCA_E2E_KV_BACKEND"), "auto"), nil)
		if code != http.StatusOK {
			t.Fatalf("GET /v1/consul-kv: %d %s", code, body)
		}

		var l kvList
		if err := json.Unmarshal(body, &l); err != nil {
			t.Fatal(err)
		}

		out := map[string]string{}
		for _, e := range l.Entries {
			out[e.Key] = string(e.Value)
		}

		return l.Backend, out
	}

	bin := buildDeployer(t)
	root := t.TempDir()
	write := func(name, data string) {
		t.Helper()

		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("workbook.hcl", "workbook {\n  name    = \"kv\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n")
	// NORCA_E2E_KV_BACKEND names the backend (default auto: the bus of a
	// dev agent); the drift and the import need variables.
	backendLine := ""
	if b := os.Getenv("NORCA_E2E_KV_BACKEND"); b != "" {
		backendLine = "backend = \"" + b + "\"\n\n"
	}

	write("kv/_kv.hcl", backendLine+"prefix \"app/\" {}\n\nprefix \"seed/\" {\n  mode = \"create-only\"\n}\n\nentry \"app/inline\" {\n  value = \"one line\"\n}\n")
	write("kv/app/limit", "10\n")
	write("kv/app/config.json", "{\"host\": \"db\", \"tmpl\": \"${name}\"}\n")
	write("kv/seed/mode", "dark\n")

	config := filepath.Join(t.TempDir(), "norca-workbook.hcl")
	if err := os.WriteFile(config, []byte(fmt.Sprintf("region \"global\" {\n  address   = %q\n  token_env = \"NORCA_TOKEN\"\n}\n", n.addr)), 0o600); err != nil {
		t.Fatal(err)
	}

	run := func(dir string, args ...string) (string, error) {
		t.Helper()

		cmd := exec.Command(bin, append([]string{"workbook"}, append(args, "-d", dir, "--config", config)...)...) //nolint:gosec // the binary the test built

		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		err := cmd.Run()

		return out.String(), err
	}

	if out, err := run(root, "apply", "--yes"); err != nil {
		t.Fatalf("apply: %v\n%s", err, tail(out))
	}

	backend, kv := read()
	t.Logf("backend %s", backend)

	for key, want := range map[string]string{
		"app/limit": "10", "app/config.json": "{\"host\": \"db\", \"tmpl\": \"${name}\"}", "app/inline": "one line", "seed/mode": "dark",
	} {
		if kv[key] != want {
			t.Errorf("%s = %q, want %q", key, kv[key], want)
		}
	}

	if out, err := run(root, "plan", "--detailed-exitcode"); err != nil {
		t.Fatalf("the plan after the apply has changes: %v\n%s", err, out)
	}

	// A key changed by hand: on variables through its Variable; the bus
	// has no write of the servers' HTTP API.
	if backend == "variables" {
		put := func(key, value string) {
			t.Helper()

			code, body := n.do(http.MethodPut, "/v1/var/consul/kv/"+key+"?namespace=default", map[string]any{
				"Namespace": "default", "Path": "consul/kv/" + key, "Items": map[string]string{"value": value},
			})
			if code != http.StatusOK {
				t.Fatalf("PUT the Variable of %s: %d %s", key, code, body)
			}
		}

		put("seed/mode", "light")

		if out, err := run(root, "diff", "--detailed-exitcode"); err != nil {
			t.Fatalf("a create-only key changed by hand is drift: %v\n%s", err, out)
		}

		put("app/limit", "99")

		out, err := run(root, "diff", "--detailed-exitcode")
		if err == nil || !strings.Contains(out, "kv-entry") {
			t.Fatalf("a sync key changed by hand is no drift: %v\n%s", err, out)
		}

		// The files did not change: only --full sends the stack, whose
		// apply sets the drifted key back.
		if out, err := run(root, "apply", "--yes", "--full"); err != nil {
			t.Fatalf("apply after the drift: %v\n%s", err, tail(out))
		}

		if _, kv := read(); kv["app/limit"] != "10" || kv["seed/mode"] != "light" {
			t.Fatalf("after the apply: limit %q, mode %q", kv["app/limit"], kv["seed/mode"])
		}

		// A key nobody owns, for the import below.
		put("other/flag", "yes")
	}

	// A removed key is deleted only with --prune-data.
	if err := os.Remove(filepath.Join(root, "kv", "app", "limit")); err != nil {
		t.Fatal(err)
	}

	for _, flags := range [][]string{nil, {"--prune"}} {
		want := "needs --prune"
		if len(flags) > 0 {
			want = "needs --prune-data"
		}

		out, err := run(root, append([]string{"apply", "--yes"}, flags...)...)
		if err == nil || !strings.Contains(out, want) {
			t.Fatalf("the delete of a key with %v: %v\n%s", flags, err, out)
		}
	}

	if _, kv := read(); kv["app/limit"] != "10" {
		t.Fatal("a blocked apply deleted the key")
	}

	if out, err := run(root, "apply", "--yes", "--prune", "--prune-data"); err != nil {
		t.Fatalf("apply --prune-data: %v\n%s", err, tail(out))
	}

	if _, kv := read(); kv["app/limit"] != "" || kv["app/inline"] != "one line" {
		t.Fatalf("after the prune: %v", kv)
	}

	if backend != "variables" {
		return
	}

	// Import writes the keys no release owns.
	imported := t.TempDir()
	if err := os.WriteFile(filepath.Join(imported, "workbook.hcl"), []byte("workbook {\n  name    = \"kvimport\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if out, err := run(imported, "import", "--kind", "kv-entry", "--kv-backend", "variables"); err != nil {
		t.Fatalf("import: %v\n%s", err, out)
	}

	data, err := os.ReadFile(filepath.Join(imported, "kv", "other", "flag"))
	if err != nil || string(data) != "yes\n" {
		t.Fatalf("the imported key: %q %v", data, err)
	}

	if _, err := os.Stat(filepath.Join(imported, "kv", "app", "inline")); err == nil {
		t.Fatal("import wrote a key a release owns")
	}

	if out, err := run(imported, "validate"); err != nil {
		t.Fatalf("validate of the import: %v\n%s", err, out)
	}
}
