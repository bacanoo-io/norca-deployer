// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

func loadPlan(t *testing.T, yaml string) *config.DeploymentPlan {
	t.Helper()
	path := filepath.Join(t.TempDir(), "plan.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	plan, err := config.LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

const spiffePlan = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
security:
  tls_enabled: true
  pki:
    spiffe: {enabled: true, trust_domain: prod.example}
inventory:
  masters:
    - host: 10.0.0.1
      hostname: s1
  clients:
    - host: 10.0.0.2
      hostname: w1
`

func certSPIFFE(t *testing.T, data []byte) []string {
	t.Helper()
	block, _ := pem.Decode(data)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return pki.SPIFFEIDs(cert)
}

func TestNodeCertificatesCarrySPIFFEIDs(t *testing.T) {
	plan := loadPlan(t, spiffePlan)
	r := storeRunner(plan, nil)
	if err := r.initPKI(); err != nil {
		t.Fatal(err)
	}
	if got := pki.SPIFFEIDs(r.ca.Certificate); len(got) != 1 || got[0] != "spiffe://prod.example" {
		t.Fatalf("new CA SPIFFE IDs = %v", got)
	}

	for i, want := range map[int]string{0: "spiffe://prod.example/norca/eu/server/s1", 1: "spiffe://prod.example/norca/eu/client/w1"} {
		var node *config.NodeConfig
		isMaster := i == 0
		if isMaster {
			node = &plan.Inventory.Masters[0]
		} else {
			node = &plan.Inventory.Clients[0]
		}
		conn := connector.NewFakeConnector()
		tg := &target{node: node, isMaster: isMaster, paths: storage.ResolveNodePaths(node, plan), conn: conn}
		changed, err := r.provisionCertificates(tg)
		if err != nil || !changed {
			t.Fatalf("first issue: changed=%t err=%v", changed, err)
		}
		name := "client.pem"
		if isMaster {
			name = "server.pem"
		}
		if got := certSPIFFE(t, conn.Files["/etc/norca.d/tls/"+name]); len(got) != 1 || got[0] != want {
			t.Fatalf("%s SPIFFE IDs = %v, want %s", name, got, want)
		}
		// Unchanged: the certificate is reused, the agent not restarted.
		if changed, err := r.provisionCertificates(tg); err != nil || changed {
			t.Fatalf("second run: changed=%t err=%v", changed, err)
		}
		// Another trust domain re-issues it.
		r.trustDomain, _ = pki.TrustDomain("other.example")
		if changed, _ := r.provisionCertificates(tg); !changed {
			t.Fatal("trust domain change did not re-issue the certificate")
		}
		r.trustDomain, _ = pki.TrustDomain("prod.example")
	}
}

func TestIssueIntermediate(t *testing.T) {
	plan := loadPlan(t, spiffePlan)
	if _, err := IssueIntermediate(plan, IntermediateOptions{Name: "mesh", Years: 5, MaxPathLen: 1}); err == nil ||
		!strings.Contains(err.Error(), "run apply first") {
		t.Fatalf("expected a missing CA error, got %v", err)
	}
	if err := storeRunner(plan, nil).initPKI(); err != nil {
		t.Fatal(err)
	}
	files, err := IssueIntermediate(plan, IntermediateOptions{Name: "mesh", Years: 5, MaxPathLen: 1})
	if err != nil {
		t.Fatal(err)
	}
	chain, _ := os.ReadFile(files[2])
	if strings.Count(string(chain), "BEGIN CERTIFICATE") != 2 {
		t.Fatalf("chain must hold the intermediate and the root:\n%s", chain)
	}
	inter, _ := os.ReadFile(files[0])
	if got := certSPIFFE(t, inter); len(got) != 1 || got[0] != "spiffe://prod.example" {
		t.Fatalf("intermediate SPIFFE IDs = %v", got)
	}
	if info, _ := os.Stat(files[1]); info.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		t.Fatalf("key mode %v", info.Mode())
	}
	if _, err := IssueIntermediate(plan, IntermediateOptions{Name: "mesh", Years: 5, MaxPathLen: 1}); err == nil {
		t.Fatal("an existing intermediate was replaced without --force")
	}
	if _, err := IssueIntermediate(plan, IntermediateOptions{Name: "Mesh CA", Years: 5}); err == nil {
		t.Fatal("invalid name accepted")
	}
}

// An intermediate CA cannot outlive the CA that signs it (review 2026-11-28
// S8.1: --years 5 under a CA of one year gave 5 years).
func TestIssueIntermediateBeyondTheCA(t *testing.T) {
	plan := loadPlan(t, spiffePlan)
	certPath, keyPath := writeCAFiles(t, t.TempDir(), 1)
	plan.Security.PKI.CACertPath, plan.Security.PKI.CAKeyPath = certPath, keyPath

	files, err := IssueIntermediate(plan, IntermediateOptions{Name: "mesh", Years: 5, MaxPathLen: 1})
	if err == nil {
		inter, _ := os.ReadFile(files[0])
		t.Fatalf("an intermediate until %s was issued under a CA of one year", certNotAfter(t, inter).Format(time.DateOnly))
	}
	if !strings.Contains(err.Error(), "cluster CA expires on") {
		t.Fatalf("err = %v, want the end of the cluster CA", err)
	}
}

func certNotAfter(t *testing.T, certPEM []byte) time.Time {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatal("no PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert.NotAfter
}

// caValidFor writes a self-signed CA that ends after the validity into dir
// and returns the paths of its certificate and key.
func caValidFor(t *testing.T, dir string, validity time.Duration) (certPath, keyPath string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "short Root CA", Organization: []string{"short"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(validity),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	certPath, keyPath = filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca-key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

// Node and local client certificates end with their CA at the latest
// (review 2026-11-28 S8.1: they got 3 years under a CA of one year).
func TestLeavesDoNotOutliveTheCA(t *testing.T) {
	plan := loadPlan(t, spiffePlan)
	certPath, keyPath := writeCAFiles(t, t.TempDir(), 1)
	plan.Security.PKI.CACertPath, plan.Security.PKI.CAKeyPath = certPath, keyPath
	plan.Security.VerifyHTTPSClient = true

	r := storeRunner(plan, nil)
	if err := r.initPKI(); err != nil {
		t.Fatal(err)
	}
	caEnd := r.ca.Certificate.NotAfter
	if got := certNotAfter(t, []byte(readFile(t, filepath.Join(plan.BaseDir(), "certs", "cli.pem")))); got.After(caEnd) {
		t.Errorf("cli.pem ends %s, after its CA (%s)", got.Format(time.DateOnly), caEnd.Format(time.DateOnly))
	}

	node := &plan.Inventory.Masters[0]
	conn := connector.NewFakeConnector()
	tg := &target{node: node, isMaster: true, paths: storage.ResolveNodePaths(node, plan), conn: conn}
	if _, err := r.provisionCertificates(tg); err != nil {
		t.Fatal(err)
	}
	if got := certNotAfter(t, conn.Files["/etc/norca.d/tls/server.pem"]); got.After(caEnd) {
		t.Errorf("server.pem ends %s, after its CA (%s)", got.Format(time.DateOnly), caEnd.Format(time.DateOnly))
	}
}

// A CA near its end gives its leaves no more than what it has left, and such a
// leaf is kept: a new one could not live longer, and issuing it would restart
// the agent on every apply. loadPKI warns about the end of the CA.
func TestCANearItsEnd(t *testing.T) {
	plan := loadPlan(t, spiffePlan)
	certPath, keyPath := caValidFor(t, t.TempDir(), 10*24*time.Hour)
	plan.Security.PKI.CACertPath, plan.Security.PKI.CAKeyPath = certPath, keyPath
	plan.Security.PKI.SPIFFE = nil

	r := storeRunner(plan, nil)
	out := captureStdout(t, func() {
		if err := r.initPKI(); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "[WARN]") || !strings.Contains(out, "expires on") || !strings.Contains(out, "`norca-deployer pki rotate-ca` replaces it") {
		t.Errorf("no warning about the end of the CA:\n%s", out)
	}

	node := &plan.Inventory.Clients[0]
	conn := connector.NewFakeConnector()
	tg := &target{node: node, paths: storage.ResolveNodePaths(node, plan), conn: conn}
	if changed, err := r.provisionCertificates(tg); err != nil || !changed {
		t.Fatalf("first issue: changed=%t err=%v", changed, err)
	}
	if got := certNotAfter(t, conn.Files["/etc/norca.d/tls/client.pem"]); got.After(r.ca.Certificate.NotAfter) {
		t.Fatalf("client.pem ends %s, after its CA", got)
	}
	if changed, err := r.provisionCertificates(tg); err != nil || changed {
		t.Fatalf("second run: changed=%t err=%v (a leaf that cannot get longer was issued again)", changed, err)
	}
}

func TestIssueNodeCA(t *testing.T) {
	plan := loadPlan(t, spiffePlan)
	if _, err := IssueNodeCA(plan, NodeCAOptions{Years: 5}); err == nil || !strings.Contains(err.Error(), "run apply first") {
		t.Fatalf("expected a missing CA error, got %v", err)
	}
	if err := storeRunner(plan, nil).initPKI(); err != nil {
		t.Fatal(err)
	}
	files, err := IssueNodeCA(plan, NodeCAOptions{}) // the region of the plan, the default validity
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(filepath.ToSlash(files[0]), "certs/node-ca-"+plan.Metadata.Region+".pem") {
		t.Fatalf("files = %v", files)
	}
	chain, _ := os.ReadFile(files[2])
	if strings.Count(string(chain), "BEGIN CERTIFICATE") != 2 {
		t.Fatalf("chain must hold the node CA and the root:\n%s", chain)
	}
	block, _ := pem.Decode(chain)
	node, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if left := time.Until(node.NotAfter); left < (DefaultNodeCADays-1)*24*time.Hour || left > (DefaultNodeCADays+1)*24*time.Hour {
		t.Fatalf("default validity: expires in %v, want %d days", left, DefaultNodeCADays)
	}
	if want := []string{"client." + plan.Metadata.Region + ".norca", "localhost"}; !reflect.DeepEqual(node.PermittedDNSDomains, want) {
		t.Fatalf("permitted DNS = %v, want %v", node.PermittedDNSDomains, want)
	}
	if !reflect.DeepEqual(node.PermittedURIDomains, []string{"prod.example"}) {
		t.Fatalf("permitted URI domains = %v", node.PermittedURIDomains)
	}
	if info, _ := os.Stat(files[1]); info.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		t.Fatalf("key mode %v", info.Mode())
	}
	if _, err := IssueNodeCA(plan, NodeCAOptions{Years: 5}); err == nil {
		t.Fatal("an existing node CA was replaced without --force")
	}
	if _, err := IssueNodeCA(plan, NodeCAOptions{Years: 5, Force: true}); err != nil {
		t.Fatalf("--force: %v", err)
	}
	if _, err := IssueNodeCA(plan, NodeCAOptions{Region: "us", Years: 5}); err != nil {
		t.Fatalf("another region: %v", err)
	}
	if _, err := IssueNodeCA(plan, NodeCAOptions{Region: "eu west", Years: 5}); err == nil {
		t.Fatal("invalid region accepted")
	}
}

func TestIssueNodeCAValidityOptions(t *testing.T) {
	plan := loadPlan(t, spiffePlan)
	if err := storeRunner(plan, nil).initPKI(); err != nil {
		t.Fatal(err)
	}
	expires := func(files []string) time.Duration {
		t.Helper()
		data, _ := os.ReadFile(files[0])
		block, _ := pem.Decode(data)
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		return time.Until(c.NotAfter)
	}

	files, err := IssueNodeCA(plan, NodeCAOptions{Days: 90, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if left := expires(files); left < 89*24*time.Hour || left > 91*24*time.Hour {
		t.Fatalf("--days 90: expires in %v", left)
	}
	files, err = IssueNodeCA(plan, NodeCAOptions{Years: 2, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if left := expires(files); left < 729*24*time.Hour || left > 732*24*time.Hour {
		t.Fatalf("--years 2: expires in %v", left)
	}
	for name, o := range map[string]NodeCAOptions{
		"days and years":    {Days: 30, Years: 1, Force: true},
		"negative days":     {Days: -1, Force: true},
		"beyond cluster CA": {Days: 365 * 100, Force: true},
	} {
		if _, err := IssueNodeCA(plan, o); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func loadPlanFile(t *testing.T, path string) *config.DeploymentPlan {
	t.Helper()
	plan, err := config.LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func testVault(t *testing.T) *crypto.Vault {
	t.Helper()
	_, key, err := crypto.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	v, err := crypto.NewVault(key)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func caKeyFile(plan *config.DeploymentPlan) string {
	_, key, _ := caPaths(plan)
	return key
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// With a master key the key of the CA the deployer generates is stored
// encrypted, and the next apply loads it and reuses the CA.
func TestCAKeyIsEncryptedWithAMasterKey(t *testing.T) {
	plan := loadPlan(t, spiffePlan)
	vault := testVault(t)
	if err := storeRunner(plan, vault).initPKI(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, caKeyFile(plan)); !strings.HasPrefix(got, crypto.EncryptedPrefix) || strings.Contains(got, "PRIVATE KEY") {
		t.Fatalf("CA key file is not encrypted:\n%s", got)
	}
	certBefore := readFile(t, plan.BaseDir()+"/certs/norca-ca.pem")

	r := storeRunner(plan, vault)
	if err := r.initPKI(); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if r.ca == nil || r.ca.PrivateKey == nil {
		t.Fatal("the encrypted CA was not loaded")
	}
	if readFile(t, plan.BaseDir()+"/certs/norca-ca.pem") != certBefore {
		t.Fatal("a new CA was generated instead of reusing the encrypted one")
	}
}

// Without a master key the key stays in plain text (with a warning); a master
// key that appears later encrypts it in place, and the CA stays the same.
func TestPlainCAKeyIsEncryptedWhenAMasterKeyAppears(t *testing.T) {
	plan := loadPlan(t, spiffePlan)
	if err := storeRunner(plan, nil).initPKI(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, caKeyFile(plan)); !strings.Contains(got, "PRIVATE KEY") {
		t.Fatalf("without a master key the key should be PEM:\n%s", got)
	}
	certBefore := readFile(t, plan.BaseDir()+"/certs/norca-ca.pem")

	vault := testVault(t)
	if err := storeRunner(plan, vault).initPKI(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, caKeyFile(plan)); !strings.HasPrefix(got, crypto.EncryptedPrefix) {
		t.Fatalf("the key was not encrypted once a master key was available:\n%s", got)
	}
	if readFile(t, plan.BaseDir()+"/certs/norca-ca.pem") != certBefore {
		t.Fatal("the CA changed")
	}
	if err := storeRunner(plan, vault).initPKI(); err != nil {
		t.Fatalf("the encrypted key does not load: %v", err)
	}
}

// An encrypted key without the master key is an error that says so, and no
// new CA is generated over it.
func TestEncryptedCAKeyWithoutAMasterKeyFails(t *testing.T) {
	plan := loadPlan(t, spiffePlan)
	if err := storeRunner(plan, testVault(t)).initPKI(); err != nil {
		t.Fatal(err)
	}
	err := storeRunner(plan, nil).initPKI()
	if err == nil || !strings.Contains(err.Error(), "encrypted but no master key") {
		t.Fatalf("err = %v", err)
	}
}

// A key file named in the plan belongs to the user: it is read (and decrypted
// if it is encrypted), never rewritten.
func TestConfiguredCAKeyIsNotRewritten(t *testing.T) {
	plan := loadPlan(t, spiffePlan)
	dir := t.TempDir()
	td, _ := pki.TrustDomain("prod.example")
	ca, err := pki.NewCA("external", 1, td)
	if err != nil {
		t.Fatal(err)
	}
	certPath, keyPath := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca-key.pem")
	if err := os.WriteFile(certPath, ca.CertPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, ca.KeyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	plan.Security.PKI.CACertPath, plan.Security.PKI.CAKeyPath = certPath, keyPath

	if err := storeRunner(plan, testVault(t)).initPKI(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, keyPath); got != string(ca.KeyPEM) {
		t.Fatal("the key file named in the plan was rewritten")
	}

	// As in apply, with the store that encrypts the deployer's own plain
	// secrets when it reads them.
	r := storeRunner(plan, testVault(t))
	if r.store, err = state.Open(plan, r.vault); err != nil {
		t.Fatal(err)
	}
	if err := r.initPKI(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, keyPath); got != string(ca.KeyPEM) {
		t.Fatal("apply rewrote the key file named in the plan")
	}
}

// writeCAFiles writes a new CA with the given validity into dir and returns the
// paths of its certificate and key.
func writeCAFiles(t *testing.T, dir string, years int) (certPath, keyPath string) {
	t.Helper()
	td, _ := pki.TrustDomain("prod.example")
	ca, err := pki.NewCA("external", years, td)
	if err != nil {
		t.Fatal(err)
	}
	certPath, keyPath = filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca-key.pem")
	if err := os.WriteFile(certPath, ca.CertPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, ca.KeyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

// A configured CA outside certs/ with local client certificates: certs/ is
// created for them (review 2026-11-28 S5: it was created only for a new CA,
// and the write failed with "cannot find the path specified").
func TestLocalClientCertsWithAConfiguredCA(t *testing.T) {
	plan := loadPlan(t, spiffePlan)
	certPath, keyPath := writeCAFiles(t, t.TempDir(), 5)
	plan.Security.PKI.CACertPath, plan.Security.PKI.CAKeyPath = certPath, keyPath
	plan.Security.PKI.GenerateWorkerPoolCert = true
	plan.Security.VerifyHTTPSClient = true

	if err := storeRunner(plan, nil).initPKI(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"client-pool.pem", "client-pool-key.pem", "cli.pem", "cli-key.pem"} {
		if _, err := os.Stat(filepath.Join(plan.BaseDir(), "certs", name)); err != nil {
			t.Errorf("certs/%s: %v", name, err)
		}
	}
}

// A local client certificate whose key file is gone is issued again: a
// certificate without its key is of no use (review 2026-11-28 S8.10).
func TestLocalClientCertWithoutItsKeyIsReissued(t *testing.T) {
	plan := loadPlan(t, spiffePlan)
	plan.Security.VerifyHTTPSClient = true
	if err := storeRunner(plan, nil).initPKI(); err != nil {
		t.Fatal(err)
	}
	certs := filepath.Join(plan.BaseDir(), "certs")
	certBefore := readFile(t, filepath.Join(certs, "cli.pem"))

	// Unchanged while both files are there.
	if err := storeRunner(plan, nil).initPKI(); err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(certs, "cli.pem")) != certBefore {
		t.Fatal("a fitting certificate was issued again")
	}

	if err := os.Remove(filepath.Join(certs, "cli-key.pem")); err != nil {
		t.Fatal(err)
	}
	if err := storeRunner(plan, nil).initPKI(); err != nil {
		t.Fatal(err)
	}
	key, err := os.ReadFile(filepath.Join(certs, "cli-key.pem"))
	if err != nil {
		t.Fatalf("the key was not issued again: %v", err)
	}
	if readFile(t, filepath.Join(certs, "cli.pem")) == certBefore {
		t.Fatal("the certificate was kept without its key")
	}
	if _, err := tls.X509KeyPair([]byte(readFile(t, filepath.Join(certs, "cli.pem"))), key); err != nil {
		t.Fatalf("the new certificate and key are no pair: %v", err)
	}
}

// pki issue-node-ca and issue-intermediate read the CA key through the vault.
func TestIssueFromAnEncryptedCAKey(t *testing.T) {
	plan := loadPlan(t, spiffePlan)
	vault := testVault(t)
	if err := storeRunner(plan, vault).initPKI(); err != nil {
		t.Fatal(err)
	}
	if _, err := IssueNodeCA(plan, NodeCAOptions{Vault: vault}); err != nil {
		t.Fatalf("with the master key: %v", err)
	}
	if _, err := IssueNodeCA(plan, NodeCAOptions{Force: true}); err == nil || !strings.Contains(err.Error(), "encrypted but no master key") {
		t.Fatalf("without the master key: %v", err)
	}
	if _, err := IssueIntermediate(plan, IntermediateOptions{Name: "mesh", Years: 1, MaxPathLen: 1, Vault: vault}); err != nil {
		t.Fatalf("intermediate with the master key: %v", err)
	}
}

// failingExists is a node whose files cannot be looked at.
type failingExists struct{ *connector.FakeConnector }

func (failingExists) FileExists(string) (bool, error) { return false, errors.New("permission denied") }

// A node that was set up with another CA is refused before anything is
// changed: its certificates from the CA of this apply would cut the agents
// off the cluster at their restart. The error says why and what to do.
func TestCheckClusterCA(t *testing.T) {
	other, err := pki.NewCA("other", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	const nodeCA = "/etc/norca.d/tls/ca.pem"
	tests := []struct {
		name string
		// state: "" no local state (the apply makes a new CA), "earlier" the
		// CA of an earlier apply in certs/, "configured" ca_cert_path.
		state string
		// node is the ca.pem of the node: "" none, "same" the CA of the
		// apply, "other" another CA, "both" these two, "other first" too, else the content.
		node       string
		failExists bool
		want       []string // parts of the error; none: no error
	}{
		{name: "a new cluster", state: "", node: ""},
		{name: "a new node of the cluster", state: "earlier", node: ""},
		{name: "the same CA", state: "earlier", node: "same"},
		{name: "the same configured CA", state: "configured", node: "same"},
		{name: "a file without a certificate", state: "", node: "not a certificate"},
		{name: "two CAs, that of the plan signs", state: "earlier", node: "both"},
		{
			name: "two CAs, another one signs", state: "earlier", node: "other first",
			want: []string{"set up with another CA", " and ", "nothing was changed"},
		},
		{
			name: "the local state is lost", state: "", node: "other",
			want: []string{
				"10.0.0.1", "10.0.0.2", nodeCA, "set up with another CA",
				"no local state", filepath.Join("certs", "norca-ca.pem"), ".norca-deployer",
				"restore", "security.pki.ca_cert_path", "decommission", "nothing was changed",
			},
		},
		{
			name: "the CA of an earlier apply differs", state: "earlier", node: "other",
			want: []string{"set up with another CA", "norca-deployer pki rotate-ca", filepath.Join("certs", "norca-ca.pem"), "nothing was changed"},
		},
		{
			name: "ca_cert_path names another CA", state: "configured", node: "other",
			want: []string{"set up with another CA", "norca-deployer pki rotate-ca", "security.pki.ca_cert_path", "nothing was changed"},
		},
		{
			name: "the CA file cannot be read", state: "earlier", node: "same", failExists: true,
			want: []string{"10.0.0.1", "permission denied", "nothing was changed"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := loadPlan(t, spiffePlan)
			switch tt.state {
			case "earlier":
				if err := storeRunner(plan, nil).initPKI(); err != nil {
					t.Fatal(err)
				}
			case "configured":
				dir := t.TempDir()
				ca, err := pki.NewCA("external", 1, nil)
				if err != nil {
					t.Fatal(err)
				}
				plan.Security.PKI.CACertPath, plan.Security.PKI.CAKeyPath = filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca-key.pem")
				if err := os.WriteFile(plan.Security.PKI.CACertPath, ca.CertPEM, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(plan.Security.PKI.CAKeyPath, ca.KeyPEM, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			r := storeRunner(plan, nil)
			if err := r.loadPKI(); err != nil {
				t.Fatal(err)
			}

			var ts []*target
			for i := range plan.Inventory.Masters {
				ts = append(ts, &target{node: &plan.Inventory.Masters[i], isMaster: true})
			}
			for i := range plan.Inventory.Clients {
				ts = append(ts, &target{node: &plan.Inventory.Clients[i]})
			}
			for _, tg := range ts {
				tg.paths = storage.ResolveNodePaths(tg.node, plan)
				fake := connector.NewFakeConnector()
				switch tt.node {
				case "":
				case "same":
					fake.Files[nodeCA] = r.ca.CertPEM
				case "other":
					fake.Files[nodeCA] = other.CertPEM
				case "both":
					fake.Files[nodeCA] = slices.Concat(r.ca.CertPEM, other.CertPEM)
				case "other first":
					fake.Files[nodeCA] = slices.Concat(other.CertPEM, r.ca.CertPEM)
				default:
					fake.Files[nodeCA] = []byte(tt.node)
				}
				tg.conn = fake
				if tt.failExists {
					tg.conn = failingExists{fake}
				}
			}

			err := r.checkClusterCA(ts)
			if len(tt.want) == 0 {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("no error")
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("the error does not say %q:\n%v", w, err)
				}
			}
		})
	}
}

// A certificate whose key file holds another key (an issue cut off after
// the key was written, before the certificate) is issued again: the agent
// could not load the pair (doc/errors.md 1.13).
func TestLeafWithAKeyOfAnotherCertificateIsReissued(t *testing.T) {
	plan := loadPlan(t, spiffePlan)
	certPath, keyPath := caValidFor(t, t.TempDir(), 3*365*24*time.Hour)
	plan.Security.PKI.CACertPath, plan.Security.PKI.CAKeyPath = certPath, keyPath
	plan.Security.PKI.SPIFFE = nil
	r := storeRunner(plan, nil)
	captureStdout(t, func() {
		if err := r.initPKI(); err != nil {
			t.Fatal(err)
		}
	})

	node := &plan.Inventory.Clients[0]
	conn := connector.NewFakeConnector()
	tg := &target{node: node, paths: storage.ResolveNodePaths(node, plan), conn: conn}
	captureStdout(t, func() {
		if _, err := r.provisionCertificates(tg); err != nil {
			t.Fatal(err)
		}
	})
	// The key of a later issue, whose certificate was not written.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	conn.Files["/etc/norca.d/tls/client-key.pem"] = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})

	var changed bool
	captureStdout(t, func() { changed, err = r.provisionCertificates(tg) })
	if err != nil || !changed {
		t.Fatalf("changed=%t err=%v, want the pair issued again", changed, err)
	}
	if _, err := tls.X509KeyPair(conn.Files["/etc/norca.d/tls/client.pem"], conn.Files["/etc/norca.d/tls/client-key.pem"]); err != nil {
		t.Fatalf("the pair: %v", err)
	}
}

func TestMasterWithClientCarriesTheClientName(t *testing.T) {
	plan := loadPlan(t, strings.Replace(allocMigratePlan, "    - host: 10.0.0.1\n",
		"    - host: 10.0.0.1\n      client_settings: {}\n    - host: 10.0.0.2\n", 1))
	r := storeRunner(plan, nil)
	if err := r.initPKI(); err != nil {
		t.Fatal(err)
	}
	both := &target{node: &plan.Inventory.Masters[0], isMaster: true}
	only := &target{node: &plan.Inventory.Masters[1], isMaster: true}
	idBoth, err := r.nodeIdentity(both)
	if err != nil {
		t.Fatal(err)
	}
	idOnly, err := r.nodeIdentity(only)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(idBoth.DNS, "server.eu.norca") || !slices.Contains(idBoth.DNS, "client.eu.norca") || idBoth.CN != "server.eu.norca" {
		t.Fatalf("master with a client: CN %s, DNS %v", idBoth.CN, idBoth.DNS)
	}
	if slices.Contains(idOnly.DNS, "client.eu.norca") {
		t.Fatalf("server-only master: %v", idOnly.DNS)
	}
	if id, _ := r.nodeIdentity(&target{node: &plan.Inventory.Clients[0]}); !slices.Contains(id.DNS, "client.eu.norca") || slices.Contains(id.DNS, "server.eu.norca") {
		t.Fatalf("client: %v", id.DNS)
	}

	// A certificate from before (the server names only) is not reusable
	// for the master with a client, and is issued again by the next apply.
	if r.ca.Reusable(mustIssue(t, r, idOnly), idBoth, time.Hour) {
		t.Fatal("an old server certificate is reused for a master with a client")
	}
	if !r.ca.Reusable(mustIssue(t, r, idBoth), idBoth, time.Hour) {
		t.Fatal("the new certificate is not reusable")
	}
	conn := connector.NewFakeConnector()
	both.conn, both.paths = conn, storage.ResolveNodePaths(both.node, plan)
	old := mustBundle(t, r, idOnly)
	conn.Files["/etc/norca.d/tls/server.pem"] = old.CertPEM
	conn.Files["/etc/norca.d/tls/server-key.pem"] = old.KeyPEM
	if changed, err := r.provisionCertificates(both); err != nil || !changed {
		t.Fatalf("old certificate: changed=%t err=%v", changed, err)
	}
	if changed, err := r.provisionCertificates(both); err != nil || changed {
		t.Fatalf("second run: changed=%t err=%v", changed, err)
	}
}

func mustBundle(t *testing.T, r *Runner, id pki.Identity) *pki.CertificateBundle {
	t.Helper()
	b, err := r.issueLeaf(id, "a test")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustIssue(t *testing.T, r *Runner, id pki.Identity) []byte {
	t.Helper()
	return mustBundle(t, r, id).CertPEM
}

// certHost is a node whose agent answers that it is healthy.
type certHost struct {
	*equivHost
	// readErr is the error of a read of the certificate of the agent.
	readErr error
}

func (h certHost) ReadFile(p string) ([]byte, error) {
	if h.readErr != nil && (strings.HasSuffix(p, "/client.pem") || strings.HasSuffix(p, "/server.pem")) {
		return nil, h.readErr
	}
	return h.equivHost.ReadFile(p)
}

func (h certHost) ExecuteCommand(cmd string) (string, error) {
	out, err := h.equivHost.ExecuteCommand(cmd)
	switch {
	case strings.Contains(cmd, "/v1/agent/health"):
		return "< HTTP/1.1 200 OK\n{\"server\":{\"ok\":true},\"client\":{\"ok\":true}}", nil
	case strings.Contains(cmd, "/v1/status/leader"):
		return "< HTTP/1.1 200 OK\n\"10.0.0.1:4647\"", nil
	case strings.Contains(cmd, "/v1/status/peers"):
		return "< HTTP/1.1 200 OK\n[\"10.0.0.1:4647\"]", nil
	case strings.Contains(cmd, "'operator' 'api'"):
		return "< HTTP/1.1 200 OK\n{}", nil
	}
	return out, err
}

// writes are the files that the runs wrote to the node.
func (h certHost) writes() []string {
	var res []string
	for _, e := range h.events {
		if strings.HasPrefix(e, "> ") {
			res = append(res, e)
		}
	}
	return res
}

// certCluster is a cluster of spiffePlan that an apply set up and whose CA key
// is gone since then. apply runs an apply of its plan and returns what it
// printed.
type certCluster struct {
	plan  *config.DeploymentPlan
	ca    *pki.CertificateAuthority // with its key
	hosts map[string]certHost
}

func newCertCluster(t *testing.T) *certCluster {
	t.Helper()
	c := &certCluster{plan: loadPlan(t, spiffePlan), hosts: map[string]certHost{}}
	equivArtifacts(t, c.plan)
	c.plan.Upgrade.HealthTimeout = 1
	for _, n := range slices.Concat(c.plan.Inventory.Masters, c.plan.Inventory.Clients) {
		c.addHost(n.Host)
	}
	if out, err := c.apply(t); err != nil {
		t.Fatalf("the first apply: %v\n%s", err, out)
	}
	caCert, caKey, _ := caPaths(c.plan)
	var err error
	if c.ca, err = pki.LoadCA(caCert, caKey); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(caKey); err != nil {
		t.Fatal(err)
	}
	for _, h := range c.hosts {
		h.fresh, h.events, h.cmds = false, nil, nil
	}
	return c
}

func (c *certCluster) addHost(host string) {
	c.hosts[host] = certHost{equivHost: &equivHost{files: map[string][]byte{}, modes: map[string]os.FileMode{}, probe: debianProbe, fresh: true}}
}

func (c *certCluster) apply(t *testing.T) (out string, err error) {
	t.Helper()
	r := NewRunner(c.plan, nil)
	r.connect = func(n *config.NodeConfig) (connector.Connector, error) { return c.hosts[n.Host], nil }
	out = captureStdout(t, func() { err = r.Apply(t.Context()) })
	return out, err
}

// storeRunner is a runner with the store that an apply opens. Without one a runner
// writes no secret file.
func storeRunner(plan *config.DeploymentPlan, vault *crypto.Vault) *Runner {
	r := NewRunner(plan, vault)
	r.store = state.New(plan, vault)
	return r
}

func TestSavePKI_WithoutStore(t *testing.T) {
	plan := loadPlan(t, spiffePlan)
	r := NewRunner(plan, nil)
	if err := r.loadPKI(); err != nil {
		t.Fatal(err)
	}
	if err := r.savePKI(); !errors.Is(err, state.ErrReadOnly) {
		t.Errorf("got %v", err)
	}
	if caCert, caKey, _ := caPaths(plan); !noLocalFile(caCert) || !noLocalFile(caKey) {
		t.Error("a file of the CA was written")
	}
}

// The key of the CA is gone and no certificate is due: apply works, keeps the
// certificates and restarts nothing. It says so once.
func TestApply_WithoutCAKeyKeepsCertificates(t *testing.T) {
	c := newCertCluster(t)
	certs := map[string]string{"10.0.0.1": "/etc/norca.d/tls/server", "10.0.0.2": "/etc/norca.d/tls/client"}
	before := map[string]string{}
	for host, p := range certs {
		before[host] = string(c.hosts[host].files[p+".pem"]) + string(c.hosts[host].files[p+"-key.pem"])
	}

	out, err := c.apply(t)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for host, p := range certs {
		h := c.hosts[host]
		if got := string(h.files[p+".pem"]) + string(h.files[p+"-key.pem"]); got != before[host] || got == "" {
			t.Errorf("%s: the certificate changed", host)
		}
		if !strings.Contains(out, "["+host+"] unchanged, not restarted") {
			t.Errorf("%s was restarted:\n%s", host, out)
		}
	}
	var warnings []string
	for line := range strings.Lines(out) {
		if strings.Contains(line, "[WARN]") && strings.Contains(line, "key of the CA") {
			warnings = append(warnings, line)
		}
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], caKeyFile(c.plan)) {
		t.Errorf("warnings %q, want one that names %s", warnings, caKeyFile(c.plan))
	}
	if _, err := os.Stat(caKeyFile(c.plan)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a key of the CA was written (%v)", err)
	}
}

// Without the key of the CA a certificate that must be issued stops the apply
// before the first change on any node. The error names the key and what needs
// the certificate, and nothing else.
func TestApply_WithoutCAKeyRefusesNewNode(t *testing.T) {
	const server, client = "/etc/norca.d/tls/server.pem", "/etc/norca.d/tls/client"
	for _, tt := range []struct {
		name string
		set  func(t *testing.T, c *certCluster)
		want []string
		not  []string
	}{
		{"a new node", func(_ *testing.T, c *certCluster) {
			c.plan.Inventory.Clients = append(c.plan.Inventory.Clients, config.NodeConfig{Host: "10.0.0.3", Hostname: "w2"})
			c.plan.SetDefaults()
			c.addHost("10.0.0.3")
		}, []string{"node [10.0.0.3]: " + client + ".pem does not exist"}, []string{"10.0.0.1", "10.0.0.2"}},
		{"a certificate of a node with other names", func(_ *testing.T, c *certCluster) {
			c.plan.Security.PKI.ServerAdditionalDNSSANs = []string{"norca.example"}
		}, []string{"node [10.0.0.1]: " + server + " has other names"}, []string{"10.0.0.2"}},
		{"a certificate that ends soon", func(t *testing.T, c *certCluster) {
			td, _ := pki.TrustDomain("prod.example")
			sid, err := pki.SPIFFEID(td, "norca", "eu", "client", "w1")
			if err != nil {
				t.Fatal(err)
			}
			b, err := c.ca.IssueFor(pki.ClientIdentity("eu").WithSPIFFE(sid), certMinValidity-time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			h := c.hosts["10.0.0.2"]
			h.files[client+".pem"], h.files[client+"-key.pem"] = b.CertPEM, b.KeyPEM
		}, []string{"node [10.0.0.2]: " + client + ".pem ends in 29 days"}, []string{"10.0.0.1"}},
		{"a key that is not of the certificate", func(_ *testing.T, c *certCluster) {
			c.hosts["10.0.0.2"].files[client+"-key.pem"] = c.hosts["10.0.0.1"].files["/etc/norca.d/tls/server-key.pem"]
		}, []string{"node [10.0.0.2]", client + "-key.pem"}, []string{"10.0.0.1"}},
		{"a client certificate next to the plan", func(_ *testing.T, c *certCluster) {
			c.plan.Security.PKI.GenerateWorkerPoolCert = true
		}, []string{"client-pool.pem does not exist"}, []string{"10.0.0.1", "10.0.0.2"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newCertCluster(t)
			tt.set(t, c)
			out, err := c.apply(t)
			if !errors.Is(err, errNoCAKey) {
				t.Fatalf("err = %v, want errNoCAKey\n%s", err, out)
			}
			for _, w := range append(tt.want, "nothing was changed", caKeyFile(c.plan), "pki rotate-ca --lost-key") {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("the error does not say %q:\n%v", w, err)
				}
			}
			for _, n := range tt.not {
				if strings.Contains(err.Error(), n) {
					t.Errorf("the error names %q:\n%v", n, err)
				}
			}
			for host, h := range c.hosts {
				if w := h.writes(); len(w) != 0 || len(h.cmds) != 1 {
					t.Errorf("%s: writes %q, commands after the probe %q", host, w, h.cmds[1:])
				}
			}
		})
	}
}

// Without the key of the CA, a certificate that cannot be read stops the apply
// before the first change too. Nobody knows then whether a new one is needed, so
// the error gives the reason of the node and does not ask for the key.
func TestApply_WithoutCAKeyUnreadableCertificate(t *testing.T) {
	c := newCertCluster(t)
	c.hosts["10.0.0.2"] = certHost{equivHost: c.hosts["10.0.0.2"].equivHost, readErr: errors.New("the connection broke")}
	out, err := c.apply(t)
	if err == nil || errors.Is(err, errNoCAKey) {
		t.Fatalf("err = %v, want another error than errNoCAKey\n%s", err, out)
	}
	for _, w := range []string{"cannot tell", "node [10.0.0.2]", "/etc/norca.d/tls/client.pem", "the connection broke", "nothing was changed"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("the error does not say %q:\n%v", w, err)
		}
	}
	for _, n := range []string{"10.0.0.1", "backup"} {
		if strings.Contains(err.Error(), n) {
			t.Errorf("the error says %q:\n%v", n, err)
		}
	}
	for host, h := range c.hosts {
		if w := h.writes(); len(w) != 0 {
			t.Errorf("%s: writes %q", host, w)
		}
	}
}

// Without the key of the CA the time of the check before the first change
// decides also when a node is prepared, which can be hours later: a certificate
// that passes the limit in between stops no apply in the middle. With the key it
// is issued again then.
func TestCheckCAKey_TimeOfTheCheck(t *testing.T) {
	for _, withKey := range []bool{false, true} {
		t.Run(fmt.Sprintf("key %t", withKey), func(t *testing.T) {
			plan := loadPlan(t, spiffePlan)
			synctest.Test(t, func(t *testing.T) {
				first := storeRunner(plan, nil)
				if err := first.initPKI(); err != nil {
					t.Fatal(err)
				}
				node := &plan.Inventory.Clients[0]
				conn := connector.NewFakeConnector()
				tg := &target{node: node, paths: storage.ResolveNodePaths(node, plan), conn: conn}
				id, err := first.nodeIdentity(tg)
				if err != nil {
					t.Fatal(err)
				}
				b, err := first.ca.IssueFor(id, certMinValidity+time.Hour)
				if err != nil {
					t.Fatal(err)
				}
				conn.Files["/etc/norca.d/tls/client.pem"], conn.Files["/etc/norca.d/tls/client-key.pem"] = b.CertPEM, b.KeyPEM
				if !withKey {
					if err := os.Remove(caKeyFile(plan)); err != nil {
						t.Fatal(err)
					}
				}

				r := storeRunner(plan, nil)
				if err := r.loadPKI(); err != nil {
					t.Fatal(err)
				}
				if err := r.checkCAKey([]*target{tg}); err != nil {
					t.Fatal(err)
				}
				time.Sleep(3 * time.Hour)
				if _, err := r.provisionCertificates(tg); err != nil {
					t.Fatal(err)
				}
				if reissued := !bytes.Equal(conn.Files["/etc/norca.d/tls/client.pem"], b.CertPEM); reissued != withKey {
					t.Errorf("issued again: %t, want %t", reissued, withKey)
				}
				// The next apply decides anew.
				if !withKey {
					if err := r.checkCAKey([]*target{tg}); !errors.Is(err, errNoCAKey) {
						t.Errorf("the next check: err = %v, want errNoCAKey", err)
					}
					// The key is back: the time of an old check counts no more.
					time.Sleep(time.Hour)
					r.ca = first.ca
					if err := r.checkCAKey([]*target{tg}); err != nil {
						t.Fatal(err)
					}
					if got := r.leafMinValidity(); got != certMinValidity {
						t.Errorf("with the key the least validity is %s, want %s", got, certMinValidity)
					}
				}
			})
		})
	}
}

// A CA is kept with its key or not at all: a certificate alone would look like a
// CA whose key was lost. An apply that was cut between the two files leaves the
// key alone, and the next one makes a new CA.
func TestSavePKI_KeyFirst(t *testing.T) {
	plan := loadPlan(t, spiffePlan)
	caCert, caKey, _ := caPaths(plan)
	exists := func(p string) bool {
		info, err := os.Stat(p)
		return err == nil && info.Mode().IsRegular()
	}
	// blocked runs an apply that cannot write one of the files.
	blocked := func(p string) {
		t.Helper()
		r := storeRunner(plan, nil)
		if err := r.loadPKI(); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := r.savePKI(); err == nil {
			t.Fatalf("no error although %s cannot be written", p)
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	blocked(caKey)
	if exists(caCert) {
		t.Fatal("the certificate was kept without its key")
	}
	blocked(caCert)
	if !exists(caKey) {
		t.Fatal("the key was not written first")
	}

	r := storeRunner(plan, nil)
	if err := r.initPKI(); err != nil {
		t.Fatal(err)
	}
	if !r.newCA {
		t.Error("the key alone was taken for a CA")
	}
	if ca, err := pki.LoadCA(caCert, caKey); err != nil || !ca.Certificate.Equal(r.ca.Certificate) {
		t.Errorf("the files are not those of the new CA: %v", err)
	}
}

// Only the key of the CA is there, and the nodes have the certificate of a CA:
// the new CA is refused before anything is written, so the key stays.
func TestApply_CAKeyWithoutCertificate(t *testing.T) {
	c := newCertCluster(t)
	caCert, caKey, _ := caPaths(c.plan)
	if err := os.WriteFile(caKey, c.ca.KeyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(caCert); err != nil {
		t.Fatal(err)
	}
	out, err := c.apply(t)
	if err == nil {
		t.Fatalf("no error\n%s", out)
	}
	if got, err := os.ReadFile(caKey); err != nil || !bytes.Equal(got, c.ca.KeyPEM) {
		t.Errorf("the key of the CA changed (%v)", err)
	}
	if _, err := os.Stat(caCert); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a new CA was written (%v)", err)
	}
	for host, h := range c.hosts {
		if w := h.writes(); len(w) != 0 {
			t.Errorf("%s: writes %q", host, w)
		}
	}
}

// The reason why a certificate is due is the one that holds for it.
func TestCertDue_Reason(t *testing.T) {
	newCA := func() *pki.CertificateAuthority {
		ca, err := pki.NewCA("x", 10, nil)
		if err != nil {
			t.Fatal(err)
		}
		return ca
	}
	id := pki.Identity{CN: "node", DNS: []string{"node"}}
	synctest.Test(t, func(t *testing.T) {
		issue := func(ca *pki.CertificateAuthority, id pki.Identity, d time.Duration) []byte {
			b, err := ca.IssueFor(id, d)
			if err != nil {
				t.Fatal(err)
			}
			return b.CertPEM
		}
		ca := newCA()
		r := &Runner{ca: ca}
		ended := issue(ca, id, time.Hour)
		time.Sleep(48 * time.Hour)
		for _, tt := range []struct {
			cert []byte
			want string
		}{
			{[]byte("x"), "holds no certificate"},
			{issue(newCA(), id, 2*certMinValidity), "is not signed by the CA of the plan"},
			{ended, "ended on "},
			{issue(ca, id, certMinValidity-time.Hour), "ends in 29 days"},
			{issue(ca, pki.Identity{CN: "other", DNS: []string{"other"}}, 2*certMinValidity), "has other names than the plan gives it"},
		} {
			why, err := r.certDue(func(string) ([]byte, error) { return tt.cert, nil }, "c.pem", "k.pem", id)
			if err != nil || !strings.HasPrefix(why, "c.pem "+tt.want) {
				t.Errorf("why = %q, %v, want %q", why, err, tt.want)
			}
		}
		// A clock that was set back.
		cert, err := x509.ParseCertificate(ca.Certificate.Raw)
		if err != nil {
			t.Fatal(err)
		}
		cert.NotBefore = time.Now().Add(time.Hour)
		if why := notValidNow(cert); why != "is not valid yet" {
			t.Errorf("why = %q", why)
		}
	})

	// With the key a file that cannot be read is replaced.
	r := &Runner{ca: newCA()}
	b, err := r.renewLeaf(func(string) ([]byte, error) { return nil, errors.New("broken") }, "c.pem", "k.pem", id, "node [x]")
	if err != nil || b == nil {
		t.Errorf("with the key: %v, %v", b, err)
	}
}

// A CA without its key keeps a certificate that fits and issues none. The
// error of an issue names the node and why it needs a certificate, and a read
// that fails is no such reason.
func TestLoadPKI_CertificateOnly(t *testing.T) {
	for _, configured := range []bool{false, true} {
		t.Run(fmt.Sprintf("configured %t", configured), func(t *testing.T) {
			plan := loadPlan(t, spiffePlan)
			if configured {
				plan.Security.PKI.CACertPath, plan.Security.PKI.CAKeyPath = writeCAFiles(t, t.TempDir(), 5)
			}
			withKey := storeRunner(plan, nil)
			if err := withKey.initPKI(); err != nil {
				t.Fatal(err)
			}
			node := &plan.Inventory.Clients[0]
			conn := connector.NewFakeConnector()
			tg := &target{node: node, paths: storage.ResolveNodePaths(node, plan), conn: conn}
			if _, err := withKey.provisionCertificates(tg); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(caKeyFile(plan)); err != nil {
				t.Fatal(err)
			}

			r := storeRunner(plan, nil)
			if err := r.loadPKI(); err != nil {
				t.Fatal(err)
			}
			if r.newCA || r.ca.PrivateKey != nil || r.ca.KeyPEM != nil ||
				!r.ca.Certificate.Equal(withKey.ca.Certificate) || !bytes.Equal(r.ca.CertPEM, withKey.ca.CertPEM) {
				t.Fatalf("not the certificate of the CA alone: new %t, %+v", r.newCA, r.ca)
			}
			if changed, err := r.provisionCertificates(tg); err != nil || changed {
				t.Fatalf("a certificate that fits: changed=%t err=%v", changed, err)
			}
			delete(conn.Files, "/etc/norca.d/tls/client.pem")
			_, err := r.provisionCertificates(tg)
			if !errors.Is(err, errNoCAKey) {
				t.Fatalf("err = %v, want errNoCAKey", err)
			}
			caCert, _, _ := caPaths(plan)
			for _, w := range []string{"node [10.0.0.2]", caCert, "/etc/norca.d/tls/client.pem does not exist"} {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("the error does not say %q: %v", w, err)
				}
			}
			broken := errors.New("the connection broke")
			tg.conn = certHost{equivHost: &equivHost{files: map[string][]byte{}, modes: map[string]os.FileMode{}}, readErr: broken}
			_, err = r.provisionCertificates(tg)
			if !errors.Is(err, broken) || errors.Is(err, errNoCAKey) || !strings.Contains(err.Error(), "node [10.0.0.2]") {
				t.Errorf("a read that fails: err = %v", err)
			}
		})
	}
}

// Only a key that is not there is a missing key. One that cannot be used is an
// error: it is most likely a wrong master key or a wrong path.
func TestLoadPKI_BrokenKeyIsAnError(t *testing.T) {
	for name, set := range map[string]func(t *testing.T, key string){
		"not a key": func(t *testing.T, key string) {
			if err := os.WriteFile(key, []byte("not a key"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"an empty file": func(t *testing.T, key string) {
			if err := os.WriteFile(key, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"the key of another CA": func(t *testing.T, key string) {
			_, other := writeCAFiles(t, t.TempDir(), 1)
			if err := os.WriteFile(key, []byte(readFile(t, other)), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"encrypted without the master key": func(t *testing.T, key string) {
			enc, err := testVault(t).Encrypt(readFile(t, key))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(key, []byte(enc), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"a file that cannot be read": func(t *testing.T, key string) {
			if err := os.Remove(key); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(key, 0o700); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			plan := loadPlan(t, spiffePlan)
			if err := storeRunner(plan, nil).initPKI(); err != nil {
				t.Fatal(err)
			}
			set(t, caKeyFile(plan))
			r := storeRunner(plan, nil)
			if err := r.loadPKI(); err == nil || errors.Is(err, errNoCAKey) || r.ca != nil {
				t.Fatalf("err = %v, CA %v: want an error that is not errNoCAKey, and no CA", err, r.ca)
			}
		})
	}
}

// The commands that issue a CA below the cluster CA need its key. Without it
// they do not advise an apply, which makes no new key.
func TestIssueWithoutTheCAKey(t *testing.T) {
	plan := loadPlan(t, spiffePlan)
	if err := storeRunner(plan, nil).initPKI(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(caKeyFile(plan)); err != nil {
		t.Fatal(err)
	}
	_, nodeErr := IssueNodeCA(plan, NodeCAOptions{})
	_, interErr := IssueIntermediate(plan, IntermediateOptions{Name: "mesh", Years: 1, MaxPathLen: 1})
	for name, err := range map[string]error{"node CA": nodeErr, "intermediate": interErr} {
		if !errors.Is(err, errNoCAKey) || !strings.Contains(err.Error(), caKeyFile(plan)) || strings.Contains(err.Error(), "run apply") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}
