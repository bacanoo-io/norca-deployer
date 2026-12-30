// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The steps of a rotation of the cluster CA in an apply. An apply does one step: at its start it
// goes to the next one if every node finished the last one, then it gives the step to its nodes,
// and it notes which of them run with it.

// caEnded is the end of a rotation, after its last step.
const caEnded caStep = "ended"

// followingCAStep is where an apply goes from each step.
var followingCAStep = map[caStep]caStep{
	caPrepared: caTrust, caTrust: caIssue, caIssue: caDrop, caDrop: caEnded, caCancel: caEnded,
}

// planRotation goes to the next step of the rotation if that is possible, before the first change
// of a node. The nodes were looked at (checkRotatingCA). Without TLS, or in a region with another
// CA, there is nothing to do.
func (r *Runner) planRotation(ctx context.Context, all []*target) error {
	if r.caSet == nil {
		if r.ConfirmCAStep != "" {
			r.printf("    [WARN] --ca-rotation-confirm %s was not taken: there is no rotation of the CA of this cluster\n", r.ConfirmCAStep)
		}
		if r.ReplaceMachines {
			r.printf("    [WARN] --replace-machines does nothing: there is no rotation of the CA of this cluster\n")
		}
		return nil
	}
	began, took := r.caSet.Step, false
	if r.Selection == nil {
		if err := errors.Join(r.syncProgress(all), r.recheckNotes(ctx), r.lookAtMachines(ctx, all), r.confirmMachines()); err != nil {
			return err
		}
	}
	// A limited run brings its nodes to the step of now. It does not know enough of the others.
	for last := r.Selection != nil; r.caSet != nil; {
		if err := r.syncProgress(all); err != nil {
			return err
		}
		if last {
			break
		}
		to, err := r.nextCAStep(all)
		if err != nil {
			return err
		}
		if to == "" {
			break
		}
		r.sayLost(to)
		was := *r.rotation
		if last, err = r.takeCAStep(ctx, to); err != nil {
			return err
		}
		if err := r.reloadCA(ctx, all); err != nil {
			return err
		}
		if last && was.sameStep(r.rotation) {
			r.caBusy = true
			r.printf("    Another apply runs, so the next step of the rotation of the cluster CA (%q) waits. This one goes on with %q\n", to, was.Step)
		} else if last {
			took = true
		}
	}
	if r.caSet != nil && !took {
		if err := r.sayLeftBehind(ctx, all); err != nil {
			return err
		}
	}
	return r.checkNextSigner(all, began)
}

// previewRotation is planRotation for a run that only reads: the nodes are compared with the files
// of the step that the next apply gives them. The disk keeps its step.
func (r *Runner) previewRotation(ctx context.Context, all []*target) error {
	if r.caSet == nil {
		return nil
	}
	was := r.caSet.Step
	if r.Selection == nil {
		if text := r.hurryText(); text != "" {
			r.printf("    [WARN] %s. The changes shown here end with the first of these restarts\n", text)
		}
		if err := r.previewStep(ctx, all); err != nil {
			return err
		}
	}
	return r.checkNextSigner(all, was)
}

func (r *Runner) previewStep(ctx context.Context, all []*target) error {
	if err := errors.Join(r.syncProgress(all), r.recheckNotes(ctx), r.lookAtMachines(ctx, all)); err != nil {
		return err
	}
	r.sayTurnedOff()
	r.sayMachines()
	r.sayCopies(ctx)
	if err := r.sayLeftBehind(ctx, all); err != nil {
		return err
	}
	to, err := r.nextCAStep(all)
	if err != nil || to == "" || to == caEnded { // the end changes no node
		return err
	}
	r.sayLost(to)
	next := *r.rotation
	next.Step = to
	set, err := r.caRotationFiles().set(&next, false)
	if err != nil {
		return err
	}
	r.rotation, r.caSet, r.ca, r.reading.noCAKey = &next, set, set.Signer, set.NoKey
	return nil
}

// signerOpen says that a check before planRotation cannot tell which CA signs in this run: after
// the step trust it can be the next one. A check of the daemon compares with the step of now.
func (r *Runner) signerOpen() bool {
	return r.caSet != nil && r.caSet.Step == caTrust && r.check == nil
}

// checkNextSigner is the check of the CA key that signerOpen left for later. was is the step at
// the start of the run.
func (r *Runner) checkNextSigner(all []*target, was caStep) error {
	if was != caTrust {
		return nil
	}
	return r.checkCAKey(all)
}

// syncProgress makes the progress of the region fit what the run saw on its nodes: one that does
// not have the CAs of the step did not finish it, whatever the file says. The file is there before
// the first node gets the next CA. So a cancel knows that this region has some of it. The servers
// that are behind are noted before they get their files, which do not show it any more then.
func (r *Runner) syncProgress(all []*target) error {
	step, p := r.rotation.Step, r.caProgress
	ns := r.plan.NodeScaling
	scaling := ns != nil && ns.Enabled
	var behind []string
	for _, t := range all {
		if t.behind {
			behind = append(behind, config.NodeKey(t.node))
		}
	}
	changed := !r.caJoined || p.OtherCA || p.NodeScaling != scaling || !slices.Equal(p.Behind, behind)
	p.OtherCA, p.NodeScaling, p.Behind = false, scaling, behind
	for _, t := range all {
		key := config.NodeKey(t.node)
		if t.caLevel != caUnread && t.caLevel != step.level() && p.Nodes[key] == step {
			delete(p.Nodes, key)
			changed = true
		}
	}
	if !changed || r.reading != nil {
		return nil
	}
	if err := r.caRotationFiles().writeRegion(r.plan.Metadata.Region, p); err != nil {
		return fmt.Errorf("%w (nothing was changed on the nodes)", err)
	}
	r.caJoined = true
	return nil
}

// nextCAStep is the step that can begin now, "" when there is none.
func (r *Runner) nextCAStep(all []*target) (caStep, error) {
	waits, err := r.caWaits(all)
	if err != nil || len(waits) > 0 {
		return "", err
	}
	to := followingCAStep[r.rotation.Step]
	if err := r.readyFor(to); err != nil {
		r.printf("    [WARN] The rotation of the cluster CA stays at the step %q, and the step %q waits: %v\n", r.rotation.Step, to, err)
		return "", nil
	}
	return to, nil
}

// caWaits are the regions that have not finished the step (waits). Of its own region this run knows
// more than the files: the nodes that are in no list of installed nodes, and what it did not write
// because it only reads.
func (r *Runner) caWaits(all []*target) ([]caWait, error) {
	waits, err := r.caRotationFiles().waits(r.rotation)
	if err != nil || r.rotation.Step == caPrepared {
		return nil, err
	}
	i := slices.IndexFunc(waits, func(w caWait) bool { return w.own })
	if i < 0 {
		waits, i = append(waits, caWait{region: r.plan.Metadata.Region, own: true}), len(waits)
	}
	own := &waits[i]
	for _, t := range all {
		key := config.NodeKey(t.node)
		if t.caLevel >= caHasOld && r.caProgress.Nodes[key] != r.rotation.Step && !slices.Contains(own.nodes, key) {
			own.nodes = append(own.nodes, key)
		}
	}
	own.others(r.caProgress, r.rotation)
	if !own.open() {
		waits = slices.Delete(waits, i, i+1)
	}
	return waits, nil
}

// onlyMachinesMissing says that the step issue could begin in an immediate rotation, as no node of
// any region waits.
func (r *Runner) onlyMachinesMissing(all []*target) bool {
	if r.rotation == nil || r.rotation.Step != caTrust || r.Selection != nil {
		return false
	}
	waits, err := r.caWaits(all)
	return err == nil && !slices.ContainsFunc(waits, func(w caWait) bool { return !w.onlyMachines() })
}

// readyFor is the reason why a step cannot begin although no node waits.
func (r *Runner) readyFor(to caStep) error {
	if to == caEnded {
		return nil
	}
	files, rot := r.caRotationFiles(), r.rotation
	if r.reading == nil { // a run that only reads opens no key
		if _, err := files.nextCA(rot); err != nil {
			return err
		}
	}
	if to == caIssue {
		// Once the next CA signs, there is no way back.
		left := time.Until(rot.next.NotAfter)
		days, end := int(left.Hours()/24), rot.next.NotAfter.Format(time.DateOnly)
		if left < nextCALeft {
			return fmt.Errorf("the next CA (%s) ends on %s, in %d days%s", describeCA(rot.next), end, days, rot.cancelHint())
		}
		if left < oldCALeft {
			r.printf("    [WARN] The next CA (%s) ends on %s, in %d days. The cluster needs another rotation before that day\n",
				describeCA(rot.next), end, days)
		}
	}
	if to == caDrop && rot.Configured {
		if err := files.planHasNext(rot); err != nil {
			return err
		}
	}
	if r.sealedByShares() {
		if _, err := r.sealToken(); err != nil {
			return fmt.Errorf("a server is sealed after its restart, and the deployer cannot tell when it is unsealed: %w", err)
		}
	}
	return nil
}

// sameStep says whether the rotation is still where it was.
func (rot *caRotation) sameStep(now *caRotation) bool {
	return now != nil && !now.ended && now.Next == rot.Next && now.Step == rot.Step
}

// takeCAStep does a change of the step on the disk. It needs the lock alone, so it gives the
// shared one back, and the caller takes that again (reloadCA) and looks what the step is now. last
// says that this run changes no other step: it did one, or another apply runs all the time.
func (r *Runner) takeCAStep(ctx context.Context, to caStep) (last bool, err error) {
	r.releaseCA()
	files, was := r.caRotationFiles(), r.rotation
	unlock, err := files.waitLock(ctx, false, func(first bool) bool {
		now, err := files.onlyReading().read()
		done := err == nil && !was.sameStep(now) // by another run
		return !done && r.waitsForCA(first)
	})
	if errors.Is(err, errFileLocked) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer unlock()
	rot, err := files.readEnded()
	if err != nil {
		return false, err
	}
	if !was.sameStep(rot) {
		return false, nil
	}
	if waits, err := files.waits(rot); err != nil || len(waits) > 0 { // a region that began meanwhile
		return false, err
	}
	if to == caEnded {
		err = files.end(rot)
	} else {
		err = files.advance(rot, to)
	}
	if err != nil {
		now := "nobody can read the state now"
		if rot, readErr := files.onlyReading().readEnded(); readErr == nil && rot != nil {
			now = fmt.Sprintf("the rotation is at the step %q now", rot.Step)
			r.caStepChanged = rot.Step != was.Step
		}
		return false, fmt.Errorf("the rotation of the cluster CA cannot go from the step %q to %q (no node was changed, and %s): %w",
			was.Step, to, now, err)
	}
	if to == caEnded {
		r.sayRotationEnded(was)
	} else {
		r.caStepChanged = true
		r.printf("    The rotation of the cluster CA goes from the step %q to %q\n", was.Step, to)
	}
	return true, nil
}

// reloadCA shares the lock again and loads the CA of the step that the rotation has now.
func (r *Runner) reloadCA(ctx context.Context, all []*target) error {
	if err := r.holdCA(ctx); err != nil {
		return fmt.Errorf("%w (nothing was changed on the nodes)", err)
	}
	r.rotation, r.caSet, r.ca, r.caProgress, r.caJoined = nil, nil, nil, nil, false
	if err := r.loadPKI(); err != nil {
		return fmt.Errorf("PKI initialization error: %w", err)
	}
	return r.checkClusterCA(all) // another run can have changed more than the step
}

// recordRotation notes the nodes that finished the step: they run with its files and were
// healthy.
func (r *Runner) recordRotation(ts []*target) error {
	if r.caSet == nil {
		return nil
	}
	step, changed := r.rotation.Step, false
	for _, t := range ts {
		if key := config.NodeKey(t.node); t.settled && t.conn != nil {
			if r.caProgress.Nodes[key] != step {
				r.caProgress.Nodes[key], changed = step, true
			}
			if i := slices.Index(r.caProgress.Behind, key); i >= 0 {
				r.caProgress.Behind, changed = slices.Delete(r.caProgress.Behind, i, i+1), true
			}
		}
	}
	if !changed {
		return nil
	}
	return r.caRotationFiles().writeRegion(r.plan.Metadata.Region, r.caProgress)
}

// endRotation ends the rotation after its last step, if every node of every region has it. Else it
// says for what the next step waits. failed says that this apply ends with an error of a client.
func (r *Runner) endRotation(ctx context.Context, all []*target, failed bool) error {
	if r.caSet == nil {
		return r.leaveRotation()
	}
	if err := errors.Join(r.lookAtMachines(ctx, all), r.noteCertEnd()); err != nil {
		return err
	}
	r.sayTurnedOff()
	if err := r.replaceMachines(ctx, all); err != nil {
		return err
	}
	waits, err := r.caWaits(all)
	if err != nil {
		return err
	}
	r.sayCopies(ctx)
	step := r.rotation.Step
	if len(waits) > 0 {
		r.printf("    The rotation of the cluster CA is at the step %q, and the next step waits:\n", step)
		for _, w := range waits {
			if w.own { // this run says it in a line of its own
				w.joinsUntil = time.Time{}
			}
			if w.own && r.Selection == nil { // this one too, but a limited run did not read all nodes
				w.firstEnd = nil
			}
			r.printf("     - %s\n", w.text(step))
		}
		if r.rotation.hurries() {
			return r.sayOrder(waits)
		}
		r.sayMachines()
		return nil
	}
	switch step {
	case caDrop, caCancel:
		if r.Selection == nil {
			ended, err := r.tryEnd()
			if ended || err != nil {
				return err
			}
		}
		r.printf("    Every node finished the last step of the rotation of the cluster CA (%q). The next apply of the whole plan ends the rotation\n", step)
	default:
		next := followingCAStep[step]
		err := r.readyFor(next)
		switch {
		case err != nil:
			r.printf("    [WARN] Every node finished the step %q of the rotation of the cluster CA. The step %q waits: %v\n", step, next, err)
		case !r.rotation.hurries() || failed:
			r.printf("    Every node finished the step %q of the rotation of the cluster CA. The next apply of the whole plan does the next one\n", step)
		case r.caBusy:
			r.printf("    [WARN] Every node finished the step %q of the rotation of the cluster CA. Wait for the end of the other apply, and apply again\n", step)
		default:
			r.caGoesOn = true
			r.printf("    Every node finished the step %q of the rotation of the cluster CA. This apply goes on with the step %q\n", step, next)
		}
		if step == caTrust {
			when := "Before that, give"
			if r.caGoesOn {
				when = "Give"
			}
			r.printf("    %s %s to what connects to the cluster and is not in the plan. `norca-deployer pki send-ca` does that for the machines "+
				"in security.pki.ca_copies\n", when, r.caFileOfTheStep())
		}
	}
	return nil
}

// caFileOfTheStep is a file with the CAs that the nodes trust at the step.
func (r *Runner) caFileOfTheStep() string {
	files := r.caRotationFiles()
	if r.rotation.Configured {
		return "both CAs (" + files.planCert + " and " + files.nextCert + ")"
	}
	return files.cert
}

// tryEnd ends the rotation at the end of an apply. It does not wait for an apply of another
// region.
func (r *Runner) tryEnd() (ended bool, err error) {
	r.releaseCA()
	files, was := r.caRotationFiles(), r.rotation
	unlock, err := files.lock()
	if errors.Is(err, errFileLocked) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer unlock()
	rot, err := files.readEnded()
	if err != nil || !was.sameStep(rot) {
		return err == nil, err // another run ended it
	}
	if waits, err := files.waits(rot); err != nil || len(waits) > 0 {
		return false, err
	}
	if err := files.end(rot); err != nil {
		return false, err
	}
	r.sayRotationEnded(was)
	return true, nil
}

func (r *Runner) sayRotationEnded(rot *caRotation) {
	if rot.Step == caCancel {
		r.printf("    [OK] The rotation of the cluster CA is given up: no node trusts the next CA any more\n")
		return
	}
	files, old := r.caRotationFiles(), ""
	if !rot.Configured {
		old = ". The old CA is in " + files.retired
	}
	r.printf("    [OK] The rotation of the cluster CA has ended: the nodes have only %s%s\n", describeCA(rot.next), old)
	if rot.Immediately {
		r.printf("    %s\n", afterStolen(files.oldCAFile(rot)))
	}
}

// leaveRotation notes that the rotation in this directory is of another CA than the one of the
// region, or that the region has no TLS. No step waits for its nodes then. It comes at the end of
// an apply, when no node has the CA any more.
func (r *Runner) leaveRotation() error {
	files := r.caRotationFiles()
	if r.Selection != nil || files.none() {
		return nil
	}
	rot, err := files.onlyReading().readEnded()
	if err != nil {
		r.printf("    [WARN] %v\n", err)
		return nil
	}
	if rot == nil || r.plan.Security.TLSEnabled && !rot.other {
		return nil
	}
	region := r.plan.Metadata.Region
	if reg, err := files.readRegion(rot, region); err == nil && reg != nil && reg.OtherCA {
		return nil
	}
	reg := rot.newRegion()
	reg.OtherCA = true
	r.printf("    The rotation in %s is not of the CA of this region, so no step waits for its nodes\n", files.state)
	return files.writeRegion(region, reg)
}

// findReturned finds the servers that are behind only in the record: somebody restarted them after
// an apply that stopped, and they have the files of the step. Such a server sees a leader, and so
// does one that is not behind. Then both are in one cluster, as each leader has most of the servers.
// While a server still runs with the step before, it can connect to both sides, and this says nothing.
func (r *Runner) findReturned(masters []*target) {
	leads := func(t *target) bool {
		ok, _ := t.cli(r, "").healthy(0)
		return ok
	}
	var current []*target
	for _, t := range masters {
		if !t.behind {
			current = append(current, t)
		}
	}
	unfinished := func(t *target) bool { return r.caProgress.Nodes[config.NodeKey(t.node)] != r.rotation.Step }
	if len(current) == len(masters) || slices.ContainsFunc(current, unfinished) || !slices.ContainsFunc(current, leads) {
		return
	}
	for _, t := range masters {
		t.behind = t.behind && !leads(t)
	}
}

// cutOff says that a server has no connection to the others until its restart: nobody reaches its
// address (lostServers), or it does not trust the CA which signs now.
func cutOff(t *target, lost map[*target]string) bool {
	_, away := lost[t]
	return away || t.behind
}

// apart says that nothing is lost for the server o when t stops: t is behind in a rotation and has
// no connection to the servers with the CA which signs now. These are too few for a leader
// without t, or o is behind too.
func apart(t, o *target, masters []*target) bool {
	if !t.behind {
		return false
	}
	current := 0
	for _, m := range masters {
		if !m.behind {
			current++
		}
	}
	return o.behind || 2*current <= len(masters)
}

// sealedByShares says whether a server that restarts is sealed until people enter their shares.
func (r *Runner) sealedByShares() bool {
	return (r.caSet != nil || r.restoring) && r.plan.Keyring != nil && r.plan.Keyring.Seal == config.KeyringSealShares
}

// sealToken is the token for the question about the seal, "" without ACLs.
func (r *Runner) sealToken() (string, error) {
	acl := r.plan.Security.ACL
	if acl == nil || !acl.Enabled {
		return "", nil
	}
	path := r.plan.ResolveLocalPath(acl.ManagementTokenOutput)
	token, _, err := r.store.ReadSecret(path)
	if err == nil && token == "" {
		err = fmt.Errorf("the deployer has no management token of this cluster (%s)", path)
	}
	return token, err
}

// othersUnsealed waits until no server but t is sealed. A sealed server is healthy, but the
// cluster has no keys when all of them are.
func (r *Runner) othersUnsealed(ctx context.Context, t *target, masters []*target) error {
	for _, o := range masters {
		if o == t || o.conn == nil || o.err != nil || apart(t, o, masters) {
			continue
		}
		if err := r.waitUnsealed(ctx, o); err != nil {
			return err
		}
	}
	return nil
}

// waitUnsealed waits during a rotation until people unsealed a server, for as long as they need.
// Each step restarts all servers. Without the wait, all of them would be sealed at its end. ctx
// ends the wait, and so does a server that does not tell for upgrade.health_timeout.
func (r *Runner) waitUnsealed(ctx context.Context, t *target) error {
	if !r.sealedByShares() {
		return nil
	}
	token, err := r.sealToken()
	if err != nil {
		return fmt.Errorf("node [%s]: nobody can tell whether it is sealed: %w", t.node.Host, err)
	}
	limit := time.Duration(r.plan.Upgrade.HealthTimeout) * time.Second
	deadline, said := time.Now().Add(limit), false
	for {
		sealed, err := t.cli(r, token).sealed(t.node.Hostname)
		switch {
		case err == nil && !sealed:
			if said {
				r.printf("    [OK] [%s] unsealed\n", t.node.Host)
			}
			return nil
		case err == nil:
			deadline = time.Now().Add(limit)
			if !said {
				said = true
				r.printf("    [%s] is sealed. Waiting until it is unsealed (norca operator unseal), before the next server restarts...\n", t.node.Host)
			}
			r.sayCertEnded() // people can take long, and this wait has no end
		case time.Now().After(deadline):
			return fmt.Errorf("node [%s]: nobody can tell whether it is sealed: %w", t.node.Host, err)
		}
		if err := sleep(ctx, healthPollInterval); err != nil {
			return fmt.Errorf("interrupted while the server [%s] is sealed or does not answer. Unseal it before the next apply: %w", t.node.Host, err)
		}
	}
}

// sealed asks a server whether it is sealed. Without its name the answer is about all servers. A
// region without shares yet has nothing to unseal.
func (c *remoteCLI) sealed(server string) (bool, error) {
	path := sealPath
	if server != "" {
		path += "?server_id=" + url.QueryEscape(server)
	}
	status, body, err := c.api(reads, http.MethodGet, path, nil)
	if err != nil || status != http.StatusOK {
		return false, apiError("the seal", status, body, err)
	}
	var seal struct {
		Servers []struct{ Sealed, Initialized bool }
	}
	if err := json.Unmarshal([]byte(body), &seal); err != nil {
		return false, fmt.Errorf("the seal: %w", err)
	}
	if len(seal.Servers) == 0 {
		return false, errors.New("the seal: the answer has no server")
	}
	res := false
	for _, s := range seal.Servers {
		res = res || s.Sealed && s.Initialized
	}
	return res, nil
}
