// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// DriftedRelease is a release of a binding's stack whose live resources
// differ from what it applied (gitops-rigger-design.md 5.5).
type DriftedRelease struct {
	Stack     string `json:"stack"`
	Namespace string `json:"namespace"`
	Release   string `json:"release"`
	// Revision is the deployed revision of the release: a heal restores it.
	Revision  uint64          `json:"revision,omitempty"`
	Resources []DriftResource `json:"resources"`
}

// DriftResource is a drifted resource: missing or modified.
type DriftResource struct {
	Type   string `json:"type"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// writeOnlySecretTypes are the resource types of the release API with
// write-only secrets: the secrets of a CSI volume and the OIDC client
// secret of an auth method. A revision never holds them, yet the servers'
// drift check covers them, so a secret changed by hand is drift. A
// rollback of such a release sends no secrets: the servers keep the
// changed ones and record them as the release's, which hides the drift.
// Only an apply that sends the secrets restores them.
var writeOnlySecretTypes = []string{"volume", "acl-auth-method"}

// writeOnlyDrift returns the drifted resources of a release whose type has
// write-only secrets.
func writeOnlyDrift(d *DriftedRelease) []DriftResource {
	var out []DriftResource
	for _, res := range d.Resources {
		if slices.Contains(writeOnlySecretTypes, res.Type) {
			out = append(out, res)
		}
	}
	return out
}

// notHealedText says why a release whose write-only secrets drifted is not
// rolled back. It names the resources, never a secret.
func notHealedText(d *DriftedRelease) string {
	var names []string
	for _, res := range writeOnlyDrift(d) {
		names = append(names, res.Type+" "+res.Name)
	}
	return fmt.Sprintf("release %s/%s not healed: the secrets of %s changed; a revision holds no secrets, only an apply that sends them restores them",
		d.Namespace, d.Release, strings.Join(names, ", "))
}

// HealDecider says whether the drift of a tree binding's stack is healed:
// the tree applier implements it with the kinds of its policy.heal.
type HealDecider interface {
	HealAllowed(b *config.GitOpsBinding, drifted []DriftedRelease) (bool, error)
}

// triggerHeal is a run that sets the drifted releases back to their
// deployed revisions (Reconciler.heal) because a
// release drifted.
const triggerHeal = "heal"

// releaseOwners is a release with its owner, as the list of releases
// answers it.
type releaseOwners struct {
	Namespace string
	Name      string
	Spec      struct {
		Owner *struct {
			Kind      string `json:"kind"`
			Namespace string `json:"namespace"`
			Name      string `json:"name"`
		} `json:"owner"`
	}
	Status struct {
		Revision   uint64 `json:"revision"`
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
			Reason string `json:"reason"`
		} `json:"conditions"`
	}
}

// awaitingApproval reports whether the list answers the release's Ready
// condition as Unknown / AwaitingApproval.
func (rel *releaseOwners) awaitingApproval() bool {
	for _, c := range rel.Status.Conditions {
		if c.Type == conditionReady {
			return c.Status == "Unknown" && c.Reason == reasonAwaitingApproval
		}
	}

	return false
}

// Drifted asks the servers for the drift of the releases the stacks own
// (GET /v1/release/<name>/drift checks a release at once). The stacks are
// {namespace, name} pairs (stackRefs): two namespaces may each have a stack
// of one name.
func Drifted(ctx context.Context, client APIClient, region string, stacks [][2]string) ([]DriftedRelease, error) {
	drifted, _, err := driftAndGateCandidates(ctx, client, region, stacks)
	return drifted, err
}

// driftAndGateCandidates is Drifted, with the releases that may stand at an
// approval gate the binding did not see: those the list reads Unknown /
// AwaitingApproval, and the drifted ones (a rejected gate drifts: the job
// went back). The list may lag the gate, so the caller reads each of them
// (laterGates).
func driftAndGateCandidates(ctx context.Context, client APIClient, region string, stacks [][2]string) ([]DriftedRelease, []GatedRelease, error) {
	if len(stacks) == 0 {
		return nil, nil, nil
	}

	q := url.Values{"namespace": {"*"}}
	if region != "" {
		q.Set("region", region)
	}

	var releases []releaseOwners
	if err := getAPI(ctx, client, "/v1/releases?"+q.Encode(), &releases); err != nil {
		return nil, nil, fmt.Errorf("the releases: %w", err)
	}

	var (
		out        []DriftedRelease
		candidates []GatedRelease
	)

	for _, rel := range releases {
		o := rel.Spec.Owner
		if o == nil || o.Kind != "stack" || !slices.Contains(stacks, [2]string{o.Namespace, o.Name}) {
			continue
		}

		rq := url.Values{"namespace": {rel.Namespace}}
		if region != "" {
			rq.Set("region", region)
		}

		var d struct {
			Drifted   bool
			Resources []DriftResource
		}
		if err := getAPI(ctx, client, "/v1/release/"+url.PathEscape(rel.Name)+"/drift?"+rq.Encode(), &d); err != nil {
			return nil, nil, fmt.Errorf("the drift of the release %s/%s: %w", rel.Namespace, rel.Name, err)
		}

		drifted := d.Drifted && len(d.Resources) > 0
		if drifted {
			out = append(out, DriftedRelease{Stack: o.Name, Namespace: rel.Namespace, Release: rel.Name, Revision: rel.Status.Revision, Resources: d.Resources})
		}

		if drifted || rel.awaitingApproval() {
			candidates = append(candidates, GatedRelease{Stack: o.Name, Namespace: rel.Namespace, Release: rel.Name, Revision: rel.Status.Revision})
		}
	}

	slices.SortFunc(out, func(a, b DriftedRelease) int {
		return strings.Compare(a.Namespace+"/"+a.Release, b.Namespace+"/"+b.Release)
	})

	return out, candidates, nil
}

// laterGates reads each candidate of driftAndGateCandidates and returns
// those at an approval gate: waiting (with its deployments), or decided at
// it (rejected, replaced by a newer version, failed after the approval),
// which the approval check then settles. A release that is ready, or whose
// Ready says something else, is none; one that is gone is skipped. A read
// that fails fails the look: no heal is decided on a guess.
func laterGates(ctx context.Context, client APIClient, region string, candidates []GatedRelease) ([]GatedRelease, error) {
	var out []GatedRelease

	for _, g := range candidates {
		ref := ReleaseRef{Namespace: g.Namespace, Name: g.Release}

		rr, err := readReadiness(ctx, client, ref, region)
		switch {
		case errors.Is(err, errReleaseGone):
			continue
		case err != nil:
			return nil, err
		}

		_, reason, _ := rr.ready()
		switch state, _ := rr.state(); {
		case state == gateWaiting:
			g.Deployments = waitingDeployments(ctx, client, rr, ref, region)
		case state == gateRejected, state == gateSuperseded, state == gateFailed && reason == reasonDeploymentFailed:
		default:
			continue
		}

		out = append(out, g)
	}

	return out, nil
}

// getAPI reads the answer of a GET into out.
func getAPI(ctx context.Context, c APIClient, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	status, body, err := c.API(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}

	if status != http.StatusOK {
		return &apiError{Status: status, Body: body}
	}

	return json.Unmarshal([]byte(body), out)
}

// driftText is a drift for the log: "apps/tree-apps: job api modified".
func driftText(drifted []DriftedRelease) string {
	parts := make([]string, 0, len(drifted))

	for _, d := range drifted {
		var res []string
		for _, r := range d.Resources {
			res = append(res, r.Type+" "+r.Name+" "+r.Reason)
		}

		parts = append(parts, d.Namespace+"/"+d.Release+": "+strings.Join(res, ", "))
	}

	return strings.Join(parts, "; ")
}

// CheckDrift looks at the drift of a binding's releases once, records it in
// the status, logs it when it changed, and schedules a heal when the
// policy heals that drift (Reconciler.heal).
func (r *Reconciler) CheckDrift(ctx context.Context, name string) {
	b, ok := r.binding(name)
	if !ok {
		return
	}

	logEntry := func(phase, details string, err error) {
		e := LogEntry{BindingName: b.Name, Provider: b.EffectiveProvider(), Trigger: "drift", Phase: phase, Details: details}
		if err != nil {
			e.Error = err.Error()
		}
		r.logger.Log(e)
	}

	// A run under way changes the releases: what it applies is no drift.
	// The next check, after it, looks again.
	if r.active(name) {
		return
	}

	st, err := r.updateStatus(ctx, &b, nil)
	if err != nil {
		logEntry("WARN", "The binding status was not read", err)
		return
	}

	// The drift check looks at the deployments that wait for approval too,
	// before it decides on a heal.
	if len(st.AwaitingApproval) > 0 {
		if env := r.prepare(ctx, b); env.err == nil && !unregistered(ctx) {
			r.checkApproval(ctx, env, st, triggerApproval)
			if cur, err := r.updateStatus(ctx, &b, nil); err == nil {
				st = cur
			}
		}
	}

	drifted, candidates, err := driftAndGateCandidates(ctx, r.apiClient(), b.Region, st.stackRefs(&b))
	if err != nil {
		if !unregistered(ctx) {
			logEntry("WARN", "The drift was not read", err)
		}
		return
	}

	// A gate can close after the release was ready (a scale up of a version
	// at count 0, an evaluation that failed before its deployment): the
	// servers then read the release Unknown / AwaitingApproval again. An
	// InSync binding notices it here, before a heal could submit a rejected
	// version again.
	var gated []GatedRelease
	if st.Phase == PhaseInSync && len(candidates) > 0 && !r.active(name) {
		if gated, err = laterGates(ctx, r.apiClient(), b.Region, candidates); err != nil {
			if !unregistered(ctx) {
				logEntry("WARN", "Whether a release waits for approval was not read: nothing is healed now", err)
			}
			return
		}
	}
	if unregistered(ctx) {
		return
	}

	var (
		before  string
		entered bool
	)

	pending := st.HealPending
	st, err = r.updateStatus(ctx, &b, func(st *BindingStatus) {
		before = driftText(st.Drifted)
		st.Drifted, st.LastDriftCheck = drifted, r.now()
		if len(drifted) == 0 {
			st.HealPending = false
		}
		if len(gated) > 0 && st.Phase == PhaseInSync {
			st.Phase, entered = PhaseAwaitingApproval, true
			st.AwaitingApproval, st.ApprovalCommit = gated, st.LastGoodCommit
		}
	})
	if unregistered(ctx) {
		return
	}
	if err != nil {
		logEntry("WARN", "The binding status was not written", err)
	}
	if entered {
		logEntry("APPROVAL", "A deployment waits for approval: "+gatedText(gated), nil)
		r.prepare(ctx, b).notifier.Notify(Notification{Event: config.NotifyAwaitingApproval, Binding: b.Name, Commit: st.ApprovalCommit,
			Summary: "a deployment waits for approval: " + gatedText(gated)})
	}

	now := driftText(drifted)
	changed := now != before
	switch {
	case len(drifted) == 0 && changed:
		logEntry("DRIFT", "No release of the binding drifts any more", nil)
		return
	case len(drifted) == 0, !changed && !pending:
		return
	}

	// What the binding's secrets give (its tree applier, its notification
	// targets) is read now: the reads above are of the cluster.
	env := r.prepare(ctx, b)
	if unregistered(ctx) {
		return
	}
	if env.err != nil {
		logEntry("WARN", "The binding was not prepared", env.err)
		return
	}
	b = env.binding

	if changed {
		r.reportDrift(&b, env.notifier, st, drifted, now, logEntry)
	}

	heal, err := healAllowedBy(env.tree, &b, drifted)
	switch {
	case err != nil:
		logEntry("WARN", "The heal policy was not read", err)
		return
	case !heal || b.PlanOnly():
		return
	case st == nil || st.LastGoodCommit == "" || st.Paused:
		if changed {
			logEntry("DRIFT", "Not healed: the binding has no good commit, or it is paused", nil)
		}
		return
	}
	if why := healHeld(&b, st, r.now()); why != "" {
		if changed || !pending {
			logEntry("DRIFT", "Not healed now: "+why+"; a drift check heals it when it may", nil)
		}
		r.saveStatus(ctx, &b, logEntry, func(st *BindingStatus) { st.HealPending = true })
		return
	}

	logEntry("DRIFT", "Healing: the drifted releases are set back to what they deployed", nil)
	r.saveStatus(ctx, &b, logEntry, func(st *BindingStatus) { st.LastHeal = r.now() })

	opts := r.fetchOptions(&b)
	event := &WebhookEvent{Provider: b.EffectiveProvider(), Event: "heal", CommitSHA: st.LastGoodCommit}
	switch {
	case opts.Tag != "":
		event.Tag = opts.Tag
	default:
		event.Branch = namedRef(opts, defaultBranch)
	}
	r.ScheduleTrigger(name, triggerHeal, event)
}

// reportDrift logs and notifies a drift that changed.
func (r *Reconciler) reportDrift(b *config.GitOpsBinding, notifier *Notifier, st *BindingStatus, drifted []DriftedRelease, text string, logEntry func(phase, details string, err error)) {
	logEntry("DRIFT", "Drifted: "+text, nil)
	var commit string
	if st != nil {
		commit = st.LastGoodCommit
	}
	notifier.Notify(Notification{Event: config.NotifyDrifted, Binding: b.Name, Commit: commit,
		Summary: fmt.Sprintf("releases drifted: %d", len(drifted)), Drifted: drifted})
}

// healAllowedBy says whether the policy of a binding heals a drift; a tree
// binding asks the tree applier of its run.
func healAllowedBy(tree TreeApplier, b *config.GitOpsBinding, drifted []DriftedRelease) (bool, error) {
	if !b.IsTree() {
		return b.Heals(), nil
	}

	decider, ok := tree.(HealDecider)
	if !ok {
		return false, nil
	}

	return decider.HealAllowed(b, drifted)
}

// driftLoop checks the drift of a binding until the reconciler closes,
// the first time after a random part of the interval.
func (r *Reconciler) driftLoop(ctx context.Context, name string, every time.Duration) {
	wait := time.Duration(rand.Int64N(int64(every))) //nolint:gosec // G404: the jitter of a timer, no secret
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		r.CheckDrift(ctx, name)
		wait = every
	}
}

// stackRefs are the stacks of a binding with their namespaces, as the last
// good run left them.
func (st *BindingStatus) stackRefs(b *config.GitOpsBinding) [][2]string {
	if st.Stack != "" {
		return [][2]string{{namespaceOf(b), st.Stack}}
	}

	out := make([][2]string, 0, len(st.Stacks))
	for _, s := range st.Stacks {
		out = append(out, [2]string{s.Namespace, s.Stack})
	}

	return out
}

// CancelOperations cancels the running operation of each stack of a
// binding (5.10, gitops cancel); the servers stop it before its next
// release. It returns the operations it cancelled.
func CancelOperations(ctx context.Context, client APIClient, b *config.GitOpsBinding, st *BindingStatus) ([]string, error) {
	return cancelOperations(ctx, func(string) (APIClient, error) { return client, nil }, b, st)
}

// cancelOperations is CancelOperations with the client of each stack from
// clientFor. A stack it gives no client for is left alone, never cancelled
// with another client; its error is returned with the others at the end.
func cancelOperations(ctx context.Context, clientFor func(stack string) (APIClient, error), b *config.GitOpsBinding, st *BindingStatus) ([]string, error) {
	var (
		out     []string
		skipped []error
	)

	for _, ref := range st.stackRefs(b) {
		client, err := clientFor(ref[1])
		if err != nil {
			skipped = append(skipped, fmt.Errorf("the operations of the stack %s are not cancelled: %w", ref[1], err))
			continue
		}

		q := url.Values{"namespace": {ref[0]}}
		if b.Region != "" {
			q.Set("region", b.Region)
		}

		var objects []struct {
			Name string
			Spec struct {
				Stack string `json:"stack"`
			}
			Status struct {
				Phase string `json:"phase"`
			}
		}
		if err := getAPI(ctx, client, "/v1/objects/rigger.norca.io/Operation?"+q.Encode(), &objects); err != nil {
			return out, errors.Join(append(skipped, fmt.Errorf("the operations of the stack %s: %w", ref[1], err))...)
		}

		for _, o := range objects {
			if o.Spec.Stack != ref[1] || o.Status.Phase != opRunning {
				continue
			}

			ctx, cancel := context.WithTimeout(ctx, requestTimeout)
			status, body, err := client.API(ctx, http.MethodPut, "/v1/rigger/operation/"+url.PathEscape(o.Name)+"/cancel?"+q.Encode(), nil)
			cancel()

			if err != nil {
				return out, errors.Join(append(skipped, fmt.Errorf("cancelling %s: %w", o.Name, err))...)
			}

			if status != http.StatusOK {
				return out, errors.Join(append(skipped, fmt.Errorf("cancelling %s: %w", o.Name, &apiError{Status: status, Body: body}))...)
			}

			out = append(out, o.Name)
		}
	}

	return out, errors.Join(skipped...)
}

// OwnedRelease is a release a binding's stack owns: its revision and phase.
type OwnedRelease struct {
	Stack string `json:"stack"`
	// StackNamespace is the namespace of the stack that owns the release,
	// which need not be the one of the release.
	StackNamespace string `json:"stack_namespace"`
	Namespace      string `json:"namespace"`
	Release        string `json:"release"`
	Revision       uint64 `json:"revision"`
	Phase          string `json:"phase"`
}

// StackNames are the stacks of a binding as its status names them, each as
// "<namespace>/<name>", in the order of the status: what OwnedReleases
// looks for and DestroyStacks destroys.
func StackNames(b *config.GitOpsBinding, st *BindingStatus) []string {
	refs := st.stackRefs(b)
	out := make([]string, 0, len(refs))

	for _, ref := range refs {
		out = append(out, ref[0]+"/"+ref[1])
	}

	return out
}

// OwnedReleases lists the releases the stacks of a binding own.
func OwnedReleases(ctx context.Context, client APIClient, b *config.GitOpsBinding, st *BindingStatus) ([]OwnedRelease, error) {
	return ownedReleases(ctx, client, b, st.stackRefs(b))
}

// ownedReleases lists the releases the stacks refs (namespace, name) own.
func ownedReleases(ctx context.Context, client APIClient, b *config.GitOpsBinding, refs [][2]string) ([]OwnedRelease, error) {
	q := url.Values{"namespace": {"*"}}
	if b.Region != "" {
		q.Set("region", b.Region)
	}

	var releases []struct {
		Namespace string
		Name      string
		Spec      struct {
			Owner *struct {
				Kind      string `json:"kind"`
				Namespace string `json:"namespace"`
				Name      string `json:"name"`
			} `json:"owner"`
		}
		Status struct {
			Phase    string `json:"phase"`
			Revision uint64 `json:"revision"`
		}
	}
	if err := getAPI(ctx, client, "/v1/releases?"+q.Encode(), &releases); err != nil {
		return nil, fmt.Errorf("the releases: %w", err)
	}

	var out []OwnedRelease

	for _, rel := range releases {
		o := rel.Spec.Owner
		if o == nil || o.Kind != "stack" {
			continue
		}

		if slices.ContainsFunc(refs, func(r [2]string) bool { return r[0] == o.Namespace && r[1] == o.Name }) {
			out = append(out, OwnedRelease{Stack: o.Name, StackNamespace: o.Namespace, Namespace: rel.Namespace, Release: rel.Name, Revision: rel.Status.Revision, Phase: rel.Status.Phase})
		}
	}

	slices.SortFunc(out, func(a, b OwnedRelease) int {
		return strings.Compare(a.Namespace+"/"+a.Release, b.Namespace+"/"+b.Release)
	})

	return out, nil
}

// serversRegion is the region of the servers the client asks
// (GET /v1/agent/self).
func serversRegion(ctx context.Context, client APIClient) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	status, body, err := client.API(ctx, http.MethodGet, "/v1/agent/self", nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", &apiError{Status: status, Body: body}
	}
	var self struct {
		Config struct{ Region string } `json:"config"`
	}
	if err := json.Unmarshal([]byte(body), &self); err != nil || self.Config.Region == "" {
		return "", fmt.Errorf("GET /v1/agent/self names no region: %s", body)
	}
	return self.Config.Region, nil
}

// DestroyStacks uninstalls every release the stacks of a binding own
// through the servers' stack destroy (5.10, gitops destroy), the stacks of
// a tree binding in reverse order. A stack is sent with its rigger block
// alone: the servers find its releases by their owner.
//
// The stack of a federation binding is destroyed as a federation destroy of
// the servers' region, as its runs are federation runs: the servers keep
// the resources whose deletion stops work, and the releases that hold them,
// which a plain destroy would uninstall. Only r.PruneGuarded has them
// remove those too. Its stack names no region: a federation stack is of the
// region of the servers that run it, and they refuse one that names any.
//
// It returns what the releases hold after it, sorted, as the outcomes of
// the operations name it ("<kind>/<namespace>/<name>: <reason>"); also what
// was held before a stack failed.
func DestroyStacks(ctx context.Context, r *Runner, b *config.GitOpsBinding, st *BindingStatus) (held []string, err error) {
	refs := st.stackRefs(b)
	if len(refs) == 0 {
		return nil, fmt.Errorf("gitops binding %s: the status names no stack: the binding has not run yet", b.Name)
	}

	// A stack without a region is of global for Rigger, which the servers
	// of another region refuse: the stack names the binding's region, else
	// the one of the servers. A token without agent:read is refused that:
	// the stack then names none, which is right in the global region. Any
	// other failure stops the destroy, which would send the stack as of
	// global to the servers of another region.
	region := b.Region
	if region == "" && !b.IsFederation() {
		var err error
		region, err = serversRegion(ctx, r.Client)
		apiErr, isAPI := errors.AsType[*apiError](err)
		switch {
		case err == nil:
		case isAPI && (apiErr.Status == http.StatusForbidden || apiErr.Status == http.StatusUnauthorized):
			r.report(Event{Phase: PhaseApply, Details: fmt.Sprintf("the region of the servers was not read (%v): the stacks name none, "+
				"which is global; set region on the binding for another region", err)})
		default:
			return nil, fmt.Errorf("gitops binding %s: the region of the servers was not read (set region on the binding): %w", b.Name, err)
		}
	}

	regionLine := ""
	if region != "" && !b.IsFederation() {
		regionLine = fmt.Sprintf("  region    = %q\n", region)
	}

	for _, ref := range slices.Backward(refs) {
		stackHCL := fmt.Sprintf("rigger {\n  name      = %q\n  namespace = %q\n%s}\n", ref[1], ref[0], regionLine)
		run := &StackRun{
			Binding: b.Name, Label: "gitops binding " + b.Name + ": stack " + ref[1],
			Namespace: ref[0], Region: b.Region, Files: map[string][]byte{"stack.hcl": []byte(stackHCL)},
			Federation: b.IsFederation(), PruneGuarded: b.IsFederation() && r.PruneGuarded,
		}

		res, err := r.Destroy(ctx, run)
		if err != nil {
			return held, err
		}

		held = append(held, res.Held...)
	}

	slices.Sort(held)

	return slices.Compact(held), nil
}
