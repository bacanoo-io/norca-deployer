// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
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
	if !m.joinsUntil.IsZero() {
		r.printf("    [WARN] The step %q also takes the cluster from the machines that boot now, until %s. Nobody can name them yet. "+
			"Node scaling deletes those that do not join, and makes new ones\n", to, m.joinsUntil.Format(minuteLayout))
	}
	if names := m.lost(); len(names) > 0 {
		r.printf("    [WARN] The step %q takes the cluster from %s outside the plan: %s. %s. "+
			"Any other one needs the CA file and a certificate of the next CA, and a restart of its agent\n",
			to, machineCount(len(names)), someNames(names, machinesNamed), m.replaced())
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

// replaced says which of the lost machines get a new one in their place. The operator of node scaling
// leaves some of its own alone, also when they are down.
func (m *caMachines) replaced() string {
	var staying []string
	for _, f := range m.list {
		if !f.Follows && f.stays() {
			staying = append(staying, f.Name)
		}
	}
	text := "Node scaling makes new machines in place of its own"
	if len(staying) > 0 {
		text += fmt.Sprintf(", but not of %s: %s. They are protected (norca.scale.protect), or their node group has enforce = false. "+
			"Drain and remove them yourself", machineCount(len(staying)), someNames(staying, machinesNamed))
	}
	return text
}

func machineCount(n int) string {
	if n == 1 {
		return "1 machine"
	}
	return fmt.Sprintf("%d machines", n)
}

// stepsLeft are the steps after the present one.
func (rot *caRotation) stepsLeft() []string {
	var steps []string
	for s := followingCAStep[rot.Step]; s != "" && s != caEnded; s = followingCAStep[s] {
		steps = append(steps, string(s))
	}
	return steps
}

// hurryCARotation makes a rotation that runs an immediate one, from its present step on.
func (r *Runner) hurryCARotation(ctx context.Context, files caRotationFiles, rot *caRotation, ask AskUser) (*CARotationReport, error) {
	switch {
	case rot.Step == caCancel:
		return nil, fmt.Errorf("the rotation of the cluster CA is given up (%s), and the next apply ends it. Begin the next one after that", files.state)
	case rot.Immediately:
		return nil, fmt.Errorf("the rotation of the cluster CA does all its steps in one apply already (%s): apply the plan", files.state)
	case followingCAStep[rot.Step] == caEnded:
		return nil, fmt.Errorf("the rotation of the cluster CA is at its last step (%q), which waits for no machine outside the plan: apply the plan", rot.Step)
	}
	changed := *rot
	changed.Immediately = true
	if err := r.agreeToHurry(ctx, files, &changed, ask, "Go on with the rotation like this? Only --cancel stops it then, and only before the step \"issue\"."); err != nil {
		return nil, err
	}
	if err := files.begin(rot, changed); err != nil {
		return nil, err
	}
	res := files.report(rot)
	res.Hurried = true
	return res, nil
}

// agreeToHurry says what a rotation costs that waits for no machine outside the plan, and asks. A
// cluster that does not answer is no reason against it: its key was stolen.
func (r *Runner) agreeToHurry(ctx context.Context, files caRotationFiles, rot *caRotation, ask AskUser, question string) error {
	region := r.plan.Metadata.Region
	progress, err := files.readRegion(rot, region)
	if err != nil {
		return err
	}
	if progress == nil {
		progress = rot.newRegion()
	}
	order, err := files.orderFromNow(rot)
	if err != nil {
		return err
	}
	m, nodes, nodesErr := r.machinesNow(ctx, rot, progress)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("interrupted (nothing was changed): %w", err)
	}

	steps := rot.stepsLeft()
	found := []string{fmt.Sprintf("One apply does all steps that are left (%s), with a rolling restart of all agents for each: %s",
		strings.Join(steps, ", "), times(len(steps)))}
	add := func(format string, args ...any) { found = append(found, fmt.Sprintf(format, args...)) }
	switch names := m.lost(); {
	case m.err != nil:
		add("Every machine outside the plan loses the cluster, and nobody can tell which ones there are: %v", m.err)
	case len(names) == 0:
		add("No machine outside the plan loses the cluster")
	default:
		add("%s outside the plan lose the cluster: %s. %s", machineCount(len(names)), someNames(names, machinesNamed), m.replaced())
	}
	if n := slices.DeleteFunc(slices.Clone(m.list), func(f follower) bool { return !f.Unread }); len(n) > 0 {
		add("Of these, %s can have a certificate of the next CA already, and keep the cluster then", machineCount(len(n)))
	}
	if k := r.plan.Keyring; k != nil && k.Seal == config.KeyringSealShares {
		servers, unseals := r.plan.Inventory.Masters, 0
		for i := range servers {
			unseals += len(steps)
			if rot.Step != caPrepared && progress.Nodes[config.NodeKey(&servers[i])] != rot.Step {
				unseals++ // the present step restarts it too
			}
		}
		add("The servers of this plan need %d unseals, one for each server after each restart", unseals)
	}
	if others := files.otherRegions(); others != "" {
		add("The machines and the unseals of %s are not counted here", others)
	}
	if rot.LostKey && !rot.Step.nextSigns() {
		found = append(found, r.lostKeyLines(nodes, nodesErr)...)
	}
	if order != "" {
		add("A step needs all regions with this CA. Apply their plans in this order: %s", order)
	}
	if rot.Configured && files.planHasNext(rot) != nil {
		add("The plan can name the next CA only from the step %q on, so the apply stops after that step. "+
			"Put the next CA into security.pki then, and apply once more for the step %q", caIssue, caDrop)
	}
	if !ask(found, question) {
		return errNotWanted
	}
	return nil
}

// hurryText says that an apply goes on to the end of an immediate rotation, "" when no step follows.
func (r *Runner) hurryText() string {
	if r.caSet == nil || !r.rotation.hurries() {
		return ""
	}
	steps := r.rotation.stepsLeft()
	if len(steps) == 0 {
		return ""
	}
	return fmt.Sprintf("The rotation of the cluster CA is an immediate one (--immediately) and is at the step %q. One apply does all steps that are "+
		"left (%s), unless one of them has to wait, and restarts all agents for each", r.rotation.Step, strings.Join(steps, ", "))
}

// machinesNow asks the cluster for the machines outside the plan, before an apply runs. The nodes
// that it asked come with them.
func (r *Runner) machinesNow(ctx context.Context, rot *caRotation, progress *caRegion) (*caMachines, []*caNode, error) {
	r.rotation, r.caProgress = rot, progress
	m := &caMachines{}
	nodes, err := r.askCANodes(ctx, rot, func(ctx context.Context, all []*target) {
		silent := slices.ContainsFunc(all, func(t *target) bool { return t.err != nil })
		if !silent && !r.regionBegan(all) {
			return // there is no cluster yet
		}
		var since time.Time // only at the step issue a machine gets what it needs after drop
		if rot.Step == caIssue && progress.VariableStep == caIssue {
			since = progress.VariableAt
		}
		var token string
		if token, m.err = r.sealToken(); m.err == nil {
			m.list, m.err = r.followers(ctx, all, token, since)
		}
	})
	if err != nil {
		return &caMachines{err: err}, nil, err
	}
	if m.err != nil {
		var silent []string
		for _, n := range nodes {
			if n.err != nil && n.isMaster {
				silent = append(silent, n.text())
			}
		}
		if len(silent) > 0 {
			m.err = fmt.Errorf("%w: %s", m.err, fewNames(silent))
		}
	}
	return m, nodes, nil
}

// orderFromNow is orderOfApplies before the next apply. The region of the plan comes first.
func (f caRotationFiles) orderFromNow(rot *caRotation) (string, error) {
	waits, err := f.waits(rot)
	if err != nil {
		return "", err
	}
	var pending []string
	for _, w := range waits {
		pending = append(pending, w.region)
	}
	now := *rot
	if len(pending) == 0 { // the next apply begins a step
		now.Step = followingCAStep[rot.Step]
		if pending, err = f.regionsWithCA(rot); err != nil {
			return "", err
		}
	}
	if i := slices.Index(pending, f.region); i > 0 {
		pending = slices.Insert(slices.Delete(pending, i, i+1), 0, f.region)
	}
	return f.orderOfApplies(&now, pending)
}

// regionsWithCA are the regions that a step waits for. One that nobody can read counts, and its
// wait has the reason.
func (f caRotationFiles) regionsWithCA(rot *caRotation) ([]string, error) {
	regions, err := f.regionNames()
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(regions, func(name string) bool {
		reg, err := f.readRegion(rot, name)
		return err == nil && reg != nil && reg.OtherCA
	}), nil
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
	regions, err := f.regionsWithCA(rot)
	if err != nil || len(regions) < 2 {
		return "", err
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
