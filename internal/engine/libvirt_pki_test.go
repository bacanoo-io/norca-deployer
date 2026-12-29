// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

const libvirtMigrationPlan = `
metadata: {name: prod, region: eu}
release: {version: v0.2.0}
security:
  tls_enabled: true
libvirt:
  migration: {enabled: true}
inventory:
  masters:
    - host: 10.0.0.1
      hostname: s1
  clients:
    - host: 10.0.0.4
      hostname: vm-01
      cluster_address: 10.1.0.4
    - host: 10.0.0.5
`

func libvirtCAFiles(plan *config.DeploymentPlan) (cert, key string) {
	cert, key, _ = libvirtCAPaths(plan)
	return cert, key
}

func parseCertPEM(t *testing.T, data []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(data)
	if block == nil {
		t.Fatalf("no PEM block in %q", data)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// libvirtDN is the DN of a certificate as Go renders it (RFC 4514: the
// last RDN first).
func libvirtDN(cert *x509.Certificate) string {
	return cert.Subject.String()
}

// derOrderDN is the DN of a certificate in the order of its DER encoding
// (the first RDN first), as GnuTLS may render it for tls_allowed_dn_list.
func derOrderDN(t *testing.T, cert *x509.Certificate) string {
	t.Helper()
	var seq pkix.RDNSequence
	if _, err := asn1.Unmarshal(cert.RawSubject, &seq); err != nil {
		t.Fatal(err)
	}
	names := map[string]string{"2.5.4.3": "CN", "2.5.4.10": "O", "2.5.4.11": "OU"}
	var parts []string
	for _, rdn := range seq {
		for _, atv := range rdn {
			parts = append(parts, names[atv.Type.String()]+"="+atv.Value.(string))
		}
	}
	return strings.Join(parts, ",")
}

func libvirtRunner(t *testing.T, plan *config.DeploymentPlan, vault *crypto.Vault) *Runner {
	t.Helper()
	r := storeRunner(plan, vault)
	if err := r.loadLibvirtCA(); err != nil {
		t.Fatal(err)
	}
	if err := r.saveLibvirtCA(); err != nil {
		t.Fatal(err)
	}
	return r
}

// libvirtClient is a Debian 12 client of the plan whose key files have
// the group and mode of TLSSteps.
func libvirtClient(plan *config.DeploymentPlan, i int) *target {
	conn := connector.NewFakeConnector()
	conn.Responses["stat -c "] = keyStat("libvirt-qemu")
	return &target{node: &plan.Inventory.Clients[i], conn: conn, facts: libvirtFacts("debian", "12", "amd64")}
}

// keyStat is what stat prints for the key copies when QEMU's belong to
// group.
func keyStat(group string) string {
	var b strings.Builder
	for _, k := range libvirtHostKeyCopies {
		if strings.HasPrefix(k, "/etc/pki/qemu/") {
			b.WriteString(k + " " + group + " 640\n")
		} else {
			b.WriteString(k + " root 600\n")
		}
	}
	return b.String()
}

func TestLibvirtCANewPerRegion(t *testing.T) {
	plan := loadPlan(t, libvirtMigrationPlan)
	vault := testVault(t)
	r := libvirtRunner(t, plan, vault)

	certPath, keyPath := libvirtCAFiles(plan)
	dir := filepath.Join(plan.BaseDir(), "certs")
	if certPath != filepath.Join(dir, "libvirt-ca-eu.pem") || keyPath != filepath.Join(dir, "libvirt-ca-eu-key.pem") {
		t.Fatalf("CA paths %s, %s", certPath, keyPath)
	}
	if got := readFile(t, keyPath); !strings.HasPrefix(got, crypto.EncryptedPrefix) || strings.Contains(got, "PRIVATE KEY") {
		t.Fatalf("the libvirt CA key is not encrypted:\n%s", got)
	}
	if info, err := os.Stat(keyPath); err != nil || (os.PathSeparator == '/' && info.Mode().Perm() != 0o600) {
		t.Fatalf("key file: %v %v", info, err)
	}
	first := parseCertPEM(t, []byte(readFile(t, certPath)))
	if first.Subject.CommonName != "prod libvirt eu Root CA" || !first.IsCA {
		t.Fatalf("CA subject %q, IsCA %t", first.Subject.CommonName, first.IsCA)
	}
	if years := first.NotAfter.Sub(first.NotBefore).Hours() / 24 / 365; years < 9.9 || years > 10.1 {
		t.Fatalf("CA validity %.1f years", years)
	}
	if r.libvirtCA == nil || r.libvirtCA.Certificate.SerialNumber.Cmp(first.SerialNumber) != 0 {
		t.Fatal("the runner does not hold the written CA")
	}

	again := libvirtRunner(t, plan, vault)
	if again.libvirtCA.Certificate.SerialNumber.Cmp(first.SerialNumber) != 0 {
		t.Fatal("a second load made a new libvirt CA")
	}
}

func TestLibvirtCAConfiguredPair(t *testing.T) {
	ca, err := pki.NewCA("operator libvirt", 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "lv.pem"), filepath.Join(dir, "lv-key.pem")
	if err := os.WriteFile(certPath, ca.CertPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, ca.KeyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, p := range []string{certPath, keyPath} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	plan := loadPlan(t, strings.Replace(libvirtMigrationPlan, "migration: {enabled: true}",
		"migration: {enabled: true, ca_cert_path: '"+filepath.ToSlash(certPath)+"', ca_key_path: '"+filepath.ToSlash(keyPath)+"'}", 1))

	r := libvirtRunner(t, plan, testVault(t))
	if r.libvirtCA.Certificate.SerialNumber.Cmp(ca.Certificate.SerialNumber) != 0 {
		t.Fatal("the configured CA was not loaded")
	}
	for _, p := range []string{certPath, keyPath} {
		info, err := os.Stat(p)
		if err != nil || !info.ModTime().Equal(old) {
			t.Fatalf("%s was rewritten: %v %v", p, info.ModTime(), err)
		}
	}
	if readFile(t, keyPath) != string(ca.KeyPEM) {
		t.Fatal("the configured key was changed")
	}
	if _, err := os.Stat(filepath.Join(plan.BaseDir(), "certs", "libvirt-ca-eu.pem")); !os.IsNotExist(err) {
		t.Fatalf("a region CA was made next to the configured one: %v", err)
	}
}

func TestLibvirtCANotCreatedWithoutMigration(t *testing.T) {
	for name, yaml := range map[string]string{
		"no block":      strings.Replace(libvirtMigrationPlan, "libvirt:\n  migration: {enabled: true}\n", "", 1),
		"migration off": strings.Replace(libvirtMigrationPlan, "migration: {enabled: true}", "migration: {enabled: false}", 1),
	} {
		t.Run(name, func(t *testing.T) {
			plan := loadPlan(t, yaml)
			r := libvirtRunner(t, plan, nil)
			if r.libvirtCA != nil {
				t.Fatal("a libvirt CA without migration")
			}
			matches, _ := filepath.Glob(filepath.Join(plan.BaseDir(), "certs", "libvirt-ca-*"))
			if len(matches) > 0 {
				t.Fatalf("files without migration: %v", matches)
			}
		})
	}
}

func TestHostCertificateSubjectAndSANs(t *testing.T) {
	plan := loadPlan(t, libvirtMigrationPlan)
	r := libvirtRunner(t, plan, nil)
	certPEM, keyPEM, reissued, err := r.libvirtHostCert(libvirtClient(plan, 0), "10.30.0.4")
	if err != nil || !reissued || len(keyPEM) == 0 {
		t.Fatalf("reissued=%t key=%d err=%v", reissued, len(keyPEM), err)
	}
	cert := parseCertPEM(t, certPEM)
	s := cert.Subject
	if s.CommonName != "vm-01" || !slices.Equal(s.OrganizationalUnit, []string{"libvirt-eu"}) || !slices.Equal(s.Organization, []string{"prod"}) {
		t.Fatalf("subject %s", s)
	}
	var ips []string
	for _, ip := range cert.IPAddresses {
		ips = append(ips, ip.String())
	}
	for _, want := range []string{"10.0.0.4", "10.1.0.4", "10.30.0.4", "127.0.0.1"} {
		if !slices.Contains(ips, want) {
			t.Fatalf("IP SANs %v lack %s", ips, want)
		}
	}
	for _, want := range []string{"vm-01", "localhost"} {
		if !slices.Contains(cert.DNSNames, want) {
			t.Fatalf("DNS SANs %v lack %s", cert.DNSNames, want)
		}
	}
	if !slices.Contains(cert.ExtKeyUsage, x509.ExtKeyUsageServerAuth) || !slices.Contains(cert.ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
		t.Fatalf("ExtKeyUsage %v", cert.ExtKeyUsage)
	}
	if cert.NotAfter.After(r.libvirtCA.Certificate.NotAfter) {
		t.Fatal("the host certificate outlives the libvirt CA")
	}
}

func TestHostCertificateWithoutHostname(t *testing.T) {
	plan := loadPlan(t, libvirtMigrationPlan)
	r := libvirtRunner(t, plan, nil)
	certPEM, _, _, err := r.libvirtHostCert(libvirtClient(plan, 1), "10.0.0.5")
	if err != nil {
		t.Fatal(err)
	}
	cert := parseCertPEM(t, certPEM)
	if cert.Subject.CommonName != "10.0.0.5" {
		t.Fatalf("CN %q", cert.Subject.CommonName)
	}
	if !slices.ContainsFunc(cert.IPAddresses, func(ip net.IP) bool { return ip.String() == "10.0.0.5" }) {
		t.Fatalf("IP SANs %v lack 10.0.0.5", cert.IPAddresses)
	}

	patterns := AllowedDN(plan)
	// libvirt (GnuTLS) renders the peer DN in the order of its encoding:
	// the lab logged "Peer DN is O=lab-libvirt,OU=libvirt-r1,CN=nt-r1-dc2"
	// (Debian 12, libvirt 9.0.0, GnuTLS 3.7.9), and the container pair on
	// Rocky 9 refused the RFC 4514 order. One entry, in that order.
	want := []string{"O=prod,OU=libvirt-eu,CN=*"}
	if !slices.Equal(patterns, want) {
		t.Fatalf("AllowedDN = %q, want %q", patterns, want)
	}
	if ok, err := path.Match(patterns[0], derOrderDN(t, cert)); err != nil || !ok {
		t.Errorf("the DER-order DN %q does not match %q (%v)", derOrderDN(t, cert), patterns[0], err)
	}
	if ok, _ := path.Match(patterns[0], libvirtDN(cert)); ok {
		t.Errorf("the RFC 4514 DN %q matches %q", libvirtDN(cert), patterns[0])
	}
	// Another region or plan matches neither.
	for _, dn := range []string{"CN=10.0.0.5,OU=libvirt-us,O=prod", "O=other,OU=libvirt-eu,CN=10.0.0.5", "CN=client.eu.norca"} {
		for _, p := range patterns {
			if ok, _ := path.Match(p, dn); ok {
				t.Errorf("%q matches %q", p, dn)
			}
		}
	}
}

func TestHostCertificateNotSignedByClusterCA(t *testing.T) {
	plan := loadPlan(t, libvirtMigrationPlan)
	r := libvirtRunner(t, plan, nil)
	if err := r.initPKI(); err != nil {
		t.Fatal(err)
	}
	certPEM, _, _, err := r.libvirtHostCert(libvirtClient(plan, 0), "10.30.0.4")
	if err != nil {
		t.Fatal(err)
	}
	cert := parseCertPEM(t, certPEM)
	cluster := x509.NewCertPool()
	cluster.AddCert(r.ca.Certificate)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: cluster, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err == nil {
		t.Fatal("the host certificate verifies against the cluster CA")
	}
	own := x509.NewCertPool()
	own.AddCert(r.libvirtCA.Certificate)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: own, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		t.Fatalf("the host certificate does not verify against the libvirt CA: %v", err)
	}
}

// placeHostCert puts every copy of a host certificate and its key on the
// fake node, as the TLS steps write them.
func placeHostCert(conn *connector.FakeConnector, certPEM, keyPEM []byte) {
	for _, p := range libvirtHostCertCopies {
		conn.Files[p] = certPEM
	}
	for _, p := range libvirtHostKeyCopies {
		conn.Files[p] = keyPEM
	}
}

func TestHostCertificateReuse(t *testing.T) {
	plan := loadPlan(t, libvirtMigrationPlan)
	r := libvirtRunner(t, plan, nil)
	if err := r.initPKI(); err != nil {
		t.Fatal(err)
	}
	tg := libvirtClient(plan, 0)
	certPEM, keyPEM, _, err := r.libvirtHostCert(tg, "10.30.0.4")
	if err != nil {
		t.Fatal(err)
	}
	conn := tg.conn.(*connector.FakeConnector)
	placeHostCert(conn, certPEM, keyPEM)

	got, gotKey, reissued, err := r.libvirtHostCert(tg, "10.30.0.4")
	if err != nil || reissued || string(got) != string(certPEM) || gotKey != nil {
		t.Fatalf("a fitting certificate: reissued=%t same=%t key=%d err=%v", reissued, string(got) == string(certPEM), len(gotKey), err)
	}
	if _, _, reissued, err := r.libvirtHostCert(tg, "10.30.0.9"); err != nil || !reissued {
		t.Fatalf("a new migration address: reissued=%t err=%v", reissued, err)
	}

	// Every copy must be there: one missing reissues.
	for _, p := range append(append([]string{}, libvirtHostCertCopies...), libvirtHostKeyCopies...) {
		placeHostCert(conn, certPEM, keyPEM)
		delete(conn.Files, p)
		if _, key, reissued, err := r.libvirtHostCert(tg, "10.30.0.4"); err != nil || !reissued || key == nil {
			t.Errorf("%s missing: reissued=%t key=%d err=%v", p, reissued, len(key), err)
		}
	}
	if len(libvirtHostCertCopies) != 4 || len(libvirtHostKeyCopies) != 4 {
		t.Fatalf("copies %v %v", libvirtHostCertCopies, libvirtHostKeyCopies)
	}

	// A certificate that does not fit is reissued.
	id := libvirtIdentity(plan, tg.node, "10.30.0.4")
	validity := 3 * 365 * 24 * time.Hour
	misfits := map[string]func() (*pki.CertificateBundle, error){
		"the cluster CA": func() (*pki.CertificateBundle, error) { return r.ca.IssueFor(id, validity) },
		"another OU": func() (*pki.CertificateBundle, error) {
			other := id
			other.OrganizationalUnit = []string{"libvirt-us"}
			return r.libvirtCA.IssueFor(other, validity)
		},
		"another O": func() (*pki.CertificateBundle, error) {
			other := id
			other.Organization = []string{"staging"}
			return r.libvirtCA.IssueFor(other, validity)
		},
		"30 days left": func() (*pki.CertificateBundle, error) {
			return r.libvirtCA.IssueFor(id, 30*24*time.Hour)
		},
		"another CN": func() (*pki.CertificateBundle, error) {
			other := id
			other.CN = "vm-old"
			return r.libvirtCA.IssueFor(other, validity)
		},
	}
	for name, issue := range misfits {
		b, err := issue()
		if err != nil {
			t.Fatal(err)
		}
		placeHostCert(conn, b.CertPEM, b.KeyPEM)
		if _, key, reissued, err := r.libvirtHostCert(tg, "10.30.0.4"); err != nil || !reissued || key == nil {
			t.Errorf("%s: reissued=%t key=%d err=%v", name, reissued, len(key), err)
		}
	}
}

// failingConn is a fake node whose reads of one path fail.
type failingConn struct {
	*connector.FakeConnector
	path string
}

func (c failingConn) FileExists(p string) (bool, error) {
	if p == c.path {
		return false, errors.New("ssh: connection reset")
	}
	return c.FakeConnector.FileExists(p)
}

func (c failingConn) ReadFile(p string) ([]byte, error) {
	if p == c.path {
		return nil, errors.New("ssh: connection reset")
	}
	return c.FakeConnector.ReadFile(p)
}

// A node that cannot tell whether its certificate fits is an error, not a
// reason to reissue it.
func TestHostCertificateProbeErrors(t *testing.T) {
	plan := loadPlan(t, libvirtMigrationPlan)
	r := libvirtRunner(t, plan, nil)
	tg := libvirtClient(plan, 0)
	certPEM, keyPEM, _, err := r.libvirtHostCert(tg, "10.30.0.4")
	if err != nil {
		t.Fatal(err)
	}
	fake := tg.conn.(*connector.FakeConnector)
	placeHostCert(fake, certPEM, keyPEM)
	for _, p := range []string{libvirtServerCertPath, libvirtServerKeyPath, "/etc/pki/qemu/client-key.pem"} {
		tg.conn = failingConn{FakeConnector: fake, path: p}
		if _, _, reissued, err := r.libvirtHostCert(tg, "10.30.0.4"); err == nil || reissued {
			t.Errorf("%s unreadable: reissued=%t err=%v", p, reissued, err)
		}
	}
}

func libvirtCATargets(plan *config.DeploymentPlan) []*target {
	var ts []*target
	for i := range plan.Inventory.Masters {
		ts = append(ts, &target{node: &plan.Inventory.Masters[i], isMaster: true, conn: connector.NewFakeConnector()})
	}
	for i := range plan.Inventory.Clients {
		ts = append(ts, libvirtClient(plan, i))
	}
	return ts
}

// A region CA made by this apply while a VM host trusts another one would
// split the hosts silently: the apply is refused before the CA is written.
func TestLibvirtCACheckRefusesAnotherCA(t *testing.T) {
	plan := loadPlan(t, libvirtMigrationPlan)
	r := storeRunner(plan, nil)
	if err := r.loadLibvirtCA(); err != nil {
		t.Fatal(err)
	}
	other, err := pki.NewCA("prod libvirt eu", 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := libvirtCATargets(plan)
	ts[2].conn.(*connector.FakeConnector).Files[libvirtHostCAPath] = other.CertPEM
	err = r.checkLibvirtCA(ts)
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") || !strings.Contains(err.Error(), "node [10.0.0.5]") ||
		!strings.Contains(err.Error(), "ca_cert_path") {
		t.Fatalf("err = %v", err)
	}
	// The key of the CA is in certs/, and the master key is in neither directory of the deployer.
	if strings.Contains(err.Error(), ".norca-deployer/") || !strings.Contains(err.Error(), "restore certs/ from a backup") ||
		!strings.Contains(err.Error(), "the same master key (.norca-deployer.key, --secret-key-file, --secret-key or NORCA_DEPLOYER_SECRET_KEY)") {
		t.Errorf("the way out does not name the places: %v", err)
	}
	if matches, _ := filepath.Glob(filepath.Join(plan.BaseDir(), "certs", "libvirt-ca-*")); len(matches) > 0 {
		t.Fatalf("files written: %v", matches)
	}
	checkAdoptedCAWayOut(t, err)

	// A host that cannot tell is refused too.
	ts = libvirtCATargets(plan)
	ts[1].conn = failingConn{FakeConnector: ts[1].conn.(*connector.FakeConnector), path: libvirtHostCAPath}
	if err := r.checkLibvirtCA(ts); err == nil || !strings.Contains(err.Error(), "cannot tell") {
		t.Fatalf("unreadable CA file: %v", err)
	}
}

// I4 of the final review: turning migration off never removes a CA copy
// the deployer adopted or an operator placed, so the refusal names the
// files to remove by hand; otherwise the next apply refuses the leftover
// copy as a file it did not write.
func checkAdoptedCAWayOut(t *testing.T, err error) {
	t.Helper()
	const want = "remove /etc/pki/CA/cacert.pem (and /etc/pki/qemu/ca-cert.pem) on the host by hand"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("no way out for an adopted CA copy:\n%v", err)
	}
}

// A CA of an earlier apply (or ca_cert_path) that the hosts do not trust
// is refused with the same ways out.
func TestLibvirtCACheckRefusesKnownCA(t *testing.T) {
	plan := loadPlan(t, libvirtMigrationPlan)
	r := libvirtRunner(t, plan, nil)
	other, err := pki.NewCA("prod libvirt eu", 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := libvirtCATargets(plan)
	ts[2].conn.(*connector.FakeConnector).Files[libvirtHostCAPath] = other.CertPEM
	err = r.checkLibvirtCA(ts)
	if err == nil || !strings.Contains(err.Error(), "no libvirt CA rotation") {
		t.Fatalf("err = %v", err)
	}
	checkAdoptedCAWayOut(t, err)
}

func TestLibvirtCACheckPasses(t *testing.T) {
	plan := loadPlan(t, libvirtMigrationPlan)
	r := libvirtRunner(t, plan, nil)
	ts := libvirtCATargets(plan)
	if err := r.checkLibvirtCA(ts); err != nil {
		t.Fatalf("hosts without the file: %v", err)
	}
	for _, tg := range ts[1:] {
		tg.conn.(*connector.FakeConnector).Files[libvirtHostCAPath] = r.libvirtCA.CertPEM
	}
	if err := r.checkLibvirtCA(ts); err != nil {
		t.Fatalf("hosts with the same CA: %v", err)
	}
	// The master is no VM host: its file is not the region's CA.
	other, _ := pki.NewCA("x", 1, nil)
	ts[0].conn.(*connector.FakeConnector).Files[libvirtHostCAPath] = other.CertPEM
	if err := r.checkLibvirtCA(ts); err != nil {
		t.Fatalf("a node libvirt does not select: %v", err)
	}
	// Without migration there is nothing to check.
	if err := storeRunner(plan, nil).checkLibvirtCA(ts); err != nil {
		t.Fatal(err)
	}
}

// The copies must agree with each other and the key with the certificate;
// a node whose key files cannot be read is an error, not a reissue.
func TestHostCertificateReuseConsistency(t *testing.T) {
	plan := loadPlan(t, libvirtMigrationPlan)
	r := libvirtRunner(t, plan, nil)
	tg := libvirtClient(plan, 0)
	conn := tg.conn.(*connector.FakeConnector)
	certPEM, keyPEM, _, err := r.libvirtHostCert(tg, "10.30.0.4")
	if err != nil {
		t.Fatal(err)
	}
	other, otherKey, _, err := r.libvirtHostCert(tg, "10.30.0.4")
	if err != nil {
		t.Fatal(err)
	}
	reissued := func() bool {
		t.Helper()
		_, key, re, err := r.libvirtHostCert(tg, "10.30.0.4")
		if err != nil {
			t.Fatal(err)
		}
		return re && key != nil
	}
	placeHostCert(conn, certPEM, keyPEM)
	if reissued() {
		t.Fatal("a consistent set is reissued")
	}
	conn.Files["/etc/pki/qemu/client-cert.pem"] = other
	if !reissued() {
		t.Error("a certificate copy of another certificate is kept")
	}
	placeHostCert(conn, certPEM, keyPEM)
	conn.Files["/etc/pki/libvirt/private/clientkey.pem"] = otherKey
	if !reissued() {
		t.Error("a key copy of another key is kept")
	}
	placeHostCert(conn, other, keyPEM)
	if !reissued() {
		t.Error("a key of another certificate is kept")
	}
	placeHostCert(conn, certPEM, keyPEM)
	conn.Responses["stat -c "] = keyStat("root")
	if !reissued() {
		t.Error("a QEMU key of group root is kept")
	}
	delete(conn.Responses, "stat -c ")
	conn.Failures["stat -c "] = errors.New("ssh: connection reset")
	if _, _, re, err := r.libvirtHostCert(tg, "10.30.0.4"); err == nil || re {
		t.Fatalf("an unreadable key file: reissued=%t err=%v", re, err)
	}
}
