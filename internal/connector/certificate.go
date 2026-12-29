// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// certificateWarning is how long before its end a certificate gives a warning.
const certificateWarning = 10 * time.Minute

// portForwarding is the extension that allows a login to forward connections.
const portForwarding = "permit-port-forwarding"

// certificate reads the user certificate.
func (c *credentials) certificate() (*ssh.Certificate, error) {
	cert, err := readCertificate(c.CertificatePath)
	if err != nil {
		return nil, c.aboutCertificate(err)
	}

	return cert, nil
}

// certificateKey says that the login cannot get the key of a certificate, whatever the agent
// has: it uses no agent, or selects another key of it.
func (c *credentials) certificateKey(cert *ssh.Certificate) error {
	if c.key != nil && sameKey(c.key.PublicKey(), cert.Key) || c.Agent && (c.selected == nil || sameKey(c.selected, cert.Key)) {
		return nil
	}

	return c.noCertificateKey(cert)
}

func (c *credentials) noCertificateKey(cert *ssh.Certificate) error {
	return c.aboutCertificate(fmt.Errorf("it belongs to the key %s, which this login does not have", ssh.FingerprintSHA256(cert.Key)))
}

// certificateOffer finds the key of a certificate: the private key, or a key of the agent.
func (c *credentials) certificateOffer(cert *ssh.Certificate, inAgent []*agentKey) (offer, error) {
	if err := c.certificateKey(cert); err != nil {
		return offer{}, err
	}

	var byAgent *agentSigner

	key := c.key
	if key == nil || !sameKey(key.PublicKey(), cert.Key) {
		i := slices.IndexFunc(inAgent, func(k *agentKey) bool { return sameKey(k.key, cert.Key) })
		if i < 0 {
			return offer{}, &PassingError{c.noCertificateKey(cert)} // the agent can get the key
		}

		byAgent = &agentSigner{line: inAgent[i].line, key: inAgent[i].key}
		key = byAgent
	}

	signer, err := ssh.NewCertSigner(cert, key)
	if err != nil {
		return offer{}, c.aboutCertificate(err)
	}

	return offer{signer, byAgent}, nil
}

func (c *credentials) aboutCertificate(err error) error {
	return fmt.Errorf("ssh_certificate_path (%s): %w", c.CertificatePath, err)
}

func readCertificate(path string) (*ssh.Certificate, error) {
	data, err := os.ReadFile(ExpandHome(path))
	if err != nil {
		return nil, err
	}

	key, _, _, _, err := ssh.ParseAuthorizedKey(data)
	if err != nil {
		return nil, errors.New("it is no certificate")
	}

	cert, ok := key.(*ssh.Certificate)
	if !ok {
		return nil, errors.New("it is a public key, and no certificate")
	}

	return cert, nil
}

// certificateFault says why no server takes a certificate for a login. The CA is not checked,
// as only the server knows which one it trusts.
func certificateFault(cert *ssh.Certificate, now time.Time) error {
	switch {
	case cert.CertType == ssh.HostCert:
		return errors.New("it is a host certificate, and a login needs a user certificate")
	case cert.CertType != ssh.UserCert:
		return errors.New("it is no user certificate")
	case ends(cert) && unixTime(now) >= cert.ValidBefore:
		return &PassingError{fmt.Errorf("it ended at %s", certificateTime(cert.ValidBefore))}
	default:
		return nil
	}
}

// notYet says that a certificate is not valid before some time, and otherAccounts that it is
// for other names than the user. Both are "" when that is not so. Neither is a fault for sure:
// the clock of this machine can be behind, and a server can map a name to the user.
func notYet(cert *ssh.Certificate, now time.Time) string {
	if unixTime(now) >= cert.ValidAfter {
		return ""
	}

	return "it is not valid before " + certificateTime(cert.ValidAfter)
}

func otherAccounts(cert *ssh.Certificate, user string) string {
	// A certificate without a name is for the server to decide.
	if len(cert.ValidPrincipals) == 0 || slices.Contains(cert.ValidPrincipals, user) {
		return ""
	}

	names := make([]string, 0, len(cert.ValidPrincipals))
	for _, name := range cert.ValidPrincipals {
		names = append(names, strconv.Quote(name))
	}

	return fmt.Sprintf("it is for %s, and not the ssh_user %q", strings.Join(names, ", "), user)
}

// refusals are what can be the reason that a server refused a certificate.
func refusals(cert *ssh.Certificate, user string, now time.Time) []string {
	if err := certificateFault(cert, now); err != nil {
		return []string{err.Error()}
	}

	return slices.DeleteFunc([]string{notYet(cert, now), otherAccounts(cert, user)}, func(s string) bool { return s == "" })
}

// certificateWarnings are what a check says about a certificate that has no fault.
func certificateWarnings(cert *ssh.Certificate, l Login, now time.Time) []string {
	var out []string

	if why := notYet(cert, now); why != "" {
		out = append(out, why+", and the clock of this machine says "+now.UTC().Format(time.RFC3339))
	}

	if why := otherAccounts(cert, l.User); why != "" {
		out = append(out, why+", so a machine refuses it unless it maps a name to this user")
	}

	if _, ok := cert.Extensions[portForwarding]; l.Forwards && !ok {
		out = append(out, "it has no extension "+portForwarding+", and a bastion forwards no connection without it")
	}

	if endsSoon(cert, now) {
		out = append(out, "it ends at "+certificateTime(cert.ValidBefore)+", and the machines refuse a login after that")
	}

	return out
}

// unixTime is a time as a certificate has it.
func unixTime(t time.Time) uint64 { return uint64(max(t.Unix(), 0)) }

func ends(cert *ssh.Certificate) bool { return cert.ValidBefore != ssh.CertTimeInfinity }

// endsSoon tells a valid certificate that ends within certificateWarning.
func endsSoon(cert *ssh.Certificate, now time.Time) bool {
	return ends(cert) && unixTime(now.Add(certificateWarning)) > cert.ValidBefore
}

// certificateTime is a time of a certificate, which can be far beyond the years that a text
// can have.
func certificateTime(seconds uint64) string {
	const last = 253402300799 // the end of the year 9999

	return time.Unix(int64(min(seconds, last)), 0).UTC().Format(time.RFC3339)
}
