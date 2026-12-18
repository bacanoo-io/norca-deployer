// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/mtls/linkca"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// pki rotate-link-root prepares the next link root in ca_dir, refuses a
// second one, and with --immediately replaces the root and says what that
// cuts.
func TestPkiRotateLinkRoot(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", "")
	plan := filepath.Join(dir, "plan.yaml")
	yaml := "metadata: {name: prod, region: eu}\nrelease: {version: v0.2.0}\nsecurity:\n" +
		"  region_links: {ca: AUTO_GENERATE, ca_dir: link-ca, activation_delay: 48h}\n" +
		"inventory:\n  masters:\n    - {host: 10.0.0.1, hostname: s1}\n"
	if err := os.WriteFile(plan, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	code, _, stderr := execute(t, "pki", "rotate-link-root", "-c", plan)
	if code != exitError || !strings.Contains(stderr, "no link root to rotate") {
		t.Fatalf("without a root: exit %d, stderr %q", code, stderr)
	}

	caDir := filepath.Join(dir, "link-ca")
	certPEM, keyPEM, err := linkca.CreateRoot(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(caDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(caDir, config.LinkRootCertFile), certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(caDir, config.LinkRootKeyFile), keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	oldRoot, err := linkca.RootFingerprint(certPEM)
	if err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := execute(t, "pki", "rotate-link-root", "-c", plan)
	if code != exitOK {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	for _, want := range []string{"Next link root prepared", "Commit ca_dir", config.LinkNextRootCertFile, "UNENCRYPTED"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout has no %q:\n%s", want, stdout)
		}
	}
	if code, _, stderr = execute(t, "pki", "rotate-link-root", "-c", plan); code != exitError || !strings.Contains(stderr, "prepared already") {
		t.Fatalf("a second rotation: exit %d, stderr %q", code, stderr)
	}

	code, stdout, stderr = execute(t, "pki", "rotate-link-root", "-c", plan, "--immediately")
	if code != exitOK {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	for _, want := range []string{"Link root replaced at once", "replaced: " + oldRoot, "fail"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout has no %q:\n%s", want, stdout)
		}
	}
	if _, err := os.Stat(filepath.Join(caDir, config.LinkNextRootCertFile)); err == nil {
		t.Fatal("the next root is still there")
	}
}
