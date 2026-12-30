// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"cmp"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

// The CA of the VM hosts of a region and their certificates (live
// migration of the libvirt block). The CA is separate from the cluster CA:
// libvirt trusts every certificate its CA signs (up to the DN list), and
// a certificate of the cluster or of a node CA must never open a libvirt
// connection.

// Where a VM host keeps the libvirt CA, its certificate and its key
// (design §7.3): the daemon's server and client copies under
// /etc/pki/libvirt, QEMU's under /etc/pki/qemu.
// The paths are those libvirt.TLSSteps writes; the first copy of each is
// the daemon's server certificate and key.
const libvirtHostCAPath = libvirt.CACertPath

var (
	libvirtHostCertCopies = libvirt.HostCertPaths()
	libvirtHostKeyCopies  = libvirt.HostKeyPaths()
	libvirtServerCertPath = libvirtHostCertCopies[0]
	libvirtServerKeyPath  = libvirtHostKeyCopies[0]
)

// libvirtCAYears is the validity of a libvirt CA the deployer makes.
const libvirtCAYears = 10

// libvirtCAPaths returns where the libvirt CA of the plan's region is: the
// configured files (libvirt.migration.ca_cert_path and ca_key_path), or
// certs/libvirt-ca-<region>.pem next to the plan.
func libvirtCAPaths(plan *config.DeploymentPlan) (cert, key string, configured bool) {
	if l := plan.Libvirt; l != nil && l.Migration != nil && l.Migration.CACertPath != "" && l.Migration.CAKeyPath != "" {
		return plan.ResolveLocalPath(l.Migration.CACertPath), plan.ResolveLocalPath(l.Migration.CAKeyPath), true
	}
	prefix := filepath.Join(plan.BaseDir(), "certs", "libvirt-ca-"+plan.Metadata.Region)
	return prefix + ".pem", prefix + "-key.pem", false
}

// loadLibvirtCA loads the libvirt CA of the region, or makes a new one when
// there is none; saveLibvirtCA keeps a new one. Only with migration on. A run
// that only reads makes none, and does without the key.
func (r *Runner) loadLibvirtCA() error {
	if !r.plan.Libvirt.MigrationOn() {
		return nil
	}
	caCert, caKey, configured := libvirtCAPaths(r.plan)
	// A configured CA that cannot be loaded is an error: a new one would
	// cut the VM hosts that have the old one off from the new ones.
	if _, statErr := os.Stat(caCert); configured || statErr == nil {
		ca, noKey, err := r.readCA(caCert, caKey)
		if noKey && err == nil {
			err = fmt.Errorf("%w: %s does not exist", errNoCAKey, caKey)
			if r.reading != nil {
				r.reading.refuse(fmt.Errorf("libvirt CA (nothing was changed): failed to load the libvirt CA (%s): %w", caCert, err))
				err = nil
			}
		}
		if err != nil {
			return fmt.Errorf("failed to load the libvirt CA (%s): %w", caCert, err)
		}
		if !configured && r.reading == nil {
			if err := r.protectCAKey(r.secretStore(), caKey, ca); err != nil {
				return err
			}
		}
		r.libvirtCA = ca
		r.printf("    Existing libvirt CA reused (%s)\n", caCert)
		r.warnExpiry(ca, "The libvirt CA "+caCert, "the VM host certificates", "the deployer has no libvirt CA rotation")
		return nil
	}
	r.newLibvirtCA = true
	if r.reading != nil {
		r.reading.pending("the libvirt CA of region " + r.plan.Metadata.Region)
		return nil
	}
	ca, err := pki.NewCA(fmt.Sprintf("%s libvirt %s", r.plan.Metadata.Name, r.plan.Metadata.Region), libvirtCAYears, nil)
	if err != nil {
		return fmt.Errorf("failed to generate the libvirt CA: %w", err)
	}
	r.libvirtCA = ca
	return nil
}

// saveLibvirtCA writes the libvirt CA that loadLibvirtCA made: the key
// 0600 and encrypted with the master key when there is one, then the
// certificate 0644. Key first: loadLibvirtCA takes an existing certificate
// for an existing CA, so a run cut off in between must not leave a
// certificate without its key.
func (r *Runner) saveLibvirtCA() error {
	if r.reading != nil {
		return state.ErrReadOnly
	}
	if r.libvirtCA == nil || !r.newLibvirtCA {
		return nil
	}
	caCert, caKey, _ := libvirtCAPaths(r.plan)
	if err := os.MkdirAll(filepath.Dir(caCert), 0o700); err != nil {
		return fmt.Errorf("failed to create %s: %w", filepath.Dir(caCert), err)
	}
	plain, err := r.secretStore().WriteSecret(caKey, string(r.libvirtCA.KeyPEM))
	if err != nil {
		return fmt.Errorf("failed to save the libvirt CA key: %w", err)
	}
	if err := os.WriteFile(caCert, r.libvirtCA.CertPEM, 0o644); err != nil { //nolint:gosec // G306: a certificate is public
		return fmt.Errorf("failed to save the libvirt CA certificate: %w", err)
	}
	r.warnPlainCAKey(plain, caKey)
	r.newLibvirtCA = false
	r.printf("    New libvirt CA of region %s generated (%s, valid for %d years)\n",
		r.plan.Metadata.Region, caCert, libvirtCAYears)
	return nil
}

// libvirtIdentity is the certificate identity of a VM host: CN its
// hostname, else its host; OU libvirt-<region>; O the plan's name; the
// host's names and addresses, its migration address and the loopback as
// SANs. pki issues it with server and client authentication.
func libvirtIdentity(plan *config.DeploymentPlan, node *config.NodeConfig, migrationAddr string) pki.Identity {
	cn := node.Hostname
	if cn == "" {
		cn = node.Host
	}
	id := pki.Identity{
		CN:                 cn,
		Organization:       []string{plan.Metadata.Name},
		OrganizationalUnit: []string{"libvirt-" + plan.Metadata.Region},
	}
	seenDNS := map[string]bool{}
	addDNS := func(name string) {
		if name != "" && !seenDNS[name] {
			seenDNS[name] = true
			id.DNS = append(id.DNS, name)
		}
	}
	seenIP := map[string]bool{}
	addAddr := func(a string) {
		ip := net.ParseIP(a)
		switch {
		case a == "":
		case ip == nil:
			addDNS(a) // a host given by name
		case !seenIP[ip.String()]:
			seenIP[ip.String()] = true
			id.IPs = append(id.IPs, ip)
		}
	}
	addDNS(node.Hostname)
	addDNS("localhost")
	for _, a := range []string{node.Host, cmp.Or(node.ClusterAddress, node.FoundAddress), migrationAddr, "127.0.0.1"} {
		addAddr(a)
	}
	return id
}

// AllowedDN returns the tls_allowed_dn_list patterns of the plan's region:
// any CN under OU libvirt-<region> and O <metadata.name>, in the order of
// the certificate's encoding (O, OU, CN), which is the order libvirt
// (GnuTLS) renders the peer DN in: its log has "Peer DN is
// O=prod,OU=libvirt-eu,CN=client-01" (Debian 12, libvirt 9.0.0,
// GnuTLS 3.7.9), and on Rocky 9 the RFC 4514 order alone was refused.
func AllowedDN(plan *config.DeploymentPlan) []string {
	ou, o := "libvirt-"+plan.Metadata.Region, plan.Metadata.Name
	return []string{fmt.Sprintf("O=%s,OU=%s,CN=*", o, ou)}
}

// libvirtHostCert returns the certificate of a VM host. The certificate on
// the node is kept when libvirtReusableCert says so: then reissued is
// false, certPEM is the node's certificate and keyPEM is nil, and the
// copies are complete and consistent, so nothing is to be written.
// Otherwise a new certificate and key are issued for leafYears, never
// beyond the CA. A node that cannot tell (a read fails other than for a
// missing file) is an error: a passing connection problem must not
// replace the certificate. A preview gets a mark for both, and tells of one
// change with the reason.
func (r *Runner) libvirtHostCert(t *target, migrationAddr string) (certPEM, keyPEM []byte, reissued bool, err error) {
	if r.libvirtCA == nil && !r.newLibvirtCA {
		return nil, nil, false, fmt.Errorf("node [%s]: no libvirt CA (migration is off)", t.node.Host)
	}
	id := libvirtIdentity(r.plan, t.node, migrationAddr)
	current, why, err := r.libvirtReusableCert(t, id)
	if err != nil {
		return nil, nil, false, fmt.Errorf("node [%s]: libvirt host certificate: %w", t.node.Host, err)
	}
	if current != nil {
		return current, nil, false, nil
	}
	if p := t.preview(); p != nil {
		covers := slices.Concat(libvirtHostCertCopies[1:], libvirtHostKeyCopies)
		for _, k := range libvirtHostKeyCopies {
			covers = append(covers, libvirt.TLSStepName(k)) // its group
		}
		p.Explain(libvirtServerCertPath, issued(libvirtServerCertPath, why), covers...)
		return []byte(issuedByApply), []byte(issuedByApply), true, nil
	}
	bundle, err := r.libvirtCA.IssueFor(id, time.Until(time.Now().AddDate(leafYears, 0, 0)))
	if err != nil {
		return nil, nil, false, fmt.Errorf("node [%s]: libvirt host certificate: %w", t.node.Host, err)
	}
	return bundle.CertPEM, bundle.KeyPEM, true, nil
}

// libvirtReusableCert returns the server certificate of a VM host when it
// can be kept, nil and why when it is to be reissued. It is kept only when every
// copy of the certificate and of the key is on the node
// (libvirtHostCertCopies, libvirtHostKeyCopies), the certificate copies
// are byte-equal, the key copies are byte-equal, the key belongs to the
// certificate, the key files have their owner group and mode (the
// daemon's 0600, QEMU's root:<qemu group> 0640), and the certificate fits
// (whyLibvirtCertUnfit). So an apply cut off between the certificate and the
// key copies of a reissue, or a key whose group was changed, is reissued
// and written whole by the next apply.
func (r *Runner) libvirtReusableCert(t *target, id pki.Identity) (current []byte, why string, err error) {
	copies := map[string][]byte{}
	for _, p := range slices.Concat(libvirtHostCertCopies, libvirtHostKeyCopies) {
		exists, err := t.conn.FileExists(p)
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", p, err)
		}
		if !exists {
			return nil, p + " does not exist", nil
		}
		data, err := t.conn.ReadFile(p)
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", p, err)
		}
		copies[p] = data
	}
	cert, key := copies[libvirtServerCertPath], copies[libvirtServerKeyPath]
	for _, p := range libvirtHostCertCopies {
		if !bytes.Equal(copies[p], cert) {
			return nil, p + " is another certificate than " + libvirtServerCertPath, nil
		}
	}
	for _, p := range libvirtHostKeyCopies {
		if !bytes.Equal(copies[p], key) {
			return nil, p + " is another key than " + libvirtServerKeyPath, nil
		}
	}
	if !isKeyOf(cert, key) {
		return nil, libvirtServerKeyPath + " is not the key of " + libvirtServerCertPath, nil
	}
	ok, err := r.libvirtKeyFilesRight(t)
	if err != nil {
		return nil, "", err
	}
	if !ok {
		return nil, "a key file has another owner or mode", nil
	}
	if why := r.whyLibvirtCertUnfit(cert, id); why != "" {
		return nil, libvirtServerCertPath + " " + why, nil
	}
	return cert, "", nil
}

// libvirtKeyFilesRight reports whether the key copies have the group and
// mode TLSSteps gives them: QEMU's root:<qemu group> 0640, the daemon's
// 0600.
func (r *Runner) libvirtKeyFilesRight(t *target) (bool, error) {
	if t.facts == nil {
		return false, errors.New("the facts of the node are not known")
	}
	p, err := libvirt.ProfileFor(t.facts)
	if err != nil {
		return false, err
	}
	quoted := make([]string, len(libvirtHostKeyCopies))
	for i, k := range libvirtHostKeyCopies {
		quoted[i] = connector.ShellQuote(k)
	}
	out, err := connector.QueryStdout(t.conn, "stat -c '%n %G %a' "+strings.Join(quoted, " "))
	if err != nil {
		return false, fmt.Errorf("the owners of the key files: %w", err)
	}
	got := map[string][2]string{}
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) == 3 {
			got[f[0]] = [2]string{f[1], f[2]}
		}
	}
	for _, k := range libvirtHostKeyCopies {
		want := [2]string{"", "600"}
		if strings.HasPrefix(k, libvirt.QEMUTLSDir+"/") {
			want = [2]string{p.QEMUGroup, "640"}
		}
		g, ok := got[k]
		if !ok || g[1] != want[1] || want[0] != "" && g[0] != want[0] {
			return false, nil
		}
	}
	return true, nil
}

// checkLibvirtCA refuses an apply whose libvirt CA is not the one the VM
// hosts trust (/etc/pki/CA/cacert.pem), as checkClusterCA does for the
// cluster CA. A region CA made anew (its files lost) while hosts still
// trust the old one would split the hosts silently: those given new
// certificates and those not reached would refuse each other's
// migrations. It runs after the probe of the nodes and before the CA is
// written or any node is changed.
func (r *Runner) checkLibvirtCA(ts []*target) error {
	if r.libvirtCA == nil && !r.newLibvirtCA {
		return nil
	}
	var others, unknown []string
	for _, t := range ts {
		if t.conn == nil || t.err != nil || t.isWindows() || !r.plan.LibvirtSelects(t.node, t.isMaster) {
			continue // not a VM host, or not reached: this apply does not change it either
		}
		cert, err := nodeCA(t.conn, libvirtHostCAPath)
		switch {
		case err != nil:
			unknown = append(unknown, fmt.Sprintf("node [%s]: %s: %v", t.node.Host, libvirtHostCAPath, err))
		case cert != nil && (r.libvirtCA == nil || !bytes.Equal(cert.Raw, r.libvirtCA.Certificate.Raw)):
			others = append(others, fmt.Sprintf("node [%s]: %s holds %s", t.node.Host, libvirtHostCAPath, describeCA(cert)))
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("cannot tell which libvirt CA the VM hosts trust (nothing was changed):\n - %s",
			strings.Join(unknown, "\n - "))
	}
	if len(others) == 0 {
		return nil
	}

	caCert, _, configured := libvirtCAPaths(r.plan)
	var b strings.Builder
	fmt.Fprintf(&b, "the VM hosts trust another libvirt CA than the one of this apply (nothing was changed):\n - %s\n",
		strings.Join(others, "\n - "))
	switch {
	case r.newLibvirtCA:
		made := "would make a new one"
		if r.libvirtCA != nil {
			made = "made a new one (" + describeCA(r.libvirtCA.Certificate) + ")"
		}
		fmt.Fprintf(&b, "This apply has no libvirt CA of region %s in its local state: %s does not exist, so it %s. "+
			"VM hosts given certificates of it would refuse the migrations of the hosts that trust the old one.\n",
			r.plan.Metadata.Region, caCert, made)
		b.WriteString("Do one of these:\n" +
			" - restore certs/ from a backup of the directory that set up the VM hosts, and use the same master key " +
			"(.norca-deployer.key, --secret-key-file, --secret-key or NORCA_DEPLOYER_SECRET_KEY) if it encrypted the key of the CA;\n" +
			" - set libvirt.migration.ca_cert_path and ca_key_path to the libvirt CA of the region;\n" +
			" - turn libvirt.migration off and apply, which removes the TLS files the deployer wrote, then turn it on again to set them up with a new CA. " +
			"A CA copy the deployer adopted or an operator placed stays on a host: before turning it on again, " +
			"remove /etc/pki/CA/cacert.pem (and /etc/pki/qemu/ca-cert.pem) on the host by hand.")
	default:
		source := "the libvirt CA of an earlier apply"
		if configured {
			source = "named by libvirt.migration.ca_cert_path"
		}
		fmt.Fprintf(&b, "The libvirt CA of this apply is %s (%s, %s). The deployer has no libvirt CA rotation: VM hosts given "+
			"certificates of this CA would not be trusted by the others.\n", caCert, describeCA(r.libvirtCA.Certificate), source)
		b.WriteString("Do one of these:\n" +
			" - use the libvirt CA of the region: libvirt.migration.ca_cert_path and ca_key_path, or the certs/ of the directory that set up the VM hosts;\n" +
			" - turn libvirt.migration off and apply, which removes the TLS files the deployer wrote, then turn it on again to set them up with this CA. " +
			"A CA copy the deployer adopted or an operator placed stays on a host: before turning it on again, " +
			"remove /etc/pki/CA/cacert.pem (and /etc/pki/qemu/ca-cert.pem) on the host by hand.")
	}
	return errors.New(b.String())
}

// whyLibvirtCertUnfit says why a host certificate cannot be kept, "" when it
// can: pki's Reusable, and the CN of the identity (Reusable checks that the CN
// is a name of the certificate, not that it is its CN).
func (r *Runner) whyLibvirtCertUnfit(certPEM []byte, id pki.Identity) string {
	if r.libvirtCA == nil {
		return "is of no libvirt CA of this plan"
	}
	minValidity := min(certMinValidity, time.Until(r.libvirtCA.Certificate.NotAfter)-time.Hour)
	if !r.libvirtCA.Reusable(certPEM, id, minValidity) {
		return whyNotReusable(r.libvirtCA, certPEM, minValidity)
	}
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return "holds no certificate"
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	switch {
	case err != nil:
		return "holds no certificate"
	case cert.Subject.CommonName != id.CN:
		return "has other names than the plan gives it"
	}
	return ""
}
