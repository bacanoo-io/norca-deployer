// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"crypto/x509"
	"encoding/json"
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
		return fmt.Errorf("the node CA of the region %s has to be issued again: %w: %s does not exist. Put the key of the next CA there, "+
			"for example from a backup, and apply again", region, errNoCAKey, r.caSet.KeyPath)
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

// variableWaits says that the bootstrap Variable has to be written for this step. It is written then
// also when its content did not change: only the answer of the servers tells when they had it.
func (r *Runner) variableWaits() bool {
	return r.caSet != nil && r.caSet.Step != caPrepared && r.caProgress.VariableStep != r.caSet.Step
}

// recordVariable notes when the servers got the bootstrap Variable with the CAs of the step. answer
// is that of the write. A machine that was made later has these CAs, so the first write of a step
// counts, unless the cluster had none (isNew).
func (r *Runner) recordVariable(answer string, isNew bool) error {
	if r.caSet == nil || r.caSet.Step == caPrepared || !r.variableWaits() && !isNew {
		return nil
	}
	var written struct{ ModifyTime int64 }
	if err := json.Unmarshal([]byte(answer), &written); err != nil || written.ModifyTime <= 0 {
		// The answer has the key of the node CA, so nobody may see it, also not in an error.
		return errors.New("the servers did not say when they wrote it, and the rotation of the cluster CA has to know that")
	}
	return r.variableOfStep(time.Unix(0, written.ModifyTime).UTC())
}

func (r *Runner) variableOfStep(at time.Time) error {
	p := r.caProgress
	p.VariableStep, p.VariableAt = r.caSet.Step, at
	p.Renewed, p.Followed, p.JoinsUntil = nil, "", time.Time{} // they were after the time of before
	return r.caRotationFiles().writeRegion(r.plan.Metadata.Region, r.caProgress)
}

// noBootstrap ends the step for a region without a node CA, whose bootstrap Variable no apply
// wrote. If one did, the Variable is there, and its machines come with the CAs of an earlier step.
func (r *Runner) noBootstrap(v nodeScalingVariable) error {
	if !r.variableWaits() {
		return nil
	}
	if prev, _ := r.nodeScalingMarker(v); prev != "" {
		r.printf("    [WARN] An earlier apply wrote the %s, and now the region has no node CA. The Variable keeps the CAs that it has, "+
			"and the rotation of the cluster CA waits\n", v.label())
		return nil
	}
	return r.variableOfStep(time.Time{})
}
