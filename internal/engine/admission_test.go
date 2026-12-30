// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	pki "github.com/bacanoo-io/norca-pki"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const admissionPlan = `
metadata: {name: prod, region: eu, datacenter: dc1}
release: {version: v0.2.0}
admission:
  webhooks:
    - name: policy
      url: https://policy.internal:8443/review
      ca_file: certs/policy-ca.pem
      cert_file: certs/norca.pem
      key_file: certs/norca-key.pem
    - name: plain
      url: http://plain.internal/review
inventory:
  masters:
    - {host: 10.0.0.1, hostname: m1}
`

// admissionFixture writes the files of admissionPlan next to the plan and
// returns the plan, the CA and the client key pair.
func admissionFixture(t *testing.T, encryptKey bool) (*config.DeploymentPlan, *state.Store, *pki.CertificateAuthority, *pki.CertificateAuthority) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "certs"), 0o700); err != nil {
		t.Fatal(err)
	}
	ca, err := pki.NewCA("policy", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	client, err := pki.NewCA("norca", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	vault := testVault(t)
	key := string(client.KeyPEM)
	if encryptKey {
		if key, err = vault.Encrypt(key); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range map[string]string{
		"certs/policy-ca.pem": string(ca.CertPEM), "certs/norca.pem": string(client.CertPEM),
		"certs/norca-key.pem": key, "plan.yaml": admissionPlan,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	plan := loadPlanFile(t, filepath.Join(dir, "plan.yaml"))
	store, err := state.Open(plan, vault)
	if err != nil {
		t.Fatal(err)
	}
	return plan, store, ca, client
}

// The files are read on the deployer machine, the key decrypted, and
// written into the TLS directory of a server under the names norca.hcl
// gives; a file of a webhook the plan no longer has is removed.
func TestAdmissionFiles(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		plan, store, ca, client := admissionFixture(t, encrypted)
		files, err := resolveAdmissionFiles(plan, store)
		if err != nil {
			t.Fatal(err)
		}
		m := &plan.Inventory.Masters[0]
		paths := storage.ResolveNodePaths(m, plan)
		conn := connector.NewFakeConnector()
		changed, err := syncAdmissionFiles(conn, paths, files)
		if err != nil || !changed {
			t.Fatalf("sync: changed %v, %v", changed, err)
		}
		tls := paths.TLSDir
		for name, want := range map[string]struct {
			data []byte
			mode os.FileMode
		}{
			"admission-policy-ca.pem":  {ca.CertPEM, 0o644},
			"admission-policy.pem":     {client.CertPEM, 0o644},
			"admission-policy-key.pem": {client.KeyPEM, 0o600},
		} {
			p := tls + "/" + name
			if strings.TrimSpace(string(conn.Files[p])) != strings.TrimSpace(string(want.data)) || conn.Modes[p] != want.mode {
				t.Errorf("encrypted %v: %s = %04o %q", encrypted, p, conn.Modes[p], conn.Files[p])
			}
		}
		// The paths of the files are the ones norca.hcl names.
		hcl := generateFor(plan, m, true)
		for _, f := range files {
			if !strings.Contains(hcl, `"`+tls+"/"+f.name+`"`) {
				t.Errorf("norca.hcl does not name %s:\n%s", f.name, hcl)
			}
		}
		cleanup := conn.Commands[len(conn.Commands)-1]
		for _, f := range files {
			if !strings.Contains(cleanup, "'"+f.name+"'") {
				t.Errorf("the cleanup removes %s: %s", f.name, cleanup)
			}
		}
		// Unchanged files are not written again.
		if changed, err := syncAdmissionFiles(conn, paths, files); err != nil || changed {
			t.Errorf("second sync: changed %v, %v", changed, err)
		}
	}
}

func TestAdmissionFilesErrors(t *testing.T) {
	for want, mutate := range map[string]func(dir string, w *config.AdmissionWebhook){
		"ca_file: open": func(_ string, w *config.AdmissionWebhook) { w.CAFile = "missing.pem" },
		"PRIVATE KEY block; only certificates belong there": func(_ string, w *config.AdmissionWebhook) {
			w.CertFile = w.KeyFile
		},
		"holds no PEM certificate": func(dir string, w *config.AdmissionWebhook) {
			if err := os.WriteFile(filepath.Join(dir, "certs", "empty.pem"), []byte("nothing\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			w.CAFile = "certs/empty.pem"
		},
		"key_file ": func(_ string, w *config.AdmissionWebhook) { w.KeyFile = "certs/missing-key.pem" },
		"cert_file and key_file are not a certificate and its key": func(_ string, w *config.AdmissionWebhook) {
			w.CertFile = w.CAFile
		},
	} {
		plan, store, _, _ := admissionFixture(t, false)
		mutate(plan.ResolveLocalPath("."), &plan.Admission.Webhooks[0])
		_, err := resolveAdmissionFiles(plan, store)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.HasPrefix(err.Error(), "admission.webhooks[policy]: ") {
			t.Errorf("got %v, want an error with %q", err, want)
		}
	}
	// An encrypted key without the master key.
	plan, _, _, _ := admissionFixture(t, true)
	store, err := state.Open(plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resolveAdmissionFiles(plan, store); err == nil || !strings.Contains(err.Error(), "no master key") {
		t.Errorf("an encrypted key without the master key: %v", err)
	}
}

// The cleanup keeps the files of the plan and removes every other
// admission file, on Linux and Windows.
func TestAdmissionCleanupCommand(t *testing.T) {
	linux := &storage.ResolvedPaths{Platform: "linux", TLSDir: "/etc/norca.d/tls"}
	if got := tlsCleanupCommand(linux, admissionFiles, nil); got != "rm -f '/etc/norca.d/tls'/admission-*.pem" {
		t.Errorf("linux, nothing kept: %s", got)
	}
	got := tlsCleanupCommand(linux, admissionFiles, []string{"admission-b.pem", "admission-a-ca.pem"})
	if !strings.Contains(got, `case "${f##*/}" in 'admission-a-ca.pem'|'admission-b.pem') ;; *) rm -f "$f" ;; esac`) {
		t.Errorf("linux: %s", got)
	}
	windows := &storage.ResolvedPaths{Platform: "windows", TLSDir: `C:\norca\tls`}
	got = tlsCleanupCommand(windows, admissionFiles, []string{"admission-a.pem"})
	if !strings.Contains(got, `Get-ChildItem -LiteralPath 'C:\norca\tls' -Filter 'admission-*.pem'`) ||
		!strings.Contains(got, "@('admission-a.pem') -notcontains $_.Name") {
		t.Errorf("windows: %s", got)
	}
	if got := tlsCleanupCommand(windows, admissionFiles, nil); !strings.Contains(got, "@() -notcontains") {
		t.Errorf("windows, nothing kept: %s", got)
	}
	// The uninstall removes them too.
	if !strings.Contains(linuxUninstallScript(linux, true, "", nil), "'/etc/norca.d/tls'/admission-*.pem") {
		t.Error("the Linux uninstall leaves the admission files")
	}
}
