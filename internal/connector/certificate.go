// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// certificateWarning is how long before its end a certificate gives a warning.
const certificateWarning = 10 * time.Minute

// certificate reads the user certificate, and finds its key: the private key, or a key of the
// agent.
func (c *credentials) certificate(inAgent []*agentKey) (*ssh.Certificate, offer, error) {
	cert, err := readCertificate(c.CertificatePath)
	if err != nil {
		return nil, offer{}, c.aboutCertificate(err)
	}

	var byAgent *agentSigner

	key := c.key
	if key == nil || !sameKey(key.PublicKey(), cert.Key) {
		key = nil

		for _, k := range inAgent {
			if sameKey(k.key, cert.Key) {
				byAgent = &agentSigner{line: k.line, key: k.key}
				key = byAgent

				break
			}
		}
	}

	if key == nil {
		return nil, offer{}, c.aboutCertificate(fmt.Errorf("it belongs to the key %s, which this login does not have", ssh.FingerprintSHA256(cert.Key)))
	}

	signer, err := ssh.NewCertSigner(cert, key)
	if err != nil {
		return nil, offer{}, c.aboutCertificate(err)
	}

	return cert, offer{signer, byAgent}, nil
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

// certificateFault says why a server refuses a certificate for a login of the user now. The
// CA is not checked, as only the server knows which one it trusts.
func certificateFault(cert *ssh.Certificate, user string, now time.Time) error {
	seconds := uint64(max(now.Unix(), 0))

	switch {
	case cert.CertType == ssh.HostCert:
		return errors.New("it is a host certificate, and a login needs a user certificate")
	case cert.CertType != ssh.UserCert:
		return errors.New("it is no user certificate")
	case seconds < cert.ValidAfter:
		return fmt.Errorf("it is not valid before %s", certificateTime(cert.ValidAfter))
	case ends(cert) && seconds >= cert.ValidBefore:
		return fmt.Errorf("it ended at %s", certificateTime(cert.ValidBefore))
	}

	// A certificate without a name is for the server to decide.
	if len(cert.ValidPrincipals) == 0 {
		return nil
	}

	names := make([]string, 0, len(cert.ValidPrincipals))

	for _, name := range cert.ValidPrincipals {
		if name == user {
			return nil
		}

		names = append(names, strconv.Quote(name))
	}

	return fmt.Errorf("it is for %s, and not the ssh_user %q", strings.Join(names, ", "), user)
}

func ends(cert *ssh.Certificate) bool { return cert.ValidBefore != ssh.CertTimeInfinity }

// endsSoon tells a valid certificate that ends within certificateWarning.
func endsSoon(cert *ssh.Certificate, now time.Time) bool {
	return ends(cert) && uint64(max(now.Add(certificateWarning).Unix(), 0)) > cert.ValidBefore
}

// certificateTime is a time of a certificate, which can be far beyond the years that a text
// can have.
func certificateTime(seconds uint64) string {
	const last = 253402300799 // the end of the year 9999

	return time.Unix(int64(min(seconds, last)), 0).UTC().Format(time.RFC3339)
}
