// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

// What a run does during a rotation of the cluster CA (caRotation).

// loadRotatingCA loads the CA of a rotation into the runner. It returns false when the CA of the
// plan is in no rotation. An apply shares the lock now (holdCA), so the files are those of the
// step, and nobody changes it. A run that only reads opens no key, and changes no file.
func (r *Runner) loadRotatingCA() (bool, error) {
	reading := r.reading != nil
	files := r.caRotationFiles()
	if files.none() {
		return false, nil
	}
	rot, err := files.onlyReading().read()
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
	if err := r.loadProgress(files); err != nil {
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

// loadProgress reads how far the nodes of this region are. If the file is broken, the region
// begins its step again, which costs nothing: a node with the files of the step does not restart.
func (r *Runner) loadProgress(files caRotationFiles) error {
	reg, err := files.readRegion(r.rotation, files.region)
	if errors.Is(err, errNewerCARotation) {
		return err
	}
	if err != nil {
		r.printf("    [WARN] This region begins its step of the rotation again: %v\n", err)
	}
	if r.caJoined = reg != nil; !r.caJoined {
		reg = r.rotation.newRegion()
	}
	r.caProgress = reg
	return nil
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
	protectRetired := func(ca string, cert []byte) error {
		retired, _, err := files.retiredKeys(ca)
		for _, path := range retired {
			err = errors.Join(err, protect(path, cert))
		}
		return err
	}
	err := errors.Join(protect(files.nextKey, rot.NextPEM), protectRetired(rot.Next, rot.NextPEM))
	if rot.Configured {
		return err
	}
	inUse := rot.OldPEM
	if rot.Step == caDrop {
		inUse = rot.NextPEM
	}
	return errors.Join(err, protect(files.key, inUse), protectRetired(rot.Old, rot.OldPEM))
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

// nodeCAs are all certificates of the CA file of a node, as nodeCA is the first one.
func nodeCAs(conn connector.Connector, path string) ([]*x509.Certificate, error) {
	data, err := readNodeCA(conn, path)
	return pemCertificates(data), err
}

// checkRotatingCA is checkClusterCA during a rotation. It reads the CA files of the nodes, also
// those of nodes that a limited run leaves out.
func (r *Runner) checkRotatingCA(ts []*target) error {
	var unknown []string
	for _, t := range ts {
		t.cas, t.caLevel = nil, caUnread
		if t.conn == nil || t.err != nil {
			continue // not reached: this apply does not change it either
		}
		path := caPath(t)
		certs, err := nodeCAs(t.conn, path)
		if err != nil {
			unknown = append(unknown, fmt.Sprintf("node [%s]: %s: %v", t.node.Host, path, err))
			continue
		}
		t.cas, t.caLevel = certs, r.rotation.levelOf(certs)
	}
	if len(unknown) > 0 {
		return fmt.Errorf("cannot tell which CA the nodes were set up with (nothing was changed):\n - %s", strings.Join(unknown, "\n - "))
	}
	return r.compareCAs(ts)
}

func caPath(t *target) string { return joinPath(t.paths, t.paths.TLSDir, "ca.pem") }

// compareCAs refuses nodes whose CAs the step cannot follow: an agent with others would be cut off
// from the cluster, or cut others off. A few nodes with older ones can have been away, and get
// the files of the step as all others.
func (r *Runner) compareCAs(ts []*target) error {
	step := r.rotation.Step
	var others, behind []string
	var ahead caLevel // the latest one of the nodes, if all others are ahead of the step
	foreign := false
	for _, t := range ts {
		var fits bool
		fits, t.older = step.fits(t.caLevel)
		recorded := t.caLevel != caNoFile && slices.Contains(r.caProgress.Behind, config.NodeKey(t.node))
		t.behind = t.isMaster && (t.older || recorded)
		if t.caLevel == caUnread || fits && !t.older {
			continue
		}
		names := make([]string, 0, len(t.cas))
		for _, cert := range t.cas {
			names = append(names, describeCA(cert))
		}
		text := fmt.Sprintf("node [%s]: %s holds %s", t.node.Host, caPath(t), strings.Join(names, " and "))
		if t.older {
			behind = append(behind, text)
		} else {
			others = append(others, text)
			ahead, foreign = max(ahead, t.caLevel), foreign || t.caLevel == caForeign
		}
	}
	if len(others) > 0 {
		hint := ""
		if !foreign && step != caCancel { // no node is ahead of a rotation that was given up
			hint = r.stepOfTheNodes(ahead)
		}
		return r.wrongCAs("the nodes have other CAs than", others, hint)
	}
	if len(behind) == 0 {
		return nil
	}
	if why := r.tooFarBehind(ts); why != "" {
		return r.wrongCAs(why+", and the nodes have older CAs than", behind, r.giveNodesTheCA(ts))
	}
	r.printf("    [WARN] Nodes have older CAs than the step %q of the rotation of the cluster CA needs, as after a restore of a machine. "+
		"They have lost the cluster, and this apply gives them the files of the step:\n     - %s\n", step, strings.Join(behind, "\n     - "))
	return nil
}

// stepOfTheNodes says how to go on with an older copy of the directory when there is no newer one.
// It has the keys of both CAs since the rotation was prepared, so only the step is wrong.
func (r *Runner) stepOfTheNodes(level caLevel) string {
	for _, step := range []caStep{caTrust, caIssue, caDrop} {
		if step.level() == level {
			return fmt.Sprintf("\n - if this copy is all that is left of the directory, correct \"step\" from %q to %q in %s, as the CAs of "+
				"the nodes are those of that step, and apply again", r.rotation.Step, step, r.caRotationFiles().state)
		}
	}
	return ""
}

// giveNodesTheCA says how the user confirms the step for machines that came back from a copy: with
// its CA file on them, an apply takes them for nodes of the step. It is "" for more than one server.
// The one that has the CA of the step keeps no leader then, so the apply could not restart another.
func (r *Runner) giveNodesTheCA(ts []*target) string {
	servers := 0
	var behind []*target
	for _, t := range ts {
		if t.isMaster && t.caLevel != caNoFile {
			servers++
		}
		if t.older {
			behind = append(behind, t)
		}
	}
	if servers != 1 {
		return ""
	}
	files, rot := r.caRotationFiles(), r.rotation
	file := files.cert
	switch {
	case rot.Configured && rot.Step == caDrop:
		file = files.planCert
	case rot.Configured:
		old := "the file of the old CA (" + describeCA(rot.old) + ")"
		data, _ := files.store.ReadUserFile(files.planCert) // ofAnotherCA has read it
		if certs := pemCertificates(data); len(certs) > 0 && certs[0].Equal(rot.old) {
			old = files.planCert
		}
		file = "one file with " + files.nextCert + " and then " + old
	}
	where := "on each of these nodes in the place of its ca.pem"
	if len(behind) == 1 {
		where = fmt.Sprintf("on the node [%s] as %s", behind[0].node.Host, caPath(behind[0]))
	}
	return fmt.Sprintf("\n - if this directory is the one of the last apply, and the machine came back from an older copy of its disk, "+
		"put %s %s, and apply again", file, where)
}

func (r *Runner) wrongCAs(what string, nodes []string, hint string) error {
	return fmt.Errorf("%s the step %q of the rotation of the cluster CA can follow (nothing was changed):\n - %s\n"+
		"The rotation goes %s. Its state is %s.\nDo one of these:\n"+
		" - use the directory of the plan that did the last apply, with its certs/: this one can be an old copy%s\n"+
		" - decommission the nodes, or reset them (stop Norca and remove its configuration and data), to add them again",
		what, r.rotation.Step, strings.Join(nodes, "\n - "), r.rotation.describe(), r.caRotationFiles().state, hint)
}

// tooFarBehind says why the nodes with older CAs are no single machines that were away, "" when
// they can be. If most nodes are behind, the state is not the one of this cluster. One or two
// nodes are no majority of anything, so there the progress of the region decides: a node that
// finished a step and has not its files is a machine that was restored, or the state is wrong. And
// the servers that are not behind must have a leader again after the restart of one more.
func (r *Runner) tooFarBehind(ts []*target) string {
	var reached, behind, doubtful, servers, current int
	for _, t := range ts {
		if t.isMaster && t.caLevel != caNoFile {
			servers++
			if t.caLevel > caForeign && !t.older {
				current++
			}
		}
		if t.caLevel < caHasOld {
			continue
		}
		reached++
		if t.older {
			behind++
			if r.caProgress.Nodes[config.NodeKey(t.node)].level() > t.caLevel {
				doubtful++
			}
		}
	}
	switch {
	case reached > 2 && 2*behind > reached:
		return fmt.Sprintf("%d of %d nodes are behind", behind, reached)
	case reached <= 2 && doubtful > 0 && 2*current <= servers:
		return "a node is behind that had finished a later step, and no majority of the servers can confirm that step"
	case servers > 1 && current < servers/2:
		return fmt.Sprintf("only %d of %d servers can have a leader with the CA of the step", current, servers)
	}
	return ""
}
