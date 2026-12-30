// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// The CA file of a machine outside the plan. It can have CAs of others too, which stay. So the
// deployer has to understand all of it before it writes over it.

// readBundle reads a file that has nothing but certificates of CAs. An error says what else is in
// it, and has nothing of the content.
func readBundle(data []byte) ([]*x509.Certificate, error) {
	var res []*x509.Certificate
	for rest := data; len(bytes.TrimSpace(rest)) > 0; {
		block, after := pem.Decode(rest)
		if block == nil {
			return nil, errors.New("it has text that is no certificate")
		}
		// The decoder skips what it cannot read before a block.
		text := bytes.TrimSpace(rest[:len(rest)-len(after)])
		if !bytes.HasPrefix(text, []byte("-----BEGIN ")) || bytes.Count(text, []byte("-----BEGIN ")) != 1 {
			return nil, errors.New("it has text that is no certificate")
		}
		switch {
		case strings.Contains(block.Type, "PRIVATE KEY"):
			return nil, errors.New("it has a private key")
		case block.Type != "CERTIFICATE":
			return nil, errors.New("it has something else than certificates")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		switch {
		case err != nil:
			return nil, errors.New("it has a certificate that nobody can read")
		case !cert.IsCA:
			return nil, errors.New("it has a certificate that is not one of a CA")
		}
		res = append(res, cert)
		rest = after
	}
	if len(res) == 0 {
		return nil, errors.New("it has no certificate")
	}
	return res, nil
}

// clusterCAs are the CAs of this cluster: those that the nodes trust now, and those that they do
// not trust now, of the rotation that runs and of earlier ones.
type clusterCAs struct{ trusted, others []*x509.Certificate }

// mergeBundle is the file that a machine gets in place of one with the certificates there. fits
// says that it has the right CAs already: their order does not matter to a reader, and it changes
// in a rotation. foreign are the certificates that the deployer does not know, which stay.
func (c clusterCAs) mergeBundle(there []*x509.Certificate) (data []byte, fits bool, foreign []*x509.Certificate) {
	fits = true
	for _, ca := range c.trusted {
		fits = fits && slices.ContainsFunc(there, ca.Equal)
	}
	for _, cert := range there {
		switch {
		case slices.ContainsFunc(c.trusted, cert.Equal):
		case slices.ContainsFunc(c.others, cert.Equal):
			fits = false
		default:
			foreign = append(foreign, cert)
		}
	}
	for _, cert := range slices.Concat(c.trusted, foreign) {
		data = append(data, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})...)
	}
	return data, fits, foreign
}

var retiredCARe = regexp.MustCompile(`^norca-ca-[0-9a-f]{16}\.pem$`)

// clusterCAs reads the CAs that this cluster has and had, as far as the directory has their files.
// The CA of the run is loaded.
func (r *Runner) clusterCAs() (clusterCAs, error) {
	res := clusterCAs{trusted: pemCertificates(r.trustedCAs())}
	files := r.caRotationFiles()
	// Before the first step nobody trusts the next CA yet, and a file that has it is only early.
	if r.caSet != nil && r.caSet.Step != caPrepared {
		res.others = append(res.others, r.rotation.old, r.rotation.next)
	}
	entries, err := os.ReadDir(files.retired)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return res, err
	}
	for _, e := range entries {
		if !retiredCARe.MatchString(e.Name()) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(files.retired, e.Name()))
		if err != nil {
			return res, err
		}
		res.others = append(res.others, pemCertificates(data)...)
	}
	return res, nil
}
