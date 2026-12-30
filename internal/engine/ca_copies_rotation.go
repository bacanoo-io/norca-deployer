// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/state"
)

// While a rotation of the cluster CA is open, apply, plan and status name the machines of
// security.pki.ca_copies that are behind. They ask each one for that, so without a rotation they
// leave it out: a machine that is no node must not make every apply slower.

// copiesInRotation looks at the machines at the step that the rotation has on the disk, nil without
// one and in a run that is limited to some nodes. It is a run of its own that only reads, so it
// leaves this one as it is. The bastions are those of this run.
func (r *Runner) copiesInRotation(ctx context.Context) (*CACopies, error) {
	if r.Selection != nil || !r.plan.Security.TLSEnabled || len(r.plan.CACopies()) == 0 ||
		newCARotationFiles(r.plan, state.OpenReadOnly(r.plan, r.vault), true).none() {
		return nil, nil
	}
	look := NewRunner(r.plan, r.vault)
	look.connect, look.Abort = r.connect, r.abortCtx()
	if err := look.openReadOnly(ctx); err != nil {
		return nil, err
	}
	defer look.closeReadOnly()
	if err := look.loadPKI(); err != nil {
		return nil, err
	}
	// Before the first step no node has anything new. With --immediately nothing waits, and the
	// steps follow each other in one apply.
	if look.caSet == nil || look.caSet.Step == caPrepared || look.rotation.hurries() && look.caSet.Step != caDrop {
		return nil, nil
	}
	cs, err := look.copiesOf(nil)
	if err != nil {
		return nil, err
	}
	defer cs.close()
	look.lookAtCopies(cs, statusLimit)
	return look.reportCopies(cs), look.reading.ctx.Err()
}

// recheckNotes looks again at the clients that pki send-ca noted for the step, before the next one
// can begin. One that has other files now, such as those of an older disk, would lose the cluster
// with it. One that does not answer keeps its note.
func (r *Runner) recheckNotes(ctx context.Context) error {
	if !r.rotation.Step.needsMachines() {
		return nil
	}
	noted := false
	for _, n := range r.caProgress.Sent {
		noted = noted || n.has(r.rotation.Step)
	}
	if !noted {
		return nil
	}
	res, err := r.copiesInRotation(ctx)
	if err != nil && ctx.Err() == nil {
		r.printf("    [WARN] Nobody can tell whether the clients of security.pki.ca_copies still have the CAs of the step: %v\n", err)
	}
	if err != nil || !r.dropNotes(res) || r.reading != nil {
		return ctx.Err()
	}
	return r.caRotationFiles().writeRegion(r.plan.Metadata.Region, r.caProgress)
}

// dropNotes takes the notes of the clients away that answered and are behind.
func (r *Runner) dropNotes(res *CACopies) (changed bool) {
	if res == nil {
		return false
	}
	for id, n := range r.caProgress.Sent {
		i := slices.IndexFunc(res.Machines, func(m CACopy) bool { return m.name == n.Name })
		if i < 0 || !n.has(r.rotation.Step) || !res.Machines[i].behind || !res.Machines[i].answered {
			continue
		}
		delete(r.caProgress.Sent, id)
		changed = true
		r.printf("    [WARN] %s does not have the files of the step %q any more that `norca-deployer pki send-ca` gave it, so the next step waits for it again\n",
			res.Machines[i].Machine, r.rotation.Step)
	}
	return changed
}

// sayCopies names who is behind, for apply and plan. It is no error of the run.
func (r *Runner) sayCopies(ctx context.Context) {
	res, err := r.copiesInRotation(ctx)
	switch {
	case ctx.Err() != nil:
		return
	case err != nil:
		r.printf("    [WARN] Nobody can tell which machines of security.pki.ca_copies have the CAs of the step: %v\n", err)
		return
	case res == nil:
		return
	}
	var lines []string
	for i := range res.Machines {
		if m := &res.Machines[i]; !m.Fine() {
			lines = append(lines, m.String())
		}
	}
	if len(lines) == 0 {
		return
	}
	r.printf("    [WARN] Machines of security.pki.ca_copies do not have the CAs of the step %q, or do not say it. "+
		"`norca-deployer pki send-ca` gives them to those that can be reached:\n     - %s\n",
		res.Step, strings.ReplaceAll(someLines(lines, machinesNamed), "\n", "\n     - "))
}

func someLines(lines []string, shown int) string {
	if len(lines) <= shown {
		return strings.Join(lines, "\n")
	}
	return fmt.Sprintf("%s\nand %d more", strings.Join(lines[:shown], "\n"), len(lines)-shown)
}

// caCopyLines has a line for each of these machines while a rotation is open.
func (s *statusRun) caCopyLines() []StatusLine {
	res, err := s.copiesInRotation(s.ctx)
	if err != nil {
		d := lineDraft{Kind: "ca_copy", Name: "copies of the cluster CA"}
		d.say(LevelWarn, "%v", err)
		return []StatusLine{d.line()}
	}
	if res == nil {
		return nil
	}
	lines := make([]StatusLine, 0, len(res.Machines))
	for i := range res.Machines {
		m := &res.Machines[i]
		d := lineDraft{Kind: "ca_copy", Name: m.Machine}
		if m.Fine() {
			d.say(LevelOK, "it has the CAs of the step %q", res.Step)
		} else {
			d.say(LevelWarn, "%s. `norca-deployer pki send-ca` gives it the CAs of the step %q", m.Detail, res.Step)
		}
		lines = append(lines, d.line())
	}
	return lines
}
