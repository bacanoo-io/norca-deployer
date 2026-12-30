// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/engine"
)

const sendPlan = rotatePlan + `security:
  tls_enabled: true
  pki:
    ca_copies:
      - {name: monitoring, address: 127.0.0.4, path: /etc/norca-ca.pem, connection: {ssh_user: ops, ssh_password: x, ssh_port: 1}}
`

func TestPkiSendCA(t *testing.T) {
	text := strings.Replace(sendPlan, "security: {tls_enabled: true}\n", "", 1)
	dir, plan := rotateDir(t, text)
	key := filepath.Join(dir, "certs", "norca-ca-key.pem")
	if err := os.WriteFile(key, []byte("no key"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A look needs no key. Nobody answers, which is something for a person and no error.
	code, stdout, stderr := execute(t, "pki", "send-ca", "-c", plan, "--show")
	if code != exitChanges || strings.Contains(stderr, "[ERROR]") {
		t.Fatalf("show: exit %d, %q, %q", code, stdout, stderr)
	}
	wantText(t, "stdout", stdout, `The nodes trust:`, `"prod Root CA", SHA-256`, "[WARN] monitoring (127.0.0.4:/etc/norca-ca.pem): connection error",
		"1 of 1 machines do not have the CA")
	wantText(t, "stderr", stderr, "[WARN] no server of the plan says which CA it has", "an old copy")

	writeCA(t, filepath.Join(dir, "certs", "norca-ca"), "prod")
	code, _, stderr = execute(t, "pki", "send-ca", "-c", plan)
	if code != exitError || !strings.Contains(stderr, "no server of the plan says") || !strings.Contains(stderr, "nothing was sent") {
		t.Errorf("exit %d, %q", code, stderr)
	}
}

func TestPkiSendCA_Usage(t *testing.T) {
	_, plan := rotateDir(t, rotatePlan)
	for name, tt := range map[string]struct {
		args []string
		code int
		want string
	}{
		"no machine":        {nil, exitError, "security.pki.ca_copies"},
		"no machine, shown": {[]string{"--show"}, exitError, "security.pki.ca_copies"},
		"a broken target":   {[]string{"--to", "host"}, exitUsage, "[user@]host[:port]:/path"},
		"a node":            {[]string{"--to", "ops@127.0.0.1:/ca.pem"}, exitError, "is the node s1 of the plan"},
		"an argument":       {[]string{"x"}, exitUsage, "unknown command"},
	} {
		if code, _, stderr := execute(t, append([]string{"pki", "send-ca", "-c", plan}, tt.args...)...); code != tt.code || !strings.Contains(stderr, tt.want) {
			t.Errorf("%s: exit %d, %q, want %d and %q", name, code, stderr, tt.code, tt.want)
		}
	}
}

func TestPrintCACopies(t *testing.T) {
	var b strings.Builder
	printCACopies(&b, &engine.CACopies{CAs: []string{"one", "two"}, Step: "trust", Machines: []engine.CACopy{
		{Machine: "a", State: engine.CACopyHas, Notes: []string{"2 others"}}, {Machine: "b", State: engine.CACopyBehind, Detail: "it lacks one"},
	}})
	want := "The nodes trust (step \"trust\" of the rotation):\n  one\n  two\n[OK] a has the CA\n     2 others\n[WARN] b is behind: it lacks one\n" +
		"1 of 2 machines do not have the CA of the nodes. `norca-deployer pki send-ca` gives it to those that can be reached.\n"
	if b.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", b.String(), want)
	}
}
