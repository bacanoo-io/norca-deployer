// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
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
	r := NewRunner(plan, nil)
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
	if err := NewRunner(plan, nil).initPKI(); err != nil {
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

	r := NewRunner(plan, nil)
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

	r := NewRunner(plan, nil)
	out := captureStdout(t, func() {
		if err := r.initPKI(); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "[WARN]") || !strings.Contains(out, "expires on") {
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
	if err := NewRunner(plan, nil).initPKI(); err != nil {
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
	if err := NewRunner(plan, nil).initPKI(); err != nil {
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
	if err := NewRunner(plan, vault).initPKI(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, caKeyFile(plan)); !strings.HasPrefix(got, crypto.EncryptedPrefix) || strings.Contains(got, "PRIVATE KEY") {
		t.Fatalf("CA key file is not encrypted:\n%s", got)
	}
	certBefore := readFile(t, plan.BaseDir()+"/certs/norca-ca.pem")

	r := NewRunner(plan, vault)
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
	if err := NewRunner(plan, nil).initPKI(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, caKeyFile(plan)); !strings.Contains(got, "PRIVATE KEY") {
		t.Fatalf("without a master key the key should be PEM:\n%s", got)
	}
	certBefore := readFile(t, plan.BaseDir()+"/certs/norca-ca.pem")

	vault := testVault(t)
	if err := NewRunner(plan, vault).initPKI(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, caKeyFile(plan)); !strings.HasPrefix(got, crypto.EncryptedPrefix) {
		t.Fatalf("the key was not encrypted once a master key was available:\n%s", got)
	}
	if readFile(t, plan.BaseDir()+"/certs/norca-ca.pem") != certBefore {
		t.Fatal("the CA changed")
	}
	if err := NewRunner(plan, vault).initPKI(); err != nil {
		t.Fatalf("the encrypted key does not load: %v", err)
	}
}

// An encrypted key without the master key is an error that says so, and no
// new CA is generated over it.
func TestEncryptedCAKeyWithoutAMasterKeyFails(t *testing.T) {
	plan := loadPlan(t, spiffePlan)
	if err := NewRunner(plan, testVault(t)).initPKI(); err != nil {
		t.Fatal(err)
	}
	err := NewRunner(plan, nil).initPKI()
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

	if err := NewRunner(plan, testVault(t)).initPKI(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, keyPath); got != string(ca.KeyPEM) {
		t.Fatal("the key file named in the plan was rewritten")
	}

	// As in apply, with the store that encrypts the deployer's own plain
	// secrets when it reads them.
	r := NewRunner(plan, testVault(t))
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

	if err := NewRunner(plan, nil).initPKI(); err != nil {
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
	if err := NewRunner(plan, nil).initPKI(); err != nil {
		t.Fatal(err)
	}
	certs := filepath.Join(plan.BaseDir(), "certs")
	certBefore := readFile(t, filepath.Join(certs, "cli.pem"))

	// Unchanged while both files are there.
	if err := NewRunner(plan, nil).initPKI(); err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(certs, "cli.pem")) != certBefore {
		t.Fatal("a fitting certificate was issued again")
	}

	if err := os.Remove(filepath.Join(certs, "cli-key.pem")); err != nil {
		t.Fatal(err)
	}
	if err := NewRunner(plan, nil).initPKI(); err != nil {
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
	if err := NewRunner(plan, vault).initPKI(); err != nil {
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
		// apply, "other" another CA, else the content.
		node       string
		failExists bool
		want       []string // parts of the error; none: no error
	}{
		{name: "a new cluster", state: "", node: ""},
		{name: "a new node of the cluster", state: "earlier", node: ""},
		{name: "the same CA", state: "earlier", node: "same"},
		{name: "the same configured CA", state: "configured", node: "same"},
		{name: "a file without a certificate", state: "", node: "not a certificate"},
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
			want: []string{"set up with another CA", "no CA rotation", filepath.Join("certs", "norca-ca.pem"), "nothing was changed"},
		},
		{
			name: "ca_cert_path names another CA", state: "configured", node: "other",
			want: []string{"set up with another CA", "no CA rotation", "security.pki.ca_cert_path", "nothing was changed"},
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
				if err := NewRunner(plan, nil).initPKI(); err != nil {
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
			r := NewRunner(plan, nil)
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
	r := NewRunner(plan, nil)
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
	r := NewRunner(plan, nil)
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
	b, err := r.issueLeaf(id)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustIssue(t *testing.T, r *Runner, id pki.Identity) []byte {
	t.Helper()
	return mustBundle(t, r, id).CertPEM
}
