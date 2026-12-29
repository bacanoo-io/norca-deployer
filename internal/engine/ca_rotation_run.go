// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"crypto/x509"
	"errors"
	"fmt"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

// What a run does during a rotation of the cluster CA (caRotation).

// loadRotatingCA loads the CA of a rotation into the runner. It returns false when the CA of the
// plan is in no rotation. A run that only reads opens no key, and changes no file.
func (r *Runner) loadRotatingCA() (bool, error) {
	reading := r.reading != nil
	files := newCARotationFiles(r.plan, r.secretStore(), reading)
	if files.none() {
		return false, nil
	}
	if !reading {
		unlock, err := files.lock()
		if err != nil {
			return false, err
		}
		defer unlock()
	}
	rot, err := files.read()
	if rot == nil || err != nil {
		return false, err
	}
	r.rotation = rot
	if rot.other {
		return false, nil
	}
	if err := rot.notDistrusted(r.plan); err != nil {
		return false, err
	}
	set, err := files.set(rot, !reading)
	if err != nil {
		return false, err
	}
	r.caSet, r.ca = set, set.Signer
	if reading {
		r.reading.noCAKey = set.NoKey
	}
	r.printf("    Existing CA reused (%s), its rotation is at the step %q\n", set.CertPath, set.Step)
	if set.NoKey {
		r.printf("    [WARN] The key of the CA is missing (%s): this apply keeps the certificates and can issue none\n", set.KeyPath)
	}
	if !reading {
		if err := r.protectRotationKeys(files); err != nil {
			return false, err
		}
	}
	r.checkCATrustDomain()
	r.warnCAExpiry(r.ca)
	return true, nil
}

// rotatingSet is what the step of a rotation gives the nodes, with the key of the CA that
// signs, for a command that issues with it. It is nil when the CA of the plan is in no rotation.
func rotatingSet(plan *config.DeploymentPlan, store *state.Store) (*caSet, error) {
	files := newCARotationFiles(plan, store, true)
	rot, err := files.read()
	if rot == nil || err != nil || rot.other {
		return nil, err
	}
	return files.set(rot, true)
}

// SignerWarning is what a user should know about a certificate that the cluster CA signs now, ""
// when there is nothing. In the first steps of a rotation the old CA signs.
func SignerWarning(plan *config.DeploymentPlan, vault *crypto.Vault) (string, error) {
	rot, err := newCARotationFiles(plan, state.OpenReadOnly(plan, vault), true).read()
	if rot == nil || err != nil || rot.other || rot.Step != caPrepared && rot.Step != caTrust {
		return "", err
	}
	return fmt.Sprintf("A rotation of the cluster CA is at the step %q, and the old CA signs (%s). After the rotation no agent "+
		"trusts what it signed: issue this again with --force once the rotation is at the step %q", rot.Step, describeCA(rot.old), caIssue), nil
}

// protectRotationKeys encrypts the keys of the deployer that are in plain text, once there is a
// master key. A file that has not the key of its CA stays as it is.
func (r *Runner) protectRotationKeys(files caRotationFiles) error {
	rot := r.rotation
	protect := func(path string, cert []byte) error {
		ca, err := files.withKey(&pki.CertificateAuthority{CertPEM: cert}, path)
		if err != nil {
			return nil //nolint:nilerr // set has the error of a key that the step needs
		}
		return r.protectCAKey(r.secretStore(), path, ca)
	}
	err := protect(files.nextKey, rot.NextPEM)
	if rot.Configured {
		return err
	}
	inUse := rot.OldPEM
	if rot.Step == caDrop {
		inUse = rot.NextPEM
	}
	err = errors.Join(err, protect(files.key, inUse))
	retired, _, readErr := files.retiredKeys(rot)
	for _, path := range retired {
		err = errors.Join(err, protect(path, rot.OldPEM))
	}
	return errors.Join(err, readErr)
}

// trustedCAs is the CA file of the nodes.
func (r *Runner) trustedCAs() []byte {
	if r.caSet != nil {
		return r.caSet.Trusted
	}
	return certPEMOf(r.ca)
}

// signerPaths are the files of the CA that signs.
func (r *Runner) signerPaths() (cert, key string) {
	if r.caSet != nil {
		return r.caSet.CertPath, r.caSet.KeyPath
	}
	cert, key, _ = caPaths(r.plan)
	return cert, key
}

// rotationNotReady is the error of an apply during a rotation: this version prepares one, and
// has not the code of its steps. An apply that did not know the rotation could undo a step of
// another version.
func (r *Runner) rotationNotReady() error {
	if r.caSet == nil {
		return nil
	}
	path := newCARotationFiles(r.plan, r.secretStore(), true).state
	return fmt.Errorf("no node was changed: %w. This version of norca-deployer cannot do the steps of a rotation yet",
		errCARotationRuns(r.rotation, path))
}

// nodeCAs are all certificates of the CA file of a node, as nodeCA is the first one.
func nodeCAs(conn connector.Connector, path string) ([]*x509.Certificate, error) {
	data, err := readNodeCA(conn, path)
	return pemCertificates(data), err
}

// checkRotatingCA is checkClusterCA during a rotation: a node has the CAs of the step or of the
// one before. An agent with others would be cut off from the cluster, or cut others off.
func (r *Runner) checkRotatingCA(ts []*target) error {
	var others, unknown []string
	for _, t := range ts {
		if t.conn == nil || t.err != nil {
			continue // not reached: this apply does not change it either
		}
		path := joinPath(t.paths, t.paths.TLSDir, "ca.pem")
		certs, err := nodeCAs(t.conn, path)
		if err != nil {
			unknown = append(unknown, fmt.Sprintf("node [%s]: %s: %v", t.node.Host, path, err))
			continue
		}
		if len(certs) == 0 || r.rotation.fits(certs) {
			continue // a node without a CA is a new one
		}
		names := make([]string, 0, len(certs))
		for _, cert := range certs {
			names = append(names, describeCA(cert))
		}
		others = append(others, fmt.Sprintf("node [%s]: %s holds %s", t.node.Host, path, strings.Join(names, " and ")))
	}
	if len(unknown) > 0 {
		return fmt.Errorf("cannot tell which CA the nodes were set up with (nothing was changed):\n - %s", strings.Join(unknown, "\n - "))
	}
	if len(others) == 0 {
		return nil
	}
	return fmt.Errorf("the nodes have other CAs than the step %q of the rotation of the cluster CA can follow (nothing was changed):\n - %s\n"+
		"The rotation goes %s. Its state is %s.\nDo one of these:\n"+
		" - use the directory of the plan that did the last apply, with its certs/: this one can be an old copy\n"+
		" - decommission the nodes, or reset them (stop Norca and remove its configuration and data), to add them again",
		r.rotation.Step, strings.Join(others, "\n - "), r.rotation.describe(),
		newCARotationFiles(r.plan, r.secretStore(), true).state)
}
