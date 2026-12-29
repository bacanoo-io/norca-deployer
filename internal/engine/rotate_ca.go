// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

// The command pki rotate-ca. It changes files on this machine only, and connects no node.

// RotateCAOptions are the settings of pki rotate-ca.
type RotateCAOptions struct {
	// CACert and CAKey are the files of the next CA when the plan names the CA of today. In
	// every other cluster the deployer makes the next CA.
	CACert, CAKey string
	// Immediately: one apply does all steps, for a CA whose key was stolen. It waits for no
	// machine that it cannot see, so somebody must have said yes (Yes).
	Immediately, Yes bool
	// LostKey: nobody has the key of the CA any more.
	LostKey bool
	// Cancel gives up the rotation that was prepared.
	Cancel bool
}

// CARotationReport is a rotation of the cluster CA for a user.
type CARotationReport struct {
	// Step is prepared, trust, issue, drop or cancel.
	Step      string
	Old, Next CAInfo
	StartedAt time.Time
	// Configured: the plan names the files of the CA.
	Configured, Immediately, LostKey bool
	// Regions are those that use the CA, as far as this directory knows.
	Regions []string
	// Files are the files of the rotation. PlainKey: the key of the next CA is not encrypted.
	Files    []string
	PlainKey bool
	// Ended: the rotation was given up, and no node knows about it. It has no files any more.
	Ended bool
	// Warnings are what can stop the rotation or make it of little use.
	Warnings []string
}

// CAInfo names a CA. Fingerprint is that of openssl x509 -fingerprint -sha256.
type CAInfo struct {
	Name, Fingerprint string
	NotAfter          time.Time
}

func caInfo(cert *x509.Certificate) CAInfo {
	return CAInfo{Name: cert.Subject.CommonName, Fingerprint: colonFingerprint(cert), NotAfter: cert.NotAfter}
}

func (f caRotationFiles) report(rot *caRotation) *CARotationReport {
	res := &CARotationReport{
		Step: string(rot.Step), Old: caInfo(rot.old), Next: caInfo(rot.next), StartedAt: rot.StartedAt,
		Configured: rot.Configured, Immediately: rot.Immediately, LostKey: rot.LostKey,
		Regions: slices.Sorted(maps.Keys(rot.Regions)),
	}
	for _, path := range []string{f.state, f.nextCert, f.nextKey, f.newKey(rot)} {
		if !noLocalFile(path) {
			res.Files = append(res.Files, path)
		}
	}
	for _, path := range []string{f.nextKey, f.newKey(rot)} {
		if !noLocalFile(path) {
			encrypted, err := beginsEncrypted(path)
			res.PlainKey = res.PlainKey || err == nil && !encrypted
		}
	}
	if path := f.missingNextKey(rot); path != "" {
		res.Warnings = append(res.Warnings, fmt.Sprintf("The key of the next CA is missing (%s), and the rotation cannot go on "+
			"without it. Restore the file from a backup%s", path, rot.cancelHint()))
	}
	if rot.other {
		res.Warnings = append(res.Warnings, fmt.Sprintf("This plan has another CA (%s), so its nodes have no part in the rotation", f.planCert))
	}
	return res
}

// missingNextKey is the path of the key of the next CA when the rotation needs it and it is not
// there.
func (f caRotationFiles) missingNextKey(rot *caRotation) string {
	paths := []string{f.nextKey, f.newKey(rot)}
	switch {
	case rot.Step == caCancel, rot.Step == caDrop && rot.Configured && rot.other: // nobody knows its path
		return ""
	case rot.Step == caDrop:
		_, key := f.ofTheCA(rot)
		paths = []string{key, f.nextKey}
	}
	for _, path := range paths {
		if !noLocalFile(path) {
			return ""
		}
	}
	return paths[0]
}

// ShowCARotation returns the rotation of the cluster CA, nil when there is none. It changes
// nothing.
func ShowCARotation(plan *config.DeploymentPlan, vault *crypto.Vault) (*CARotationReport, error) {
	files := newCARotationFiles(plan, state.OpenReadOnly(plan, vault), true)
	rot, err := files.read()
	if rot == nil || err != nil {
		return nil, err
	}
	return files.report(rot), nil
}

// RotateCA prepares the rotation of the cluster CA: it makes the next CA, or takes the one of
// the options, and writes the state. The CA of today stays the one of the cluster. With Cancel
// it gives up a rotation. A rotation that could not end well is refused here, before a node
// knows about it.
//
// With Immediately and without Yes the error is ErrNotAgreed when nothing else is in the way.
func RotateCA(plan *config.DeploymentPlan, vault *crypto.Vault, o RotateCAOptions, now time.Time) (*CARotationReport, error) {
	if err := o.Check(); err != nil {
		return nil, err
	}
	files := newCARotationFiles(plan, state.New(plan, vault), false)
	if noLocalFile(files.state) { // the files of a rotation that runs have these names
		if err := o.notACopy(files.nextCert, files.nextKey); err != nil {
			return nil, err
		}
	}
	certPath, _, _ := caPaths(plan)
	switch {
	case !plan.Security.TLSEnabled:
		return nil, errors.New("the cluster has no CA to rotate: security.tls_enabled is not set in the plan")
	case o.Cancel && files.none():
		return nil, errNoCARotation
	case files.none() && noLocalFile(certPath):
		return nil, fmt.Errorf("there is no CA to rotate: %s does not exist, and the first apply makes it", certPath)
	}
	unlock, err := files.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	rot, err := files.readEnded()
	if rot != nil && rot.ended && !o.Cancel {
		rot = nil
	}
	switch {
	case err != nil:
		return nil, err
	case rot != nil && rot.other:
		return nil, fmt.Errorf("the plan has another CA (%s) than the rotation in %s, which goes %s", certPath, files.state, rot.describe())
	case o.Cancel:
		return files.giveUp(rot)
	case rot != nil:
		return nil, errCARotationRuns(rot, files.state)
	}

	old, err := files.caOfToday(plan, o.LostKey)
	if err != nil {
		return nil, err
	}
	next, err := files.nextCAOf(plan, old, o, now)
	if err != nil {
		return nil, err
	}
	rot = newCARotation(old, next, now)
	if err := o.notACopy(files.newKey(rot)); err != nil {
		return nil, err
	}
	_, _, rot.Configured = caPaths(plan)
	rot.Immediately, rot.LostKey = o.Immediately, o.LostKey
	if err := rot.notDistrusted(plan); err != nil {
		return nil, err
	}
	regions, err := regionsOfTheCA(plan, vault)
	if err != nil {
		return nil, err
	}
	for _, region := range regions {
		rot.Regions[region] = &caRegion{}
	}
	if o.Immediately && !o.Yes {
		return nil, ErrNotAgreed
	}
	if err := files.prepare(rot, next.KeyPEM); err != nil {
		return nil, err
	}
	res := files.report(rot)
	res.Warnings = append(res.Warnings, rot.warnings(now)...)
	return res, nil
}

// oldCALeft is how long the steps of a rotation can wait for machines that the deployer does not
// see, such as those of node scaling.
const oldCALeft = 60 * 24 * time.Hour

// warnings are about dates that make a rotation of little use.
func (rot *caRotation) warnings(now time.Time) []string {
	var res []string
	end, oldEnd := rot.next.NotAfter, rot.old.NotAfter
	if left := oldEnd.Sub(now); left < oldCALeft && !rot.Immediately {
		res = append(res, fmt.Sprintf("The CA of today ends on %s (in %d days), and the agents lose the cluster then. The steps of a "+
			"rotation wait for machines that are not in the plan, which can take up to %d days. If that is too long, begin again: "+
			"`norca-deployer pki rotate-ca --cancel`, and then pki rotate-ca with --immediately, which waits for no machine",
			oldEnd.Format(time.DateOnly), int(left.Hours()/24), int(oldCALeft.Hours()/24)))
	}
	if left := end.Sub(now); left < caExpiryWarning || end.Before(oldEnd) {
		res = append(res, fmt.Sprintf("The next CA ends on %s (in %d days), and the CA of today on %s. The certificates end with "+
			"their CA, so the cluster needs another rotation before that day",
			end.Format(time.DateOnly), int(left.Hours()/24), oldEnd.Format(time.DateOnly)))
	}
	return res
}

// ErrNotAgreed is the error of a rotation with Immediately that nobody said yes to. All else is
// right, so it is time to ask.
var ErrNotAgreed = errors.New("--immediately cuts off every machine that is not in the plan, and nobody agreed to it: " +
	"answer the question with yes, or give --yes")

var errNoCARotation = errors.New("there is no rotation of the cluster CA")

func errCARotationRuns(rot *caRotation, path string) error {
	return fmt.Errorf("a rotation of the cluster CA has begun already on %s and is at the step %q (%s): %s%s",
		rot.StartedAt.Format(time.DateOnly), rot.Step, path, rot.describe(), rot.cancelHint())
}

// cancelHint is the end of an error about a rotation that can still be given up.
func (rot *caRotation) cancelHint() string {
	if !slices.Contains(caStepsAfter[rot.Step], caCancel) {
		return ""
	}
	return ". `norca-deployer pki rotate-ca --cancel` gives the rotation up"
}

// Check is the error of options that do not go together.
func (o RotateCAOptions) Check() error {
	if err := errors.Join(config.CheckPath("--ca-cert", o.CACert), config.CheckPath("--ca-key", o.CAKey)); err != nil {
		return err
	}
	switch {
	case o.Cancel && (o.CACert != "" || o.CAKey != "" || o.Immediately || o.LostKey):
		return errors.New("--cancel gives up a rotation and goes with no option of a new one")
	case (o.CACert == "") != (o.CAKey == ""):
		return errors.New("--ca-cert and --ca-key name the two files of the next CA, and one of them is missing")
	case o.Yes && !o.Immediately:
		return errors.New("--yes goes with --immediately only")
	}
	return nil
}

// notACopy is the error of a next CA in a file that has the name of a copy which the rotation
// makes: it would write over the file of the user, and remove it.
func (o RotateCAOptions) notACopy(copies ...string) error {
	for _, f := range []struct{ flag, path string }{{"--ca-cert", o.CACert}, {"--ca-key", o.CAKey}} {
		if slices.ContainsFunc(copies, func(path string) bool { return sameLocalFile(f.path, path) }) {
			return fmt.Errorf("%s %s: the rotation makes a copy of the next CA with this name, and removes it at the end. "+
				"Give your files another name, and begin again", f.flag, f.path)
		}
	}
	return nil
}

// giveUp ends a rotation that no node knows about, or lets the next apply take the next CA from
// the nodes.
func (f caRotationFiles) giveUp(rot *caRotation) (*CARotationReport, error) {
	switch {
	case rot == nil:
		return nil, errNoCARotation
	case rot.ended:
		res := f.report(rot)
		res.Ended = true
		return res, nil
	case rot.Step == caCancel:
		return nil, fmt.Errorf("the rotation of the cluster CA is given up already (%s), and the next apply ends it: it went %s",
			f.state, rot.describe())
	case !slices.Contains(caStepsAfter[rot.Step], caCancel):
		return nil, fmt.Errorf("the rotation of the cluster CA cannot be cancelled any more: at the step %q the agents have "+
			"certificates of the next CA. It goes %s", rot.Step, rot.describe())
	}
	if err := f.cancel(rot); err != nil {
		return nil, err
	}
	res := f.report(rot)
	res.Ended = rot.NotBegun
	return res, nil
}

// caOfToday is the CA that the rotation replaces, with its key unless that is lost.
func (f caRotationFiles) caOfToday(plan *config.DeploymentPlan, lostKey bool) (*pki.CertificateAuthority, error) {
	certPath, keyPath, _ := caPaths(plan)
	ca, err := caOfFile(f.store, certPath, func(first *x509.Certificate) string {
		return fmt.Sprintf("keep only the one that signs (%s) once no certificate of another one is in use, run an apply, and begin again",
			describeCA(first))
	})
	if err != nil {
		return nil, fmt.Errorf("the CA of the cluster %s: %w", certPath, err)
	}
	if why := notValidNow(ca.Certificate); why != "" {
		return nil, fmt.Errorf("the CA of the cluster %s %s: no agent trusts its certificates now, so there is nothing that a rotation can keep up",
			certPath, why)
	}
	withKey, err := f.withKey(ca, keyPath)
	switch {
	case err == nil && lostKey:
		return nil, fmt.Errorf("the key of the CA of the cluster is not lost, it is in %s: leave --lost-key out", keyPath)
	case errors.Is(err, state.ErrNoMasterKey): // it can be good
		return nil, fmt.Errorf("the key of the CA of the cluster: %w", err)
	case err != nil && lostKey:
		return ca, nil
	case errors.Is(err, errNoCAKey):
		return nil, fmt.Errorf("the CA of the cluster: %w. Put it there, for example from a backup. If nobody has it any more, "+
			"--lost-key replaces the CA without it", err)
	case err != nil:
		return nil, fmt.Errorf("the key of the CA of the cluster %s: %w", keyPath, err)
	}
	return withKey, nil
}

// caOfFile reads the certificate of a CA. The nodes get the file as it is, so it must have
// nothing else. keep says what a user does with a file that has more certificates.
func caOfFile(store *state.Store, path string, keep func(first *x509.Certificate) string) (*pki.CertificateAuthority, error) {
	data, err := store.ReadUserFile(path)
	if err != nil {
		return nil, err
	}
	if bytes.Contains(data, []byte("PRIVATE KEY")) {
		return nil, errors.New("it has a private key too, and every node gets this file: it must have the certificate alone")
	}
	switch certs := pemCertificates(data); len(certs) {
	case 0:
		return nil, errors.New("it has no certificate")
	case 1:
		return &pki.CertificateAuthority{Certificate: certs[0], CertPEM: data}, nil
	default:
		return nil, fmt.Errorf("it has %d certificates, and a rotation replaces one CA by one other: %s", len(certs), keep(certs[0]))
	}
}

// nextCAOf returns the next CA: the one of the options for a CA that the plan names, and a new
// one otherwise.
func (f caRotationFiles) nextCAOf(plan *config.DeploymentPlan, old *pki.CertificateAuthority, o RotateCAOptions, now time.Time) (*pki.CertificateAuthority, error) {
	td, err := plan.SPIFFETrustDomain()
	if err != nil {
		return nil, err
	}
	certPath, _, configured := caPaths(plan)
	switch {
	case configured && o.CACert == "":
		return nil, fmt.Errorf("the plan names the CA of the cluster (security.pki.ca_cert_path, %s), so the next one is yours too: "+
			"give its files with --ca-cert and --ca-key", certPath)
	case !configured && o.CACert != "":
		return nil, errors.New("--ca-cert and --ca-key are for a CA that the plan names with security.pki.ca_cert_path: " +
			"the deployer made the CA of this cluster, and it makes the next one")
	case !configured:
		next, err := makeNextCA(plan.Metadata.Name, old.Certificate, td, now)
		if err == nil {
			err = checkNextCA(plan, td, old.Certificate, next, now)
		}
		if err != nil {
			return nil, fmt.Errorf("the next CA: %w", err)
		}
		return next, nil
	}
	next, err := caOfFile(f.store, o.CACert, func(*x509.Certificate) string {
		return "keep only the one that --ca-key belongs to, and begin again"
	})
	if err != nil {
		return nil, fmt.Errorf("--ca-cert %s: %w", o.CACert, err)
	}
	if next, err = f.withKey(next, o.CAKey); err != nil {
		return nil, fmt.Errorf("--ca-key %s: %w", o.CAKey, err)
	}
	if err := checkNextCA(plan, td, old.Certificate, next, now); err != nil {
		return nil, fmt.Errorf("--ca-cert %s: %w", o.CACert, err)
	}
	return next, nil
}

// makeNextCA makes a CA for the rotation. Its name has the year, as both CAs would have the
// same name otherwise.
func makeNextCA(cluster string, old *x509.Certificate, td *url.URL, now time.Time) (*pki.CertificateAuthority, error) {
	ca, err := pki.NewCA(cluster, 10, td)
	if err != nil {
		return nil, err
	}
	template := *ca.Certificate
	template.RawSubject = nil // the new name counts
	template.Subject.CommonName += fmt.Sprintf(" %d", now.UTC().Year())
	if template.Subject.CommonName == old.Subject.CommonName {
		template.Subject.CommonName += "-2"
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, ca.PrivateKey.Public(), ca.PrivateKey)
	if err != nil {
		return nil, err
	}
	return pki.ParseCA(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), ca.KeyPEM)
}

// nextCALeft is how long a next CA must be valid. The steps of a rotation can take weeks, and
// once the next CA signs there is no way back.
const nextCALeft = 30 * 24 * time.Hour

// checkNextCA is the error of a CA that cannot follow the old one, or whose certificates the
// agents of the plan would not accept.
func checkNextCA(plan *config.DeploymentPlan, td *url.URL, old *x509.Certificate, next *pki.CertificateAuthority, now time.Time) error {
	cert := next.Certificate
	switch {
	case cert.Equal(old):
		return errors.New("it is the CA of today")
	case next.PrivateKey.PublicKey.Equal(old.PublicKey):
		return errors.New("it has the key of the CA of today: who has the old key could sign for it too")
	case !cert.BasicConstraintsValid || !cert.IsCA || cert.KeyUsage != 0 && cert.KeyUsage&x509.KeyUsageCertSign == 0:
		return errors.New("it is no CA that can sign certificates")
	}
	if why := notValidNow(cert); why != "" {
		return errors.New("it " + why)
	}
	if left := cert.NotAfter.Sub(now); left < nextCALeft {
		return fmt.Errorf("it ends on %s, in %d days: take a CA that is valid for at least %d days, as the steps of a rotation can take weeks",
			cert.NotAfter.Format(time.DateOnly), int(left.Hours()/24), int(nextCALeft.Hours()/24))
	}
	return tryCA(plan, td, next)
}

// tryCA issues the certificates of the plan with a CA and verifies them as an agent does it. A
// CA of a user can have limits that no other look at it finds.
func tryCA(plan *config.DeploymentPlan, td *url.URL, ca *pki.CertificateAuthority) error {
	r := &Runner{plan: plan, trustDomain: td}
	roots := x509.NewCertPool()
	roots.AddCert(ca.Certificate)
	try := func(what string, signer *pki.CertificateAuthority, id pki.Identity, below *x509.CertPool) error {
		bundle, err := signer.IssueFor(id, time.Hour)
		if err != nil {
			return fmt.Errorf("it cannot issue a certificate for %s: %w", what, err)
		}
		leaf, err := parseCertificatePEM(bundle.CertPEM)
		if err == nil {
			_, err = leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: below, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
		}
		if err != nil {
			return fmt.Errorf("an agent does not trust the certificate that it issues for %s: %w", what, err)
		}
		return nil
	}
	for i := range plan.Inventory.Masters {
		n := &plan.Inventory.Masters[i]
		id, err := r.nodeIdentity(&target{node: n, isMaster: true})
		if err == nil {
			err = try("the server "+config.NodeKey(n), ca, id, nil)
		}
		if err != nil {
			return err
		}
	}
	client, err := r.localClientIdentity(localClientCert{spiffeName: "operator"})
	if err == nil {
		err = try("a client", ca, client, nil)
	}
	if err != nil || plan.NodeScaling == nil || !plan.NodeScaling.Enabled {
		return err
	}
	const nodeCA = "a machine with the node CA of node scaling"
	bundle, err := ca.IssueNodeCA("test", plan.Metadata.Region, 2*time.Hour, td)
	if err != nil {
		return fmt.Errorf("it cannot issue a certificate for %s: %w", nodeCA, err)
	}
	below, err := pki.ParseCA(bundle.CertPEM, bundle.KeyPEM)
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	pool.AddCert(below.Certificate)
	return try(nodeCA, below, client, pool)
}

// notDistrusted is the error of a plan that tells the servers to refuse a CA that the step of
// the rotation needs.
func (rot *caRotation) notDistrusted(plan *config.DeploymentPlan) error {
	if !plan.HasDistrustedCAs() {
		return nil
	}
	bundle, err := distrustedBundle(plan)
	if err != nil {
		return err
	}
	for _, cert := range pemCertificates(bundle) {
		switch {
		case cert.Equal(rot.old) && rot.Step != caDrop:
			return fmt.Errorf("security.pki.distrusted_ca_files has the old CA (%s): the servers would refuse the agents that still have "+
				"its certificates. Take it out of the plan until the rotation has ended", describeCA(cert))
		case cert.Equal(rot.next) && rot.Step != caCancel:
			return fmt.Errorf("security.pki.distrusted_ca_files has the next CA (%s)", describeCA(cert))
		}
	}
	return nil
}

// regionsOfTheCA are the region of the plan and those with a node in the lists of installed
// nodes beside it.
func regionsOfTheCA(plan *config.DeploymentPlan, vault *crypto.Vault) ([]string, error) {
	store := state.OpenReadOnly(plan, vault)
	regions := map[string]bool{plan.Metadata.Region: true}
	entries, err := os.ReadDir(store.Dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("the lists of installed nodes: %w", err)
	}
	for _, e := range entries {
		region, isJSON := strings.CutSuffix(e.Name(), ".json")
		region, isNodes := strings.CutPrefix(region, "nodes-")
		if !isJSON || !isNodes {
			continue
		}
		// Where the disk does not tell the two apart, it is one region, whose name the plan now
		// writes in other letters.
		if own := plan.Metadata.Region; strings.EqualFold(region, own) && sameLocalFile(store.Path(e.Name()), store.Path("nodes-"+own+".json")) {
			region = own
		}
		installed, err := store.LoadInstalled(region)
		if err != nil {
			return nil, fmt.Errorf("the installed nodes of the region %q, which can use this CA too: %w", region, err)
		}
		if len(installed.Nodes) > 0 {
			regions[region] = true
		}
	}
	return slices.Sorted(maps.Keys(regions)), nil
}
