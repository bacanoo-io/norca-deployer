// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package tree

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing/fstest"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// defaultBindingRegion is the region of a tree binding that names none.
const defaultBindingRegion = "global"

// BindingApplier runs tree bindings for the GitOps controller
// (platform-management-design.md §11): the fetched tree is built into its
// stacks, checked, planned whole, and applied in order, as tree apply does.
type BindingApplier struct {
	// Deployer is the version of this program, for the preflight.
	Deployer string
	// Config is the startup configuration of the tree commands
	// (--tree-config): the values block for the value forms and the
	// limits. Nil allows plain values only and the default limits.
	Config *Config
}

// ApplyTree is the run of a tree binding after the fetch and the
// verification. Stage A holds for the whole tree: an invalid file, a
// version outside the tree's requires, or a stack a guard blocks applies
// nothing. Mixed server versions are retried later. A plan-only binding
// stops after the plans.
func (a *BindingApplier) ApplyTree(ctx context.Context, b *config.GitOpsBinding, fetched *gitops.FetchResult, origin *gitops.Origin, client gitops.APIClient, report func(gitops.Event)) (*gitops.Result, error) {
	say := func(phase, format string, args ...any) {
		report(gitops.Event{Phase: phase, Details: fmt.Sprintf(format, args...), Commit: fetched.CommitSHA})
	}

	fsys := fstest.MapFS{}
	for name, data := range fetched.Files {
		fsys[name] = &fstest.MapFile{Data: data, Mode: 0o644}
	}

	t, err := Load(fsys)
	if err != nil {
		return nil, fmt.Errorf("the tree: %w", err)
	}

	region := b.Region
	if region == "" {
		region = defaultBindingRegion
	}

	cfg := a.Config
	if cfg == nil {
		cfg = &Config{}
	}

	if b.Prune() && !cfg.PruneAllowed() {
		return nil, errors.New("the policy prunes, and limits.prune of the tree configuration does not allow it")
	}

	kinds, err := KindSelector(cfg.Limits.Kinds)
	if err != nil {
		return nil, err
	}

	// The value forms read only what the tree configuration's values
	// block allows; without one, plain and generated values only.
	r, done, err := cfg.Resolver(ValueOverrides{})
	if err != nil {
		return nil, err
	}
	defer done()

	stacks, err := Build(t, region, b.Values, r)
	if err != nil {
		return nil, fmt.Errorf("the tree: %w", err)
	}

	SetAtomic(stacks, cfg.Limits.OnFailure != OnFailureStop)

	if err := CheckSyntax(stacks); err != nil {
		return nil, fmt.Errorf("the tree: %w", err)
	}

	for _, w := range t.Warnings {
		say(gitops.PhasePlan, "warning: %s", w)
	}

	rep, err := Preflight(ctx, client, region, t.Manifest.Requires, a.Deployer)
	switch {
	case err != nil && strings.Contains(err.Error(), "HTTP 403") && t.Manifest.Requires == nil:
		say(gitops.PhasePlan, "warning: the versions of the region are not checked: %v", err)
	case err != nil:
		return nil, err
	case len(rep.Problems) > 0:
		return nil, fmt.Errorf("version preflight: %s", strings.Join(rep.Problems, "; "))
	case rep.Mixed && !b.PlanOnly():
		return nil, fmt.Errorf("%w: the servers of the region %s run %s: an upgrade runs, the tree is applied after it", gitops.ErrRetryLater, region, rep.ServerList())
	}

	runner := &Runner{
		Client: client, Report: report, Tree: t.Manifest.Tree.Name,
		Guards: Guards{Prune: b.Prune(), Kinds: kinds}, Commit: fetched.CommitSHA, Origin: origin,
		TestAfterApply: cfg.Limits.Test == TestAfterApply,
		RollbackRun:    cfg.Limits.RollbackScope == RollbackScopeRun,
	}
	runner.RollbackTests = runner.TestAfterApply && cfg.Limits.OnFailure != OnFailureStop

	orphans, err := runner.Orphans(ctx, stacks, region)
	if err != nil {
		say(gitops.PhasePlan, "warning: the releases of removed namespace directories were not looked for: %v", err)
	}

	stacks = append(stacks, OrphanStacks(orphans, region)...)

	plans, err := runner.Plan(ctx, stacks)
	if err != nil {
		return nil, err
	}

	res := &gitops.Result{Stack: t.Manifest.Tree.Name, Commit: fetched.CommitSHA, Stacks: []gitops.StackOutcome{}}
	pending := []*Stack{}

	for _, p := range plans {
		outcome := gitops.OutcomeInSync
		if HasChanges(p) {
			outcome = gitops.OutcomePlanned
			pending = append(pending, p.Stack)
		}

		say(gitops.PhasePlan, "stack %s: %s", p.Stack.Name, planLine(p))
		res.Stacks = append(res.Stacks, gitops.StackOutcome{Stack: p.Stack.Name, Outcome: outcome})
	}

	var blocked []string

	for _, p := range plans {
		if p.Blocked != nil {
			blocked = append(blocked, "stack "+p.Stack.Name+": "+p.Blocked.Error())
		}
	}

	if err := CheckChanges(plans, cfg.MaxChanges(), false); err != nil {
		blocked = append(blocked, err.Error())
	}

	switch {
	case len(blocked) > 0 && !b.PlanOnly():
		return nil, fmt.Errorf("%w: nothing is applied: %s", ErrBlocked, strings.Join(blocked, "; "))
	case len(blocked) > 0:
		say(gitops.PhasePlan, "an apply would be blocked: %s", strings.Join(blocked, "; "))
	}

	switch {
	case len(pending) == 0:
		res.Outcome = gitops.OutcomeInSync

		return res, nil
	case b.PlanOnly():
		res.Outcome = gitops.OutcomePlanned
		say(gitops.PhasePlan, "the binding only plans: %d stacks would change", len(pending))

		return res, nil
	}

	applied, err := runner.Apply(ctx, pending)

	for _, ar := range applied {
		for i := range res.Stacks {
			if res.Stacks[i].Stack == ar.Stack {
				res.Stacks[i].Outcome, res.Stacks[i].Operation = ar.Outcome, ar.Operation
			}
		}

		if ar.Operation != "" {
			res.Operation = ar.Operation
		}
	}

	if err != nil {
		return nil, err
	}

	res.Outcome = gitops.OutcomeApplied

	return res, nil
}

// planLine is the plan of a stack in one line, for the log.
func planLine(p *Planned) string {
	var parts []string

	for _, rp := range p.Plan.Releases {
		part := rp.Release.Name + " " + rp.Action
		if n := len(rp.Changes); n > 0 {
			part += fmt.Sprintf(" (%d changes)", n)
		}

		parts = append(parts, part)
	}

	for _, sp := range p.Plan.Secrets {
		if sp.Action != secretKeep {
			parts = append(parts, "secret "+sp.Path+" "+sp.Action)
		}
	}

	if len(parts) == 0 {
		return "nothing to do"
	}

	line := strings.Join(parts, ", ")
	if p.Blocked != nil {
		line += "; blocked"
	}

	return line
}
