// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// A rotation with --immediately, for a CA whose key was stolen. One apply does all its steps, each
// in a pass that is a whole apply, so it can stop at every place where an apply can. No step waits
// for the machines outside the plan, and they lose the cluster.

// hurries says that an apply goes on from step to step.
func (rot *caRotation) hurries() bool { return rot.Immediately && rot.Step != caCancel }

// Apply sets up the cluster of the plan, or changes it. When ctx is done it stops between the
// steps: the node being restarted is finished (and its health checked), the next one is not
// started.
func (r *Runner) Apply(ctx context.Context) error {
	err := r.applyOnce(ctx)
	changed := r.caStepChanged
	for err == nil && r.caGoesOn {
		if ctx.Err() != nil {
			err = interrupted(ctx, fmt.Sprintf("the step %q of the rotation of the cluster CA", followingCAStep[r.rotation.Step]))
			break
		}
		r.nextPass()
		err = r.applyOnce(ctx)
		changed = changed || r.caStepChanged
	}
	if changed {
		r.printf("    %s\n", OldBackups)
	}
	return err
}

// nextPass makes the runner a new one with the same settings. Those that a pass has done are left
// out: the next step restarts every agent, and the cluster runs.
func (r *Runner) nextPass() {
	*r = Runner{
		plan: r.plan, vault: r.vault, connect: r.connect, caDisk: r.caDisk, Out: r.Out, Abort: r.Abort,
		Adopt: r.Adopt, AcceptRelease: r.AcceptRelease, ReplaceMachines: r.ReplaceMachines,
	}
}

// refuseLimited refuses a limited run in a rotation whose applies go from step to step: a step
// needs all nodes.
func (r *Runner) refuseLimited() error {
	if r.Selection == nil || r.caSet == nil || !r.rotation.hurries() {
		return nil
	}
	return errors.New("--limit does not go with a rotation of the cluster CA that was begun with --immediately (nothing was changed): " +
		"each step needs all nodes. Apply the whole plan. If a node is gone for good, put it into inventory.decommission with unreachable: true")
}

// sayLost names the machines outside the plan that lose the cluster when a step begins. At issue it
// is the trust in the certificates of the next CA that they miss, and at drop their own certificate.
func (r *Runner) sayLost(to caStep) {
	m := r.caMachines
	if m == nil || !r.rotation.hurries() || to != caIssue && to != caDrop {
		return
	}
	if m.err != nil {
		r.printf("    [WARN] Nobody can tell which machines outside the plan lose the cluster at the step %q: %v\n", to, m.err)
		return
	}
	if names := m.lost(); len(names) > 0 {
		r.printf("    [WARN] The step %q takes the cluster from %s outside the plan: %s. Node scaling makes new machines in place of its own. "+
			"Any other one needs the CA file and a certificate of the next CA, and a restart of its agent\n",
			to, machineCount(len(names)), someNames(names, machinesNamed))
	}
}

// lost are the names of the machines that did not follow the step.
func (m *caMachines) lost() []string {
	var names []string
	for _, f := range m.list {
		if !f.Follows {
			names = append(names, f.Name)
		}
	}
	return names
}

func machineCount(n int) string {
	if n == 1 {
		return "1 machine"
	}
	return fmt.Sprintf("%d machines", n)
}

// sayOrder says which plans a user has to apply after this one. Each apply goes as far as it can.
func (r *Runner) sayOrder(waits []caWait) error {
	pending := make([]string, 0, len(waits))
	for _, w := range waits {
		pending = append(pending, w.region)
	}
	order, err := r.caRotationFiles().orderOfApplies(r.rotation, pending)
	if err == nil && order != "" {
		r.printf("    The other regions with this CA have to go on. Apply the plans of the regions in this order: %s\n", order)
	}
	return err
}

// orderOfApplies is the order in which the plans of the regions bring the rotation to its end, and
// how often each of them comes. It is "" when one region has the CA alone. pending are the regions
// without the step.
func (f caRotationFiles) orderOfApplies(rot *caRotation, pending []string) (string, error) {
	regions, err := f.regionNames()
	if err != nil {
		return "", err
	}
	// One that nobody can read counts. Its wait has the reason.
	regions = slices.DeleteFunc(regions, func(name string) bool {
		reg, err := f.readRegion(rot, name)
		return err == nil && reg != nil && reg.OtherCA
	})
	if len(regions) < 2 {
		return "", nil
	}
	order := appliesLeft(rot.Step, pending, regions)
	counts := make([]string, 0, len(regions))
	for _, name := range regions {
		n := 0
		for _, o := range order {
			if o == name {
				n++
			}
		}
		if n > 0 {
			counts = append(counts, fmt.Sprintf("%s %s", name, times(n)))
		}
	}
	return fmt.Sprintf("%s (%s)", strings.Join(order, ", "), strings.Join(counts, ", ")), nil
}

func times(n int) string {
	if n == 1 {
		return "1 time"
	}
	return fmt.Sprintf("%d times", n)
}

// appliesLeft are the regions whose plans have to be applied, one after the other. The last one that
// does a step begins the next one in the same apply.
func appliesLeft(step caStep, pending, regions []string) []string {
	var order []string
	for len(pending) > 0 && step != caEnded {
		order = append(order, pending...)
		last := pending[len(pending)-1]
		pending = slices.DeleteFunc(slices.Clone(regions), func(name string) bool { return name == last })
		step = followingCAStep[step]
	}
	return order
}

// afterStolen says at the end of a rotation what a stolen key is still good for. oldCA is the file
// of the old CA.
func afterStolen(oldCA string) string {
	return fmt.Sprintf("No node trusts the old CA any more. If you closed the ports of the cluster to strangers, you can open them again. "+
		"Put %s into security.pki.distrusted_ca_files and apply, so that the servers refuse the certificates of that CA also later", oldCA)
}
