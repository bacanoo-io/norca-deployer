// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/values"
)

// The actions of a plan of the servers that the guards look at.
const (
	actionDelete    = "delete"
	actionRemove    = "remove"
	actionInstall   = "install"
	actionUpgrade   = "upgrade"
	actionUnchanged = "unchanged"
	actionDisabled  = "disabled"
)

// The resource kinds of the release API whose deletion needs more than
// --prune (design §7.4).
const (
	resourceJob      = "job"
	resourceVariable = "variable"
	// resourceVolume is a CSI volume: its delete deregisters it (the data
	// stays in the storage), still guarded like a Variable.
	resourceVolume = "volume"
	// resourceKVEntry is a key of the built-in Consul KV, guarded like a
	// Variable (design §7.12).
	resourceKVEntry = "kv-entry"
)

// protected are the objects a plan of a tree never deletes, whatever the
// flags (design §7.4): kind and name as the release API names them.
var protected = map[string]bool{
	"namespace/default":    true,
	"acl-policy/anonymous": true,
}

// ErrBlocked marks a stack that a guard stopped: blocked, not failed
// (design §10, exit code 3).
var ErrBlocked = errors.New("blocked")

// Guards are the rules a plan must pass before its stack is applied
// (design §7.4, §7.6).
type Guards struct {
	// Prune allows deletes: a resource a release no longer has, and a
	// release the stack no longer has.
	Prune bool
	// PruneJobs allows the delete of a job, which purges it.
	PruneJobs bool
	// PruneData allows the delete of a Variable, a CSI volume and a Consul KV
	// entry, and of the secrets of a namespace with it.
	PruneData bool
	// Kinds are the kinds a stack may change (limits.kinds and --kind);
	// nil allows all.
	Kinds map[string]bool
}

// PruneFlags names the prune flags of the command line that are set.
func (g Guards) PruneFlags() string {
	var set []string

	for _, f := range []struct {
		name string
		set  bool
	}{{"--prune", g.Prune}, {"--prune-jobs", g.PruneJobs}, {"--prune-data", g.PruneData}} {
		if f.set {
			set = append(set, f.name)
		}
	}

	if len(set) == 0 {
		return "no prune flag"
	}

	return strings.Join(set, " ")
}

// Check returns why a plan may not be applied, wrapped in ErrBlocked; nil
// when it may.
func (g Guards) Check(p *gitops.StackPlan) error {
	var reasons []string

	for _, rp := range p.Releases {
		release := rp.Release.Namespace + "/" + rp.Release.Name

		if rp.Action == actionRemove && !g.Prune {
			// The servers keep such a release without prune: no block.
			continue
		}

		for _, c := range rp.Changes {
			if kind := resourceKind(c.Kind); g.Kinds != nil && !g.Kinds[kind] {
				reasons = append(reasons, fmt.Sprintf("the release %s changes the %s %s, a kind this run may not change", release, kind, c.Name))
			}

			if c.Action != actionDelete {
				continue
			}

			what := fmt.Sprintf("%s %s of the release %s", c.Kind, c.Name, release)

			switch {
			case protected[c.Kind+"/"+c.Name]:
				reasons = append(reasons, "the "+what+" is never deleted by a workbook")
			case !g.Prune:
				reasons = append(reasons, "the delete of the "+what+" needs --prune")
			case c.Kind == resourceJob && !g.PruneJobs:
				reasons = append(reasons, "the delete of the "+what+" purges the job: it needs --prune-jobs")
			case (c.Kind == resourceVariable || c.Kind == resourceVolume || c.Kind == resourceKVEntry) && !g.PruneData:
				reasons = append(reasons, "the delete of the "+what+" needs --prune-data")
			case c.Purge != "" && !g.PruneData:
				reasons = append(reasons, "the delete of the "+what+" deletes its secrets too ("+c.Purge+"): it needs --prune-data")
			}
		}
	}

	for _, sp := range p.Secrets {
		if sp.Action != secretKeep && g.Kinds != nil && !g.Kinds[KindSecret] {
			reasons = append(reasons, fmt.Sprintf("the stack writes the secret %s, a kind this run may not change", sp.Path))
		}
	}

	if len(reasons) == 0 {
		return nil
	}

	return fmt.Errorf("%w: %s", ErrBlocked, strings.Join(reasons, "; "))
}

// secretKeep is the action of a stack secret that is left as it is.
const secretKeep = "keep"

// Changes counts what a plan changes: each resource of a release, each
// release removed (only with --prune: without it the servers keep it),
// each secret written.
func Changes(p *Planned) int {
	n := 0

	for _, rp := range p.Plan.Releases {
		n += len(rp.Changes)
		if rp.Action == actionRemove && p.Prune {
			n++
		}
	}

	for _, sp := range p.Plan.Secrets {
		if sp.Action != secretKeep {
			n++
		}
	}

	return n
}

// HasChanges reports whether an apply of a plan would do anything: a
// release to install or upgrade, one to remove with --prune, a secret to
// write, a value to generate.
func HasChanges(p *Planned) bool {
	if len(p.Plan.Generate) > 0 {
		return true
	}

	for _, sp := range p.Plan.Secrets {
		if sp.Action != secretKeep {
			return true
		}
	}

	for _, rp := range p.Plan.Releases {
		switch rp.Action {
		case actionUnchanged, actionDisabled:
		case actionRemove:
			if p.Prune {
				return true
			}
		default:
			return true
		}
	}

	return false
}

// CheckChanges blocks a run whose plans change more than max resources,
// unless allowed (design §7.6, the blast-radius guard).
func CheckChanges(plans []*Planned, limit int, allowed bool) error {
	total := 0
	for _, p := range plans {
		total += Changes(p)
	}

	if allowed || limit <= 0 || total <= limit {
		return nil
	}

	return fmt.Errorf("%w: the run changes %d resources, more than limits.max_changes (%d); give --yes-really to apply it", ErrBlocked, total, limit)
}

// Planned is the plan of one stack of a tree.
type Planned struct {
	Stack    *Stack
	Plan     *gitops.StackPlan
	Warnings []string
	// Blocked is why a guard would stop its apply; nil when it would not.
	Blocked error
	// Prune is whether the run prunes: a release to remove is a change
	// only then.
	Prune bool
	// NotSent: the servers' check found the stack as they applied it last;
	// it was neither sent nor planned, and its plan is empty.
	NotSent bool
	// SendReason is why the servers' check had the stack sent, in words;
	// empty when they gave none or were not asked.
	SendReason string
}

// Runner plans and applies the stacks of a tree through the stacks API of
// the servers.
type Runner struct {
	// Client sends the requests; Report gets the events of the runs.
	Client gitops.APIClient
	// ClientFor, when set, gives the client of a stack: its scoped token
	// (design §5.3), the read token for a plan.
	ClientFor func(stack string, plan bool) (gitops.APIClient, error)
	Report    func(gitops.Event)
	// Tree names the tree in the errors.
	Tree   string
	Guards Guards
	// Test runs the tests of the releases each stack's operation installed
	// or upgraded, after it succeeded; a failed test stops the run
	// (limits.test = "after-apply", --test).
	TestAfterApply bool
	// RollbackRun rolls back the releases the run changed before a failed
	// stack, to their revisions before the run (rollback_scope run);
	// RollbackTests rolls back the releases of a stack whose test failed
	// (on_failure rollback with tests).
	RollbackRun   bool
	RollbackTests bool
	// Commit and Origin are where the tree came from, for a run of a tree
	// binding: the servers record them in the operation and the releases.
	Commit string
	Origin *gitops.Origin
	// Approved, when set, is the saved plan an apply carries out: the plan
	// each stack's apply is made of must be its plan there (design §7.13).
	Approved map[string]SavedStack
	// Isolation, when set, asks the servers before a stack is sent: no
	// signature vouches for the tree of a binding's run
	// (gitops.StackRun.Isolation).
	Isolation *gitops.IsolationCheck
	// Only, when set, checks each plan after the guards, the plan an
	// apply is made of too: a heal applies only a plan that applies the
	// drifted releases again (healOnly).
	Only func(s *Stack, p *gitops.StackPlan) error
	// Packer packs the stacks of the run, each once for its plan, its
	// apply and its status; nil packs each time with a temporary cache.
	Packer *gitops.Packer
	// Full plans every stack without asking the servers first which of
	// them changed since their last apply (--full, the binding option
	// full, a heal); without it Plan asks for all the stacks in one check
	// and plans only those to send.
	Full bool
	// Adopt has the servers take over the releases of another owner and the
	// objects that exist and no release owns (workbook apply --adopt,
	// gitops run --adopt): the choice of one run, never kept in a binding,
	// the Binding object or a saved plan.
	Adopt bool
	// AdoptFlag is the flag of the command of the run that takes over
	// ("norca-deployer workbook apply --adopt"): a refused take-over names
	// it (gitops.StackRun.AdoptFlag). Empty for a binding's run.
	AdoptFlag string
	// PlanObjects are the objects the apply of the node plan creates
	// (PlanObjects): a refused take-over of one of them says to run once
	// with --adopt.
	PlanObjects map[string]bool
}

// adoptHint is the line a refused take-over of an object of the node plan
// gets: the plan created it before the workbook declared it, so nobody
// owns it yet.
const adoptHint = "run once with --adopt: the plan created these objects before the workbook declared them"

// planMadeHint is adoptHint for a run whose refusal names the flag of its
// command already (AdoptFlag).
const planMadeHint = "the plan created these objects before the workbook declared them, so no release owns them yet"

// withAdoptHint adds adoptHint to the servers' refusal to take over without
// adopt when the plan the apply was made of takes over an object of the
// node plan that no release owns.
func (r *Runner) withAdoptHint(err error, p *gitops.StackPlan) error {
	if r.Adopt || p == nil || len(r.PlanObjects) == 0 || !gitops.IsAdoptRefusal(err) {
		return err
	}

	for _, rp := range p.Releases {
		for _, c := range rp.Changes {
			if c.Owner == gitops.Unowned && r.PlanObjects[resourceKind(c.Kind)+"/"+c.Name] {
				if r.AdoptFlag != "" {
					return fmt.Errorf("%w\n%s", err, planMadeHint)
				}

				return fmt.Errorf("%w\n%s", err, adoptHint)
			}
		}
	}

	return err
}

// check is why the plan of a stack may not be applied: the guards, then
// Only; nil when it may.
func (r *Runner) check(s *Stack, p *gitops.StackPlan) error {
	if err := r.Guards.Check(p); err != nil || r.Only == nil {
		return err
	}

	return r.Only(s, p)
}

// checkApproved refuses the apply of a stack whose plan is not the one of
// the saved plan.
func (r *Runner) checkApproved(s *Stack, p *gitops.StackPlan) error {
	if r.Approved == nil {
		return nil
	}

	saved, ok := r.Approved[s.Name]
	if !ok {
		return fmt.Errorf("%w: %w: the stack %s was not in the plan", ErrBlocked, ErrStale, s.Name)
	}

	if diffs := StackDiff(saved, savedStack(s, p)); len(diffs) > 0 {
		return fmt.Errorf("%w: %w: %s", ErrBlocked, ErrStale, strings.Join(diffs, "; "))
	}

	return nil
}

// stacks is the stack client of a stack.
func (r *Runner) stacks(stack string, plan bool) (*gitops.Runner, error) {
	client := r.Client

	if r.ClientFor != nil {
		var err error
		if client, err = r.ClientFor(stack, plan); err != nil {
			return nil, fmt.Errorf("stack %s: %w", stack, err)
		}
	}

	return &gitops.Runner{Client: client, Report: r.Report}, nil
}

// SyncRegistries has the servers sync the registries in order before the
// plans (gitops-rigger-design.md 5.10); a sync that fails stops the run.
func (r *Runner) SyncRegistries(ctx context.Context, region string, names []string) error {
	for _, name := range names {
		if err := gitops.SyncRegistry(ctx, r.Client, name, region); err != nil {
			return err
		}
	}

	return nil
}

// run is the request of a stack.
func (r *Runner) run(ctx context.Context, client gitops.APIClient, s *Stack, planOnly bool) *gitops.StackRun {
	return &gitops.StackRun{
		Label:     fmt.Sprintf("workbook %s: stack %s", r.Tree, s.Name),
		Sensitive: s.Sensitive,
		Namespace: s.Namespace,
		Region:    s.Region,
		Files:     s.Files,
		Packer:    r.Packer,
		Values:    s.Values,
		Prune:     r.Guards.Prune,
		// The guards stop a plan that deletes secrets without --prune-data.
		PurgeSecrets: r.Guards.Prune && r.Guards.PruneData,
		Adopt:        r.Adopt,
		AdoptFlag:    r.AdoptFlag,
		PlanOnly:     planOnly,
		Commit:       r.Commit,
		Origin:       r.Origin,
		Isolation:    r.Isolation,
		// Plan asked the servers for all the stacks at once: an apply
		// sends a stack it planned.
		Full: true,
		// The plan the apply is made of passes the same guards, with the
		// resources of the releases it removes.
		Check: func(p *gitops.StackPlan) error {
			if err := removedResources(ctx, client, p); err != nil {
				return err
			}

			if err := r.checkApproved(s, p); err != nil {
				return err
			}

			return r.check(s, p)
		},
	}
}

// releaseResources is a release as GET /v1/release/<name> answers it, as
// far as its resources go.
type releaseResources struct {
	Status struct {
		Resources []struct {
			Type string `json:"type"`
			Name string `json:"name"`
			Hook string `json:"hook"`
		} `json:"resources"`
	}
}

// removedResources adds the resources of each release a plan removes as
// deletes, where the servers' plan of the remove names none: without them the
// guards would let a release go whose job or Variable needs --prune-jobs
// or --prune-data. The jobs of hooks are left out.
func removedResources(ctx context.Context, client gitops.APIClient, p *gitops.StackPlan) error {
	for i := range p.Releases {
		rp := &p.Releases[i]
		if rp.Action != actionRemove || len(rp.Changes) > 0 {
			continue
		}

		q := url.Values{"namespace": {rp.Release.Namespace}}
		if p.Region != "" {
			q.Set("region", p.Region)
		}

		var rel releaseResources
		if err := getJSON(ctx, client, "/v1/release/"+url.PathEscape(rp.Release.Name)+"?"+q.Encode(), &rel); err != nil {
			return fmt.Errorf("the resources of the release %s/%s, which the plan removes: %w", rp.Release.Namespace, rp.Release.Name, err)
		}

		for _, res := range rel.Status.Resources {
			if res.Hook == "" {
				rp.Changes = append(rp.Changes, gitops.ResourceChange{Kind: res.Type, Name: res.Name, Action: actionDelete})
			}
		}
	}

	return nil
}

// Plan has the servers plan every stack, in order, applying nothing, and
// says for each whether a guard would block its apply. Unless the run is
// Full it first asks the servers in one check which stacks changed since
// their last apply: a stack they answer unchanged is not sent, and its plan
// is empty (NotSent). An error of a plan stops there.
func (r *Runner) Plan(ctx context.Context, stacks []*Stack) ([]*Planned, error) {
	checks, err := r.checkStacks(ctx, stacks)
	if err != nil {
		return nil, err
	}

	out := make([]*Planned, 0, len(stacks))

	for i, s := range stacks {
		var c gitops.StackCheck
		if checks != nil {
			c = checks[i]
		}

		if c.Unchanged {
			out = append(out, &Planned{Stack: s, Plan: &gitops.StackPlan{Stack: s.Name, Region: s.Region}, Prune: r.Guards.Prune, NotSent: true})

			continue
		}

		runner, err := r.stacks(s.Name, true)
		if err != nil {
			return out, err
		}

		plan, warnings, err := runner.Plan(ctx, r.run(ctx, runner.Client, s, true))
		if err != nil {
			return out, redact(err, s)
		}

		if err := removedResources(ctx, runner.Client, plan); err != nil {
			return out, fmt.Errorf("stack %s: %w", s.Name, err)
		}

		redactPlan(plan, s)
		out = append(out, &Planned{
			Stack: s, Plan: plan, Warnings: warnings, Blocked: r.check(s, plan), Prune: r.Guards.Prune,
			SendReason: c.SendReason(),
		})
	}

	return out, nil
}

// checkStacks asks the servers which stacks changed since their last apply
// (gitops.CheckStacks), each with the client of its plan: one check for all
// the stacks that share a client. Nil when the run is Full.
func (r *Runner) checkStacks(ctx context.Context, stacks []*Stack) ([]gitops.StackCheck, error) {
	if r.Full || len(stacks) == 0 {
		return nil, nil
	}

	entries := make([]*gitops.CheckEntry, 0, len(stacks))

	for _, s := range stacks {
		runner, err := r.stacks(s.Name, true)
		if err != nil {
			return nil, err
		}

		e, err := runner.CheckEntry(ctx, r.run(ctx, runner.Client, s, true))
		if err != nil {
			return nil, redact(err, s)
		}

		entries = append(entries, e)
	}

	checks, err := gitops.CheckStacks(ctx, entries, r.Report)
	if err != nil {
		return nil, fmt.Errorf("workbook %s: %w", r.Tree, err)
	}

	return checks, nil
}

// Apply applies the stacks in order, each after the guards passed on the
// plan its apply is made of; the first stack that fails or is blocked stops
// the run (design §7.1).
func (r *Runner) Apply(ctx context.Context, stacks []*Stack) ([]*gitops.Result, error) {
	out := make([]*gitops.Result, 0, len(stacks))

	// What this run changed, for the rollback of scope run.
	var changed []appliedRelease

	for _, s := range stacks {
		runner, err := r.stacks(s.Name, false)
		if err != nil {
			return out, err
		}

		var before map[gitops.ReleaseRef]uint64
		if r.RollbackRun || r.RollbackTests {
			if before, err = revisionsOf(ctx, runner, r.run(ctx, runner.Client, s, true)); err != nil {
				return out, redact(err, s)
			}
		}

		// made is the plan the apply was made of, for the hint of a refusal.
		var made *gitops.StackPlan

		run := r.run(ctx, runner.Client, s, false)
		check := run.Check
		run.Check = func(p *gitops.StackPlan) error {
			made = p
			return check(p)
		}

		res, err := runner.Sync(ctx, run)
		if err != nil {
			err = redact(r.withAdoptHint(err, made), s)
			// A failed or interrupted operation leaves no result, but may
			// have changed releases of the stack before it ended: those
			// whose revision rose are of this run too.
			if r.RollbackRun {
				mine, serr := changedSince(ctx, runner, r.run(ctx, runner.Client, s, true), before, s.Region)
				if serr != nil {
					err = errors.Join(err, fmt.Errorf("%w: the releases the stack changed were not read: %w", ErrRestoreFailed, redact(serr, s)))
				}
				changed = append(changed, mine...)
			}
			return out, r.failed(ctx, err, changed)
		}

		mine := applied(res, before, runner.Client, s.Region)

		if r.TestAfterApply && res.Outcome == gitops.OutcomeApplied {
			if err := r.testOutcomes(ctx, runner.Client, s, res); err != nil {
				if r.RollbackTests {
					changed = append(changed, mine...)
				}

				return append(out, res), r.failed(ctx, redact(err, s), changed)
			}
		}

		if r.RollbackRun {
			changed = append(changed, mine...)
		}

		out = append(out, res)
	}

	return out, nil
}

// failed rolls back what a run changed before its failure, when its policy
// says so, and returns the failure with what the rollback did wrong.
func (r *Runner) failed(ctx context.Context, cause error, changed []appliedRelease) error {
	if len(changed) == 0 {
		return cause
	}

	r.report(gitops.PhaseApply, "the run failed: rolling back the %d releases it changed, newest first", len(changed))

	if err := r.rollBack(ctx, changed); err != nil {
		return errors.Join(cause, err)
	}

	return cause
}

// redactPlan removes the resolved secret values of a stack from the parts
// of the servers' plan that quote what they were sent: the refusals, the
// job diffs and the outputs.
func redactPlan(plan *gitops.StackPlan, s *Stack) {
	if plan == nil || len(s.Sensitive) == 0 {
		return
	}

	for i := range plan.Releases {
		for j := range plan.Releases[i].Changes {
			c := &plan.Releases[i].Changes[j]
			c.Error = values.Redact(c.Error, s.Sensitive)
			for k := range c.Diff {
				c.Diff[k] = values.Redact(c.Diff[k], s.Sensitive)
			}
		}
	}

	for i := range plan.Outputs {
		if v := plan.Outputs[i].Value; v != nil {
			plan.Outputs[i].Value = json.RawMessage(values.Redact(string(v), s.Sensitive))
		}
	}
}

// redact removes the resolved secret values of a stack from an error: the
// servers may quote what they were sent.
func redact(err error, s *Stack) error {
	if len(s.Sensitive) == 0 {
		return err
	}

	text := values.Redact(err.Error(), s.Sensitive)
	if text == err.Error() {
		return err
	}

	if errors.Is(err, ErrBlocked) {
		return fmt.Errorf("%w: %s", ErrBlocked, text)
	}

	return errors.New(text)
}

// Rollback re-applies a revision of a release of the stack (the one
// before the deployed one when revision is 0), with the stack's client,
// and returns the revision the release is at now.
func (r *Runner) Rollback(ctx context.Context, stack string, ref gitops.ReleaseRef, region string, revision uint64) (uint64, error) {
	runner, err := r.stacks(stack, false)
	if err != nil {
		return 0, err
	}

	return gitops.RollbackRelease(ctx, runner.Client, ref, region, revision)
}
