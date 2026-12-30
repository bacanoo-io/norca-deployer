// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

// caPaths returns where the cluster CA is: the configured files, or
// certs/norca-ca.pem next to the plan.
func caPaths(plan *config.DeploymentPlan) (cert, key string, configured bool) {
	if p := plan.Security.PKI; p != nil && p.CACertPath != "" && p.CAKeyPath != "" {
		return plan.ResolveLocalPath(p.CACertPath), plan.ResolveLocalPath(p.CAKeyPath), true
	}
	cert, key = ownCAPaths(plan)
	return cert, key, false
}

// ownCAPaths returns where the CA is that the deployer keeps.
func ownCAPaths(plan *config.DeploymentPlan) (cert, key string) {
	dir := filepath.Join(plan.BaseDir(), "certs")
	return filepath.Join(dir, "norca-ca.pem"), filepath.Join(dir, "norca-ca-key.pem")
}

// initPKI loads or makes the CA and keeps it (loadPKI and savePKI).
func (r *Runner) initPKI() error {
	if err := r.loadPKI(); err != nil {
		return err
	}
	return r.savePKI()
}

// loadPKI loads the CA, or makes a new one when there is none (newCA). A new
// CA is kept by savePKI, after checkClusterCA found no node of another CA. A CA
// whose key is missing is loaded without it: checkCAKey then refuses an apply
// that has to issue a certificate. A run that only reads makes no CA.
func (r *Runner) loadPKI() error {
	if !r.plan.Security.TLSEnabled {
		return nil
	}
	td, err := r.plan.SPIFFETrustDomain()
	if err != nil {
		return err
	}
	r.trustDomain = td
	if done, err := r.loadRotatingCA(); done || err != nil {
		return err
	}

	caCert, caKey, configured := caPaths(r.plan)

	// A configured CA that cannot be loaded is an error: silently
	// generating a new one would split the cluster.
	if _, statErr := os.Stat(caCert); configured || statErr == nil {
		ca, noKey, err := r.readCA(caCert, caKey)
		if err != nil {
			return fmt.Errorf("failed to load the CA (%s): %w", caCert, err)
		}
		r.ca = ca
		if r.reading != nil {
			r.reading.noCAKey = noKey
		}
		r.printf("    Existing CA reused (%s)\n", caCert)
		switch {
		case noKey:
			r.printf("    [WARN] The key of the CA is missing (%s does not exist): this apply keeps the certificates and can issue none%s\n", caKey, r.keyHint())
		case !configured && r.reading == nil:
			if err := r.protectCAKey(r.secretStore(), caKey, ca); err != nil {
				return err
			}
		}
		r.checkCATrustDomain()
		r.warnCAExpiry(ca)
		return nil
	}
	r.newCA = true
	if r.reading != nil {
		r.reading.pending("the CA of the cluster")
		return nil
	}
	ca, err := pki.NewCA(r.plan.Metadata.Name, 10, td)
	if err != nil {
		return fmt.Errorf("failed to generate new CA: %w", err)
	}
	r.ca = ca
	return nil
}

// keyHint says what a user can do without the key of the CA of this run. A rotation of another CA
// is in the way of --lost-key.
func (r *Runner) keyHint() string {
	if r.caSet == nil && r.rotation != nil {
		return ""
	}
	if caCert, _, configured := caPaths(r.plan); r.restoring && configured {
		return ". If nobody has the key any more, name another CA in security.pki, or none, and run the restore again. The clients do not trust it before the restore gives it to them"
	} else if r.restoring {
		return ". If nobody has the key any more, move " + caCert + " into another directory too, and run the restore again. It then makes a new CA"
	}
	return keyHint(r.caSet)
}

// readCA loads a CA of the plan. noKey says that its key file does not exist:
// the CA is loaded by its certificate alone then. A run that only reads has no
// use for the key and does not open the file, so a key that it cannot decrypt
// does not stop it.
func (r *Runner) readCA(certPath, keyPath string) (ca *pki.CertificateAuthority, noKey bool, err error) {
	if r.reading != nil {
		ca, err = loadCACert(r.secretStore(), certPath)
		return ca, noLocalFile(keyPath), err
	}
	ca, err = loadCA(r.secretStore(), certPath, keyPath)
	if errors.Is(err, errNoCAKey) {
		ca, err = loadCACert(r.secretStore(), certPath)
		return ca, true, err
	}
	return ca, false, err
}

// certPEMOf is the certificate of a CA that the nodes get, a mark when the first
// apply makes the CA (nil).
func certPEMOf(ca *pki.CertificateAuthority) []byte {
	if ca == nil {
		return []byte(firstApply)
	}
	return ca.CertPEM
}

// savePKI writes the CA that loadPKI made, and issues the local client
// certificates of the plan.
func (r *Runner) savePKI() error {
	if r.reading != nil {
		return state.ErrReadOnly
	}
	if r.ca == nil {
		return nil
	}
	certsDir := filepath.Join(r.plan.BaseDir(), "certs")
	if r.newCA {
		caCert, caKey, _ := caPaths(r.plan)
		if err := os.MkdirAll(certsDir, 0700); err != nil {
			return fmt.Errorf("failed to create %s: %w", certsDir, err)
		}
		// Key first: a run cut off in between must not leave a certificate
		// without its key, which looks like a CA whose key was lost. A key
		// alone is no CA to loadPKI, so the next apply makes a new one.
		// Such a key can also be the only one of an old CA whose certificate somebody moved away.
		if info, err := os.Stat(caKey); err == nil && info.Mode().IsRegular() {
			aside, err := setAside(caKey)
			if err != nil {
				return err
			}
			r.printf("    [WARN] %s had no certificate beside it, so it is not the key of the new CA. It is kept in %s\n", caKey, aside)
		}
		plain, err := r.secretStore().WriteSecret(caKey, string(r.ca.KeyPEM))
		if err != nil {
			return fmt.Errorf("failed to save CA key: %w", err)
		}
		if err := os.WriteFile(caCert, r.ca.CertPEM, 0644); err != nil { //nolint:gosec // G306: a certificate is public
			return fmt.Errorf("failed to save CA certificate: %w", err)
		}
		r.warnPlainCAKey(plain, caKey)
		r.printf("    New internal mTLS CA generated (valid for 10 years)\n")
	}

	if r.withoutKey() {
		return nil // checkCAKey named those that are due
	}
	for _, c := range r.localClientCerts() {
		if err := r.issueLocalClientCert(c); err != nil {
			return err
		}
	}
	return nil
}

// withoutKey says that this step of a rotation cannot issue anything, as the key is lost.
func (r *Runner) withoutKey() bool { return r.caSet.cannotIssue() }

// checkCAKey refuses an apply that has to issue a certificate without the key
// of the CA, and says why each one is needed. It runs after the probe of the
// nodes and before the first change on any of them. A node that it lets pass
// needs none later in this apply either (certsCheckedAt).
func (r *Runner) checkCAKey(ts []*target) error {
	r.certsCheckedAt, r.firstCertEnd = time.Time{}, nil
	if r.ca == nil || r.ca.PrivateKey != nil || r.reading != nil && !r.reading.noCAKey {
		return nil
	}
	// Without the monotonic clock, as the end of a certificate has none.
	r.certsCheckedAt = time.Now().Round(0)
	var due, unknown []string
	var ends []certEnd
	ended, endedServers := 0, 0
	for _, t := range ts {
		if t.conn == nil || t.err != nil || t.leftOut {
			continue // not reached, or not of a limited run: this apply does not change it either
		}
		id, err := r.nodeIdentity(t)
		if err != nil {
			return err
		}
		certPath, keyPath := t.nodeCertPaths()
		why, err := r.certDue(t.notingEnd(certPath), certPath, keyPath, id)
		switch {
		case err != nil:
			unknown = append(unknown, fmt.Sprintf("node [%s]: %v", t.node.Host, err))
		case why != "":
			due = append(due, fmt.Sprintf("node [%s]: %s", t.node.Host, why))
			if !t.certEnd.IsZero() && !time.Now().Before(t.certEnd) {
				ended++
				if t.isMaster {
					endedServers++
				}
			}
		default:
			ends = append(ends, nodeCertEnd(t.node, t.certEnd))
		}
	}
	if r.withoutKey() {
		r.sayCertEnds(ends)
	}
	for _, c := range r.localClientCerts() {
		id, err := r.localClientIdentity(c)
		if err != nil {
			return err
		}
		why, err := r.certDue(os.ReadFile, c.certPath, c.keyPath, id)
		switch {
		case r.withoutKey():
			// No agent has it, and no run of the deployer uses it. So it is no reason to keep the old CA.
			if err != nil {
				why = err.Error()
			}
			if why != "" {
				r.printf("    [WARN] A client certificate on this computer is due, and only the step %q of the rotation issues it: %s\n", caIssue, why)
			}
		case err != nil:
			unknown = append(unknown, err.Error())
		case why != "":
			due = append(due, why)
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("the key of the CA is missing, and the deployer cannot tell whether a certificate must be issued "+
			"with it (nothing was changed):\n - %s", strings.Join(unknown, "\n - "))
	}
	if len(due) == 0 {
		return nil
	}
	caCert, caKey := r.signerPaths()
	if r.withoutKey() {
		more := endedText(ended, endedServers, len(r.plan.Inventory.Masters))
		if r.onlyMachinesMissing(ts) {
			more += ". The rotation waits only for machines outside the plan now. `norca-deployer pki rotate-ca --immediately` goes on to the " +
				"step \"issue\" without them, and they lose the cluster"
		}
		return fmt.Errorf("%w, and a new certificate must be issued (nothing was changed):\n - %s\n"+
			"The CA is %s, and its key %s is lost. Only the next CA can issue these certificates, from the step %q of the rotation on. "+
			"The step %q has to end before that, and it keeps the certificates of today. So take a new node out of the plan, give a server "+
			"its old addresses and names back, and apply again. After the step %q, change the plan as you want it%s",
			errNoCAKey, strings.Join(due, "\n - "), caCert, caKey, caIssue, caTrust, caIssue, more)
	}
	again := "apply again"
	if r.restoring {
		again = "run the restore again"
	}
	return fmt.Errorf("%w, and a new certificate must be issued (nothing was changed):\n - %s\n"+
		"The CA is %s, and its key %s does not exist. Put the key there, for example from a backup, and %s%s",
		errNoCAKey, strings.Join(due, "\n - "), caCert, caKey, again, r.keyHint())
}

// checkClusterCA refuses an apply whose CA is not the CA the nodes were set
// up with (the ca.pem of their TLS directory). The deployer has no CA
// rotation: an agent restarted with certificates of another CA is not
// trusted by the other agents and does not trust them ("x509: certificate
// signed by unknown authority", "No cluster leader"), so the rolling restart
// would cut the cluster apart one node at a time. It runs after the probe of
// the nodes and before the first change on any of them.
func (r *Runner) checkClusterCA(ts []*target) error {
	if r.caSet != nil {
		return r.checkRotatingCA(ts)
	}
	if !r.hasCA() {
		return nil
	}
	var others, unknown, more []string
	for _, t := range ts {
		if t.conn == nil || t.err != nil {
			continue // not reached: this apply does not change it either
		}
		path := joinPath(t.paths, t.paths.TLSDir, "ca.pem")
		certs, err := nodeCAs(t.conn, path)
		switch {
		case err != nil:
			unknown = append(unknown, fmt.Sprintf("node [%s]: %s: %v", t.node.Host, path, err))
		case len(certs) == 0:
		case r.ca == nil || !certs[0].Equal(r.ca.Certificate):
			// The first one signs. If it is another one, an apply cuts the node off from the rest.
			others = append(others, fmt.Sprintf("node [%s]: %s holds %s", t.node.Host, path, describeCAs(certs)))
		default:
			known := pemCertificates(r.ca.CertPEM)
			for _, c := range certs {
				if !slices.ContainsFunc(known, c.Equal) {
					more = append(more, fmt.Sprintf("node [%s]: %s holds %s too", t.node.Host, path, describeCA(c)))
				}
			}
		}
	}
	if len(more) > 0 {
		r.printf("    [WARN] Nodes trust a CA that this directory does not know, and an apply takes it from them. This directory can be "+
			"an old copy: when a rotation of the cluster CA runs, use the one in which `norca-deployer pki rotate-ca` ran: %s\n",
			strings.Join(more, "; "))
	}
	if len(unknown) > 0 {
		return fmt.Errorf("cannot tell which CA the nodes were set up with (nothing was changed):\n - %s",
			strings.Join(unknown, "\n - "))
	}
	if len(others) == 0 {
		return nil
	}

	caCert, _, configured := caPaths(r.plan)
	var b strings.Builder
	fmt.Fprintf(&b, "the nodes were set up with another CA than the one of this apply (nothing was changed):\n - %s\n",
		strings.Join(others, "\n - "))
	switch {
	case r.newCA:
		made := "would make a new CA"
		if r.ca != nil {
			made = "made a new CA (" + describeCA(r.ca.Certificate) + ")"
		}
		fmt.Fprintf(&b, "This apply has no local state: %s does not exist, so it %s, and with "+
			"gossip_encryption_key AUTO_GENERATE it would make a new gossip key. Agents restarted with them would be cut off "+
			"from the cluster. The CA, the gossip key and the management token of the cluster are in %s and %s next to the plan.\n",
			caCert, made, filepath.Dir(caCert), r.secretStore().Dir)
		b.WriteString("Do one of these:\n" +
			" - restore certs/ and .norca-deployer/ from a backup of the directory that set up the cluster;\n" +
			" - set security.pki.ca_cert_path and ca_key_path to the CA of the cluster (and security.gossip_encryption_key to its gossip key);\n" +
			" - decommission the nodes, or reset them (stop Norca and remove its configuration and data), to set up a new cluster.")
	default:
		source := "the CA of an earlier apply"
		if configured {
			source = "named by security.pki.ca_cert_path"
		}
		fmt.Fprintf(&b, "The CA of this apply is %s (%s, %s). Agents restarted with certificates of this CA would not be "+
			"trusted by the others.\n", caCert, describeCA(r.ca.Certificate), source)
		b.WriteString("Do one of these:\n" +
			" - use the CA of the cluster: security.pki.ca_cert_path and ca_key_path, or the certs/ of the directory that set up the cluster. " +
			"Then `norca-deployer pki rotate-ca` can replace it, one step in each apply;\n" +
			" - decommission the nodes, or reset them (stop Norca and remove its configuration and data), to set up a new cluster with this CA.")
	}
	if r.rotation != nil {
		fmt.Fprintf(&b, "\nThe rotation in %s is of another CA than the one of this plan.",
			filepath.Join(r.plan.BaseDir(), "certs", caRotationFile))
	}
	return errors.New(b.String())
}

// hasCA says whether the agents of the plan get certificates. A run that only reads has no CA
// yet when the first apply will make it.
func (r *Runner) hasCA() bool { return r.ca != nil || r.newCA }

// sharesCA says whether one of the certificates in the CA file of a machine is a CA of this plan,
// or of the rotation that runs: a node that was away has the CAs of an earlier step.
func (r *Runner) sharesCA(certs []*x509.Certificate) bool {
	if r.ca == nil {
		return false
	}
	own := pemCertificates(r.ca.CertPEM)
	if r.caSet != nil {
		own = append(own, r.rotation.old, r.rotation.next)
	}
	return slices.ContainsFunc(own, func(ca *x509.Certificate) bool { return slices.ContainsFunc(certs, ca.Equal) })
}

// nodeCAs returns the certificates of the CA file of a node: none when
// the file does not exist or holds no certificate, an error when the node
// cannot tell.
func nodeCAs(conn connector.Connector, path string) ([]*x509.Certificate, error) {
	data, _, err := readNodeFile(conn, path)
	return pemCertificates(data), err
}

// nodeCA returns the first certificate of nodeCAs, nil for none.
func nodeCA(conn connector.Connector, path string) (*x509.Certificate, error) {
	certs, err := nodeCAs(conn, path)
	if len(certs) == 0 {
		return nil, err
	}
	return certs[0], nil
}

// readNodeFile reads a file of a node that need not exist.
func readNodeFile(conn connector.Connector, path string) (data []byte, there bool, err error) {
	if there, err = conn.FileExists(path); err != nil || !there {
		return nil, false, err
	}
	data, err = conn.ReadFile(path)
	return data, true, err
}

// describeCAs is describeCA for the certificates of one file.
func describeCAs(certs []*x509.Certificate) string {
	var res []string
	for _, c := range certs {
		res = append(res, describeCA(c))
	}
	return strings.Join(res, " and ")
}

// describeCA names a CA certificate by its subject and its SHA-256
// fingerprint, as openssl x509 -fingerprint -sha256 prints it.
func describeCA(cert *x509.Certificate) string {
	return fmt.Sprintf("%q, SHA-256 fingerprint %s", cert.Subject.CommonName, colonFingerprint(cert))
}

func colonFingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	hexSum := strings.ToUpper(hex.EncodeToString(sum[:]))
	pairs := make([]string, 0, len(sum))
	for i := 0; i < len(hexSum); i += 2 {
		pairs = append(pairs, hexSum[i:i+2])
	}
	return strings.Join(pairs, ":")
}

// checkCATrustDomain reports a CA whose SPIFFE ID does not fit the plan. A
// CA without one is fine: the node and intermediate certificates carry the
// trust domain, and SPIFFE consumers search the chain from the
// leaf up.
func (r *Runner) checkCATrustDomain() {
	ids := pki.SPIFFEIDs(r.ca.Certificate)
	switch {
	case r.trustDomain == nil || len(ids) == 0:
	case ids[0] != r.trustDomain.String():
		r.printf("    [WARN] The CA carries %s, the plan's trust domain is %s; SPIFFE consumers may pick the CA's\n",
			ids[0], r.trustDomain)
	}
}

// spiffeID returns the SPIFFE ID spiffe://<td>/norca/<region>/<parts...>, or
// nil without SPIFFE.
func (r *Runner) spiffeID(parts ...string) (*url.URL, error) {
	if r.trustDomain == nil {
		return nil, nil
	}
	return pki.SPIFFEID(r.trustDomain, append([]string{"norca", r.plan.Metadata.Region}, parts...)...)
}

// localClientCert is a client certificate in certs/ next to the plan.
type localClientCert struct {
	certPath, keyPath string
	spiffeName        string // the end of its SPIFFE ID
}

// localClientCerts are the client certificates that the plan wants: the
// reusable one of the client pool for dynamic nodes, and one of the operator
// when the HTTP API requires client certificates.
func (r *Runner) localClientCerts() []localClientCert {
	dir := filepath.Join(r.plan.BaseDir(), "certs")
	cert := func(name, spiffeName string) localClientCert {
		return localClientCert{filepath.Join(dir, name+".pem"), filepath.Join(dir, name+"-key.pem"), spiffeName}
	}
	var res []localClientCert
	if p := r.plan.Security.PKI; p != nil && p.GenerateWorkerPoolCert {
		res = append(res, cert("client-pool", "client-pool"))
	}
	if r.plan.Security.VerifyHTTPSClient {
		res = append(res, cert("cli", "operator"))
	}
	return res
}

// localClientIdentity is the certificate identity of a local client
// certificate.
func (r *Runner) localClientIdentity(c localClientCert) (pki.Identity, error) {
	sid, err := r.spiffeID(c.spiffeName)
	if err != nil {
		return pki.Identity{}, err
	}
	return pki.ClientIdentity(r.plan.Metadata.Region).WithSPIFFE(sid), nil
}

// issueLocalClientCert issues a client certificate into certs/ once (again
// when it no longer fits, e.g. after enabling SPIFFE, or when its key file
// is missing or is not the key of the certificate).
func (r *Runner) issueLocalClientCert(c localClientCert) error {
	id, err := r.localClientIdentity(c)
	if err != nil {
		return err
	}
	bundle, err := r.renewLeaf(os.ReadFile, c.certPath, c.keyPath, id, c.certPath)
	if err != nil || bundle == nil {
		return err
	}
	// certs/ exists already only when this run made the CA: a configured
	// CA may be anywhere.
	dir := filepath.Dir(c.certPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("failed to create %s: %w", dir, err)
	}
	if err := os.WriteFile(c.keyPath, bundle.KeyPEM, 0600); err != nil {
		return err
	}
	if err := os.WriteFile(c.certPath, bundle.CertPEM, 0644); err != nil { //nolint:gosec // G306: a certificate is public
		return err
	}
	r.printf("    Client certificate generated (%s)\n", c.certPath)
	return nil
}

// leafYears is the validity of the node and local client certificates; a
// leaf never outlives its CA.
const leafYears = 3

// caExpiryWarning is the remaining validity of the CA below which apply
// warns: every leaf ends with the CA, and a rotation takes time.
const caExpiryWarning = 180 * 24 * time.Hour

// issueLeaf signs a node or local client certificate for leafYears, but
// never beyond the end of the CA (pki IssueFor clamps it). holder names the node
// or the file in the error of a CA without its key.
func (r *Runner) issueLeaf(id pki.Identity, holder string) (*pki.CertificateBundle, error) {
	if r.ca.PrivateKey == nil {
		caCert, _ := r.signerPaths()
		return nil, fmt.Errorf("no new certificate for %s: %w (CA %s)", holder, errNoCAKey, caCert)
	}
	return r.ca.IssueFor(id, time.Until(time.Now().AddDate(leafYears, 0, 0)))
}

// leafMinValidity is the remaining validity below which a leaf is issued
// again: certMinValidity, but less near the end of the CA. A new leaf
// cannot live longer than the CA, so issuing it would only restart the agent
// on every apply.
//
// After a checkCAKey without the key it is counted from the time of that check:
// a certificate that passes the limit while the apply runs is good for weeks, so
// it is no reason to stop in the middle.
//
// In a rotation with a lost key a certificate is kept until its end. Nobody can issue another one
// before the next step, and the cluster needs the time until then.
func (r *Runner) leafMinValidity() time.Duration {
	if r.withoutKey() {
		return 0
	}
	if at := r.certsCheckedAt; !at.IsZero() {
		return min(certMinValidity, r.ca.Certificate.NotAfter.Sub(at)-time.Hour) - time.Since(at)
	}
	return min(certMinValidity, time.Until(r.ca.Certificate.NotAfter)-time.Hour)
}

// unreadableError is the error of a file that is there and cannot be read.
type unreadableError struct {
	path string
	err  error
}

func (e *unreadableError) Error() string { return e.path + ": " + e.err.Error() }
func (e *unreadableError) Unwrap() error { return e.err }

// certDue says why the certificate at certPath must be issued, which is "" when
// it and its key can be kept for the identity. The error, an unreadableError,
// means that nobody can tell.
func (r *Runner) certDue(read func(string) ([]byte, error), certPath, keyPath string, id pki.Identity) (why string, err error) {
	cert, err := read(certPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return certPath + " does not exist", nil
	case err != nil:
		return "", &unreadableError{certPath, err}
	case !r.ca.Reusable(cert, id, r.leafMinValidity()):
		return certPath + " " + whyNotReusable(r.ca, cert, r.leafMinValidity()), nil
	}
	// The key must be the certificate's: an issue cut off after the key was
	// written, before the certificate, leaves another one.
	key, err := read(keyPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return keyPath + " does not exist", nil
	case err != nil:
		return "", &unreadableError{keyPath, err}
	}
	if !isKeyOf(cert, key) {
		return keyPath + " is not the key of " + certPath, nil
	}
	return "", nil
}

func isKeyOf(certPEM, keyPEM []byte) bool {
	_, err := tls.X509KeyPair(certPEM, keyPEM)
	return err == nil
}

// whyNotReusable says what is wrong with a certificate that Reusable refused.
// minValidity is the limit that Reusable had.
func whyNotReusable(ca *pki.CertificateAuthority, certPEM []byte, minValidity time.Duration) string {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return "holds no certificate"
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "holds no certificate"
	}
	if cert.CheckSignatureFrom(ca.Certificate) != nil {
		return "is not signed by the CA of the plan"
	}
	if why := notValidNow(cert); why != "" {
		return why
	}
	if left := time.Until(cert.NotAfter); left < minValidity {
		return fmt.Sprintf("ends in %d days", int(left.Hours()/24))
	}
	return "has other names than the plan gives it"
}

// notValidNow says why a certificate is not valid at this time, "" when it is.
func notValidNow(cert *x509.Certificate) string {
	switch now := time.Now(); {
	case now.Before(cert.NotBefore):
		return "is not valid yet"
	case now.After(cert.NotAfter):
		return "ended on " + cert.NotAfter.Format(time.DateOnly)
	}
	return ""
}

// renewLeaf issues the certificate at certPath when it is due (certDue), and
// returns nil when the one that is there is kept. With the key of the CA a file
// that cannot be read is replaced. holder is that of issueLeaf.
func (r *Runner) renewLeaf(read func(string) ([]byte, error), certPath, keyPath string, id pki.Identity, holder string) (*pki.CertificateBundle, error) {
	why, readErr := r.certDue(read, certPath, keyPath, id)
	if readErr == nil && why == "" {
		return nil, nil
	}
	if readErr != nil && r.ca.PrivateKey == nil {
		return nil, fmt.Errorf("the key of the CA is missing, and the deployer cannot tell whether %s needs a new certificate: %w", holder, readErr)
	}
	bundle, err := r.issueLeaf(id, holder)
	if errors.Is(err, errNoCAKey) {
		return nil, fmt.Errorf("%w; it is needed because %s%s", err, why, r.keyHint())
	}
	return bundle, err
}

// warnCAExpiry warns when the cluster CA ends within caExpiryWarning.
func (r *Runner) warnCAExpiry(ca *pki.CertificateAuthority) {
	next := "`norca-deployer pki rotate-ca` replaces it, one step in each apply"
	if r.caSet != nil {
		next = "finish the rotation that runs"
		if r.caSet.Step == caIssue || r.caSet.Step == caDrop {
			next += ", and begin another one before that day"
		}
	}
	r.warnExpiry(ca, "The CA", "the node certificates", next)
}

// warnExpiry warns when a CA ends within caExpiryWarning; leaves names the
// certificates that end with it, and next says what to do.
func (r *Runner) warnExpiry(ca *pki.CertificateAuthority, name, leaves, next string) {
	end := ca.Certificate.NotAfter
	if left := time.Until(end); left < caExpiryWarning {
		r.printf("    [WARN] %s expires on %s (in %d days), and %s end with it: %s\n",
			name, end.Format(time.DateOnly), int(left.Hours()/24), leaves, next)
	}
}

// nodeIdentity is the certificate identity of a node.
func (r *Runner) nodeIdentity(t *target) (pki.Identity, error) {
	role := config.RoleClient
	var id pki.Identity
	if t.isMaster {
		role = config.RoleMaster
		ips := []string{t.node.Host}
		if addr := cmp.Or(t.node.ClusterAddress, t.node.FoundAddress); addr != "" {
			ips = append(ips, addr)
		}
		var extraDNS []string
		if p := r.plan.Security.PKI; p != nil {
			ips = append(ips, p.ServerAdditionalIPSANs...)
			extraDNS = p.ServerAdditionalDNSSANs
		}
		id = pki.ServerIdentity(r.plan.Metadata.Region, ips, extraDNS)
		// A master that runs a client is dialled by the clients' direct
		// migration listener, which accepts only a peer named
		// client.<region>.norca: the one certificate of the agent carries
		// that name too. (The *.<region>.norca wildcard is not taken for it.)
		if t.needsClient() {
			id.DNS = append(id.DNS, pki.ClientIdentity(r.plan.Metadata.Region).CN)
		}
	} else {
		id = pki.ClientIdentity(r.plan.Metadata.Region)
	}
	kind := "client"
	if role == config.RoleMaster {
		kind = "server"
	}
	sid, err := r.spiffeID(kind, config.NodeKey(t.node))
	if err != nil {
		return id, err
	}
	return id.WithSPIFFE(sid), nil
}

// nodeCertNames returns the names of the certificate of the agent and of its
// key in the TLS directory of a node.
func (t *target) nodeCertNames() (cert, key string) {
	if t.isMaster {
		return "server.pem", "server-key.pem"
	}
	return "client.pem", "client-key.pem"
}

// nodeCertPaths returns where the certificate of the agent and its key are on a
// node.
func (t *target) nodeCertPaths() (cert, key string) {
	certName, keyName := t.nodeCertNames()
	return joinPath(t.paths, t.paths.TLSDir, certName), joinPath(t.paths, t.paths.TLSDir, keyName)
}

// provisionCertificates copies the CA and the node certificate. An existing
// certificate is kept while it fits the node's identity (names, SPIFFE ID,
// validity), so that an unchanged node is not restarted.
func (r *Runner) provisionCertificates(t *target) (bool, error) {
	conn, paths := t.conn, t.paths
	caPath := joinPath(paths, paths.TLSDir, "ca.pem")
	changed, err := connector.SyncFile(conn, caPath, r.trustedCAs(), 0644)
	if err != nil {
		return false, err
	}
	if p := t.preview(); p != nil && r.ca == nil {
		p.Explain(caPath, "made by the first apply")
	}
	id, err := r.nodeIdentity(t)
	if err != nil {
		return false, err
	}
	if t.isMaster && r.plan.HasDistrustedCAs() {
		bundle, err := distrustedBundle(r.plan)
		if err != nil {
			return false, err
		}
		c, err := connector.SyncFile(conn, joinPath(paths, paths.TLSDir, distrustedCAFile), bundle, 0644)
		if err != nil {
			return false, err
		}
		changed = changed || c
	}
	certPath, keyPath := t.nodeCertPaths()
	if p := t.preview(); p != nil {
		c, err := r.previewLeaf(p, certPath, keyPath, func() (string, error) {
			if r.ca == nil {
				return certPath + " does not exist", nil
			}
			return r.certDue(t.notingEnd(certPath), certPath, keyPath, id)
		})
		return changed || c, err
	}
	bundle, err := r.renewLeaf(conn.ReadFile, certPath, keyPath, id, "node ["+t.node.Host+"]")
	if err != nil {
		return false, err
	}
	if bundle == nil {
		return changed, nil
	}
	// Key first: the agent must never see a certificate without its key.
	if err := conn.CopyFile(bytes.NewReader(bundle.KeyPEM), keyPath, 0600); err != nil {
		return false, err
	}
	if err := conn.CopyFile(bytes.NewReader(bundle.CertPEM), certPath, 0644); err != nil {
		return false, err
	}
	certName, _ := t.nodeCertNames()
	r.printf("    -> [%s] Certificate %s issued\n", t.node.Host, certName)
	return true, nil
}

// clusterCA loads the cluster CA with its key, for a command that issues with
// it.
func clusterCA(plan *config.DeploymentPlan, vault *crypto.Vault) (*pki.CertificateAuthority, error) {
	store := state.OpenReadOnly(plan, vault)
	set, err := rotatingSet(plan, store)
	switch {
	case err != nil:
		return nil, err
	case set != nil && set.NoKey:
		return nil, fmt.Errorf("cluster CA (%s): %w: %s does not exist%s", set.CertPath, errNoCAKey, set.KeyPath, keyHint(set))
	case set != nil:
		return set.Signer, nil
	}
	caCert, caKey, _ := caPaths(plan)
	ca, err := loadCA(store, caCert, caKey)
	switch {
	case errors.Is(err, errNoCAKey):
		return nil, fmt.Errorf("cluster CA (%s): %w%s", caCert, err, keyHint(nil))
	case err != nil:
		return nil, fmt.Errorf("cluster CA (%s): %w (run apply first)", caCert, err)
	}
	return ca, nil
}

// NodeCAOptions are the settings of `pki issue-node-ca`.
type NodeCAOptions struct {
	Vault  *crypto.Vault // decrypts the CA key; nil without a master key
	Region string        // default: the region of the plan
	Days   int           // validity in days; DefaultNodeCADays when neither Days nor Years is set
	Years  int           // validity in years; not together with Days
	Force  bool
}

// DefaultNodeCADays is the validity of a node CA when none is given. The
// validity bounds what a stolen node CA key is worth (there is no
// revocation), so it is short; the operator rotates the node CA well before.
const DefaultNodeCADays = 180

// IssueNodeCA signs the name-constrained intermediate CA of a region with
// which an operator issues the certificates of nodes that come up by
// themselves (see pki.IssueNodeCA for the limits). Written to
// certs/node-ca-<region>.pem, node-ca-<region>-key.pem (0600) and
// node-ca-<region>-chain.pem (intermediate + root, the file an agent loads as
// its certificate after the leaf).
func IssueNodeCA(plan *config.DeploymentPlan, o NodeCAOptions) ([]string, error) {
	if o.Region == "" {
		o.Region = plan.Metadata.Region
	}
	if o.Region == "" {
		return nil, fmt.Errorf("no region: set --region or metadata.region in the plan")
	}
	if o.Days < 0 || o.Years < 0 {
		return nil, fmt.Errorf("the validity must be positive")
	}
	if o.Days > 0 && o.Years > 0 {
		return nil, fmt.Errorf("give the validity in days or in years, not both")
	}
	validity := time.Duration(DefaultNodeCADays) * 24 * time.Hour
	switch {
	case o.Days > 0:
		validity = time.Duration(o.Days) * 24 * time.Hour
	case o.Years > 0:
		validity = time.Until(time.Now().AddDate(o.Years, 0, 0))
	}
	ca, err := clusterCA(plan, o.Vault)
	if err != nil {
		return nil, err
	}
	bundle, err := signNodeCA(plan, ca, o.Region, validity)
	if err != nil {
		return nil, err
	}

	files := nodeCAFiles(plan, o.Region)
	if !o.Force {
		for _, f := range files {
			if _, err := os.Stat(f); err == nil {
				return nil, fmt.Errorf("%s already exists (use --force to replace the node CA)", f)
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(files[0]), 0700); err != nil {
		return nil, err
	}
	for i, data := range [][]byte{bundle.CertPEM, bundle.KeyPEM, slices.Concat(bundle.CertPEM, ca.CertPEM)} {
		mode := os.FileMode(0644)
		if i == 1 {
			mode = 0600
		}
		if err := os.WriteFile(files[i], data, mode); err != nil {
			return nil, err
		}
	}
	return files, nil
}

// nodeCAFiles are the files of the node CA of a region: the certificate, the key and the chain.
func nodeCAFiles(plan *config.DeploymentPlan, region string) []string {
	prefix := filepath.Join(plan.BaseDir(), "certs", "node-ca-"+region)
	return []string{prefix + ".pem", prefix + "-key.pem", prefix + "-chain.pem"}
}

func signNodeCA(plan *config.DeploymentPlan, ca *pki.CertificateAuthority, region string, validity time.Duration) (*pki.CertificateBundle, error) {
	td, err := plan.SPIFFETrustDomain()
	if err != nil {
		return nil, err
	}
	return ca.IssueNodeCA(fmt.Sprintf("%s %s Node CA", plan.Metadata.Name, region), region, validity, td)
}

var intermediateNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// IntermediateOptions are the settings of `pki issue-intermediate`.
type IntermediateOptions struct {
	Vault      *crypto.Vault // decrypts the CA key; nil without a master key
	Name       string        // file prefix and part of the subject, e.g. "mesh"
	Years      int
	MaxPathLen int // CA levels allowed below the intermediate
	Force      bool
}

// IssueIntermediate signs an intermediate CA with the cluster CA, for a PKI
// that must chain up to it. It carries
// the plan's SPIFFE trust domain. Written to certs/<name>-ca.pem,
// <name>-ca-key.pem (0600) and <name>-ca-chain.pem (intermediate + root).
func IssueIntermediate(plan *config.DeploymentPlan, o IntermediateOptions) ([]string, error) {
	if !intermediateNameRe.MatchString(o.Name) {
		return nil, fmt.Errorf("name %q must be lower case letters, digits and '-'", o.Name)
	}
	if o.Years <= 0 || o.MaxPathLen < 0 {
		return nil, fmt.Errorf("years must be positive and the path length not negative")
	}
	ca, err := clusterCA(plan, o.Vault)
	if err != nil {
		return nil, err
	}
	td, err := plan.SPIFFETrustDomain()
	if err != nil {
		return nil, err
	}

	dir := filepath.Join(plan.BaseDir(), "certs")
	files := []string{
		filepath.Join(dir, o.Name+"-ca.pem"),
		filepath.Join(dir, o.Name+"-ca-key.pem"),
		filepath.Join(dir, o.Name+"-ca-chain.pem"),
	}
	if !o.Force {
		for _, f := range files {
			if _, err := os.Stat(f); err == nil {
				return nil, fmt.Errorf("%s already exists (use --force to replace the intermediate)", f)
			}
		}
	}
	// norca-pki does not clamp an intermediate to its CA: refuse one that
	// would outlive it, as pki.IssueNodeCA does.
	if end := time.Now().AddDate(o.Years, 0, 0); end.After(ca.Certificate.NotAfter) {
		return nil, fmt.Errorf("the cluster CA expires on %s, before the intermediate would (%s): give fewer --years",
			ca.Certificate.NotAfter.Format(time.DateOnly), end.Format(time.DateOnly))
	}
	bundle, err := ca.IssueIntermediate(fmt.Sprintf("%s %s Intermediate CA", plan.Metadata.Name, o.Name), o.Years, o.MaxPathLen, td)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	chain := append(append([]byte{}, bundle.CertPEM...), ca.CertPEM...)
	for i, data := range [][]byte{bundle.CertPEM, bundle.KeyPEM, chain} {
		mode := os.FileMode(0644)
		if i == 1 {
			mode = 0600
		}
		if err := os.WriteFile(files[i], data, mode); err != nil {
			return nil, err
		}
	}
	return files, nil
}

// secretStore is the store that reads and writes the secret files of the
// deployer (the CA key among them): encrypted when a master key is available.
// Before a run opened its store nothing is written.
func (r *Runner) secretStore() *state.Store {
	if r.store != nil {
		return r.store
	}
	return state.OpenReadOnly(r.plan, r.vault)
}

// errNoCAKey is the error of what needs the key of a CA whose key file does not
// exist. A key file that is there and cannot be used is another error.
var errNoCAKey = errors.New("the key of the CA is missing")

// loadCA loads the CA; the key file may be encrypted with the master key. When
// the certificate is there and the key file is not, the error is errNoCAKey.
// It never rewrites the key file: a configured one is the user's, and the
// generated one is encrypted by protectCAKey.
func loadCA(store *state.Store, certPath, keyPath string) (*pki.CertificateAuthority, error) {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read CA certificate file: %w", err)
	}
	key, ok, err := store.ReadUserSecret(keyPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read CA key file: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s does not exist", errNoCAKey, keyPath)
	}
	return pki.ParseCA(certPEM, []byte(key))
}

// loadCACert loads a CA by its certificate alone. It tells whether a certificate
// can be kept (Reusable), and has no PrivateKey to issue one.
func loadCACert(store *state.Store, certPath string) (*pki.CertificateAuthority, error) {
	certPEM, err := store.ReadUserFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read CA certificate file: %w", err)
	}
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return nil, errors.New("invalid CA certificate PEM format")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	return &pki.CertificateAuthority{Certificate: cert, CertPEM: certPEM}, nil
}

// protectCAKey encrypts the key of a CA that the deployer generated and that
// is still in plain text, once a master key is available. A key file named in
// the plan (ca_key_path) is the user's and is never rewritten.
func (r *Runner) protectCAKey(store *state.Store, keyPath string, ca *pki.CertificateAuthority) error {
	data, err := os.ReadFile(keyPath)
	if err != nil {
		return err
	}
	if strings.HasPrefix(strings.TrimSpace(string(data)), crypto.EncryptedPrefix) {
		return nil
	}
	if !store.HasMasterKey() {
		r.warnPlainCAKey(true, keyPath)
		return nil
	}
	if _, err := store.WriteSecret(keyPath, string(ca.KeyPEM)); err != nil {
		return fmt.Errorf("failed to encrypt the CA key: %w", err)
	}
	r.printf("    CA key %s encrypted with the master key\n", keyPath)
	return nil
}

func (r *Runner) warnPlainCAKey(plain bool, keyPath string) {
	if plain {
		r.printf("    [WARN] The CA key is stored UNENCRYPTED in %s (create a master key with 'secret create-key')\n", keyPath)
	}
}

// distrustedCAFile is the file of the distrusted CAs in the TLS directory of
// a server.
const distrustedCAFile = "distrusted-ca.pem"

// distrustedBundle reads the PEM files of security.pki.distrusted_ca_files
// into one file. Every file must hold at least one certificate: a list that
// is set must be in force.
func distrustedBundle(plan *config.DeploymentPlan) ([]byte, error) {
	var out []byte
	for _, f := range plan.Security.PKI.DistrustedCAFiles {
		path := plan.ResolveLocalPath(f)
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("security.pki.distrusted_ca_files: %w", err)
		}
		n := 0
		for rest := data; ; {
			var block *pem.Block
			block, rest = pem.Decode(rest)
			if block == nil {
				break
			}
			if block.Type != "CERTIFICATE" {
				continue
			}
			if _, err := x509.ParseCertificate(block.Bytes); err != nil {
				return nil, fmt.Errorf("security.pki.distrusted_ca_files: %s: %w", path, err)
			}
			out = append(out, pem.EncodeToMemory(block)...)
			n++
		}
		if n == 0 {
			return nil, fmt.Errorf("security.pki.distrusted_ca_files: no certificate in %s", path)
		}
	}
	return out, nil
}
