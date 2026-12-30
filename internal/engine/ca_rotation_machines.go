// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"time"
)

// The machines that are not in the plan, in a rotation of the cluster CA: those that node scaling
// makes, and clients that somebody joined by hand. No apply gives them the CAs of a step.

// nodeCAOfTheOldCA is the node CA of the region if the old CA signed it and the next one signs now,
// nil when it can stay or when there is none.
func (r *Runner) nodeCAOfTheOldCA() (*x509.Certificate, error) {
	if r.caSet == nil || !r.caSet.Step.nextSigns() {
		return nil, nil
	}
	path := nodeCAFiles(r.plan, r.plan.Metadata.Region)[0]
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the node CA of the region: %w", err)
	}
	certs := pemCertificates(data)
	if len(certs) == 0 {
		return nil, fmt.Errorf("the node CA of the region: %s has no certificate", path)
	}
	if err := certs[0].CheckSignatureFrom(r.rotation.old); err == nil {
		return certs[0], nil
	}
	return nil, nil
}

// renewNodeCA issues the node CA of the region again with the next CA, before the nodes stop to
// trust the old one. The new files are complete beside the old ones before one takes its place, and
// the certificate comes last: while the old CA signed it, the next apply begins again.
func (r *Runner) renewNodeCA(*target, string) error {
	old, err := r.nodeCAOfTheOldCA()
	if old == nil || err != nil {
		return err
	}
	signer, region := r.caSet.Signer, r.plan.Metadata.Region
	if signer.PrivateKey == nil {
		return fmt.Errorf("the node CA of the region %s has to be issued again: %w: %s does not exist", region, errNoCAKey, r.caSet.KeyPath)
	}
	// A certificate begins an hour before it is made, and a node CA cannot live longer than its CA.
	validity := min(old.NotAfter.Sub(old.NotBefore)-time.Hour, time.Until(signer.Certificate.NotAfter)-time.Minute)
	bundle, err := signNodeCA(r.plan, signer, region, validity)
	if err != nil {
		return fmt.Errorf("the node CA of the region %s cannot be issued again: %w", region, err)
	}
	paths := nodeCAFiles(r.plan, region)
	files := []struct {
		path string
		data []byte
		mode os.FileMode
	}{
		{paths[1], bundle.KeyPEM, 0o600},
		{paths[2], slices.Concat(bundle.CertPEM, signer.CertPEM), 0o644},
		{paths[0], bundle.CertPEM, 0o644},
	}
	disk := r.caRotationFiles().disk
	for _, f := range files {
		if info, err := os.Stat(f.path); err == nil {
			f.mode = info.Mode().Perm()
		}
		if err := disk.write(f.path+".new", f.data, f.mode); err != nil {
			return fmt.Errorf("the new node CA of the region %s cannot be saved: %w", region, err)
		}
	}
	for _, f := range files {
		if err := disk.rename(f.path+".new", f.path); err != nil {
			return fmt.Errorf("the new node CA of the region %s cannot take the place of the old one (the next apply issues it again): %w", region, err)
		}
	}
	r.printf("    [OK] The next CA issued the node CA of the region %s again (%s)\n", region, paths[0])
	return nil
}
