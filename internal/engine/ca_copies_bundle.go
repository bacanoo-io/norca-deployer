// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/state"
)

// The CA file of a machine outside the plan. It can have CAs of others too, and text between the
// certificates, as many bundles name each CA in a comment. All of that stays as it is, byte by
// byte: only the blocks of CAs of this cluster come and go.

// bundlePart is a certificate in such a file, or with cert nil the text beside certificates.
type bundlePart struct {
	raw  []byte
	cert *x509.Certificate
}

var (
	pemBegin = []byte("-----BEGIN ")
	pemEnd   = []byte("-----END ")

	errBrokenBlock = errors.New("it has a block that nobody can read")
)

// readBundle takes a file apart that has no other blocks than certificates of CAs. An error says
// what else is in it, and has nothing of the content.
func readBundle(data []byte) ([]bundlePart, error) {
	var res []bundlePart
	found := false
	for rest := data; len(rest) > 0; {
		text := rest
		if at := bytes.Index(rest, pemBegin); at >= 0 {
			text = rest[:at]
		}
		// A mark that does not begin its line is one that programs read in different ways.
		if bytes.Contains(text, pemEnd) || len(text) < len(rest) && len(text) > 0 && text[len(text)-1] != '\n' {
			return nil, errBrokenBlock
		}
		if len(text) > 0 {
			res = append(res, bundlePart{raw: text})
		}
		if rest = rest[len(text):]; len(rest) == 0 {
			break
		}
		cert, after, err := readCABlock(rest)
		if err != nil {
			return nil, err
		}
		res = append(res, bundlePart{raw: rest[:len(rest)-len(after)], cert: cert})
		rest, found = after, true
	}
	if !found {
		return nil, errors.New("it has no certificate")
	}
	return res, nil
}

// readCABlock reads the block at the begin of data, and returns what comes after it.
func readCABlock(data []byte) (*x509.Certificate, []byte, error) {
	block, after := pem.Decode(data)
	// The decoder goes on to the next block when it cannot read one.
	if block == nil || bytes.Count(data[:len(data)-len(after)], pemBegin) != 1 {
		return nil, nil, errBrokenBlock
	}
	switch {
	case strings.Contains(block.Type, "PRIVATE KEY"):
		return nil, nil, errors.New("it has a private key")
	case block.Type != "CERTIFICATE":
		return nil, nil, errors.New("it has something else than certificates")
	case len(block.Headers) > 0: // Go programs, and so the agent, leave out such a certificate
		return nil, nil, errBrokenBlock
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	switch {
	case err != nil:
		return nil, nil, errors.New("it has a certificate that nobody can read")
	case !cert.IsCA:
		return nil, nil, errors.New("it has a certificate that is not one of a CA")
	}
	return cert, after, nil
}

// clusterCAs are the CAs of this cluster: those that the nodes trust now, and those that they do
// not trust now, of the rotation that runs and of earlier ones.
type clusterCAs struct {
	trusted, others []*x509.Certificate
	// sent are those that send-ca gave to somebody.
	sent []*x509.Certificate
}

// caBundle is the CA file that a machine gets, compared with the one that it has.
type caBundle struct {
	data []byte
	// missing are the CAs that the nodes trust and the machine does not have, and old those of the
	// cluster that go.
	missing, old []*x509.Certificate
	// foreign are the certificates that the deployer does not know. They stay.
	foreign []*x509.Certificate
}

// fits says that the machine has the right CAs. Their order does not matter to a reader, and it
// changes in a rotation, so it is no reason to restart a service.
func (b *caBundle) fits() bool { return len(b.missing) == 0 && len(b.old) == 0 }

// knows says that a CA of this cluster is in the file that was merged.
func (c clusterCAs) knows(b *caBundle) bool { return len(b.missing) < len(c.trusted) || len(b.old) > 0 }

// left says that the file has CAs of this cluster, and none of those that the nodes trust now. A
// client with it cannot have a connection to the servers.
func (c clusterCAs) left(b *caBundle) bool { return len(b.missing) == len(c.trusted) && len(b.old) > 0 }

// mergeBundle is the file for a machine that has one with these parts. What is missing comes at the
// end.
func (c clusterCAs) mergeBundle(there []bundlePart) caBundle {
	var b caBundle
	for _, p := range there {
		switch {
		case p.cert == nil || slices.ContainsFunc(c.trusted, p.cert.Equal):
		case slices.ContainsFunc(c.others, p.cert.Equal):
			b.old = append(b.old, p.cert)
			continue
		default:
			b.foreign = append(b.foreign, p.cert)
		}
		b.data = append(b.data, p.raw...)
	}
	for _, ca := range c.trusted {
		if !slices.ContainsFunc(there, func(p bundlePart) bool { return p.cert != nil && p.cert.Equal(ca) }) {
			b.missing = append(b.missing, ca)
		}
	}
	if n := len(b.data); len(b.missing) > 0 && n > 0 && b.data[n-1] != '\n' {
		b.data = append(b.data, '\n')
	}
	b.data = append(b.data, pemOf(b.missing)...)
	return b
}

// foreignShown is how many certificates of others one line names.
const foreignShown = 10

// foreignText names the certificates that stay. One with the name of a CA of the cluster comes
// first: it can be an earlier one whose file is lost, and only a person can tell.
func (c clusterCAs) foreignText(foreign []*x509.Certificate) string {
	if len(foreign) == 0 {
		return ""
	}
	var alike, others []string
	for _, cert := range foreign {
		if slices.ContainsFunc(c.trusted, func(ca *x509.Certificate) bool { return firstName(ca) == firstName(cert) }) {
			alike = append(alike, describeCA(cert))
		} else {
			others = append(others, describeCA(cert))
		}
	}
	what := "1 certificate there is not known here, and it stays: "
	if len(foreign) > 1 {
		what = fmt.Sprintf("%d certificates there are not known here, and they stay: ", len(foreign))
	}
	text := what + someNames(slices.Concat(alike, others), max(foreignShown, len(alike)))
	if len(alike) > 0 {
		text += ". A CA with the name of this cluster can be an earlier one of it, whose file is lost. If the cluster does not need it any more, take it out by hand"
	}
	return text
}

var nextNameRe = regexp.MustCompile(` [0-9]{4}(-[0-9]+)?$`)

// firstName is the name of a CA without the year that a rotation adds to it.
func firstName(ca *x509.Certificate) string {
	return nextNameRe.ReplaceAllString(ca.Subject.CommonName, "")
}

var retiredCARe = regexp.MustCompile(`^norca-ca-[0-9a-f]{16}\.pem$`)

// sentCAs is the file with the CAs that send-ca gave to somebody. After a rotation of a CA of the
// user, or without the files of an earlier CA, nothing else says that this CA was one of the cluster.
func (f caRotationFiles) sentCAs() string { return filepath.Join(f.dir, "norca-ca-sent.pem") }

// noteSent writes the CAs down that a machine gets now. The caller has the lock alone.
func (r *Runner) noteSent(cas *clusterCAs) error {
	list := slices.Clone(cas.sent)
	for _, ca := range cas.trusted {
		if !slices.ContainsFunc(list, ca.Equal) {
			list = append(list, ca)
		}
	}
	if len(list) == len(cas.sent) {
		return nil
	}
	files := r.caRotationFiles()
	if err := files.disk.write(files.sentCAs(), pemOf(list), 0o644); err != nil {
		return fmt.Errorf("the list of the CAs that were sent: %w", err)
	}
	cas.sent = list
	return nil
}

func pemOf(certs []*x509.Certificate) []byte {
	var data []byte
	for _, cert := range certs {
		data = append(data, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})...)
	}
	return data
}

// clusterCAs reads the CAs that this cluster has and had, as far as the directory has their files.
// The CA of the run is loaded.
func (r *Runner) clusterCAs() (clusterCAs, error) {
	res := clusterCAs{trusted: pemCertificates(r.trustedCAs())}
	files := r.caRotationFiles()
	// Before the first step nobody trusts the next CA yet, and a file that has it is only early.
	if r.caSet != nil && r.caSet.Step != caPrepared {
		res.others = append(res.others, r.rotation.old, r.rotation.next)
	}
	sent, err := state.ReadFile(files.sentCAs())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return res, err
	}
	res.sent = pemCertificates(sent)
	res.others = append(res.others, res.sent...)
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
