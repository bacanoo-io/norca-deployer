// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"testing/fstest"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// buildRegion is the region the stacks of a workbook binding are built
// for: the binding's, else the region of the servers the client asks (every
// region is its own cluster, so a binding that names none serves the region
// of its servers). The GitOps runner gives the binding the region it read for
// the fetch, so the servers are asked once. The region is kept for the
// clients of the binding's stacks outside a run (knownRegion).
func (a *BindingApplier) buildRegion(ctx context.Context, b *config.GitOpsBinding, client gitops.APIClient) (string, error) {
	region := b.Region
	if region == "" {
		var err error
		if region, err = gitops.ServersRegion(ctx, client); err != nil {
			return "", fmt.Errorf("the binding names no region, and the region of the servers was not read (%w): set region on the binding", err)
		}

		if err := config.CheckRegionName(region); err != nil {
			return "", fmt.Errorf("the region of the servers: %w", err)
		}
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	if a.regions == nil {
		a.regions = map[string]string{}
	}

	a.regions[b.Name] = region

	return region, nil
}

// knownRegion is the region of the binding outside a run: the binding's,
// else the one its last run was built for; "" before a run, which
// Config.Region takes as the only region block of the configuration.
func (a *BindingApplier) knownRegion(b *config.GitOpsBinding) string {
	if b.Region != "" {
		return b.Region
	}

	a.mu.RLock()
	defer a.mu.RUnlock()

	return a.regions[b.Name]
}

// The GitOps controller finds the heal of a tree binding and the clients of
// its stacks by these.
var (
	_ gitops.HealDecider  = (*BindingApplier)(nil)
	_ gitops.TreeHealer   = (*BindingApplier)(nil)
	_ gitops.StackClients = (*BindingApplier)(nil)
	_ gitops.TreeLayers   = (*BindingApplier)(nil)
)

// BindingApplier runs tree bindings for the GitOps controller
// (platform-management-design.md §11): the fetched tree is built into its
// stacks, checked, planned whole, and applied in order, as tree apply does.
type BindingApplier struct {
	// Deployer is the version of this program, for the preflight.
	Deployer string
	// Config is the startup configuration of the tree commands
	// (--workbook-config): the values block for the value forms and the
	// limits. Nil allows plain values only and the default limits.
	Config *Config
	// PruneJobs allows the deletes of jobs with the policy's prune: the tree
	// line of a node plan sets it.
	PruneJobs bool
	// Plan, when set, is the node plan whose objects the tree must not
	// claim (PlanConflicts).
	Plan *config.DeploymentPlan
	// PlanObjects are the objects the apply of the node plan of the
	// bindings creates (PlanObjects), without the checks of Plan: a refused
	// take-over of one says to run once with --adopt. Nil takes those of
	// Plan.
	PlanObjects map[string]bool
	// Self is the watcher's own job (tree watch): a stack whose plan
	// changes it is held for a tree apply, and its drift is never healed
	// (design §11a, self-management).
	Self *SelfJob
	// TokenRequired blocks a stack that neither a scoped token nor the
	// region's token of Config names: it is never planned or applied with
	// the token of the client the run was given. norca-gitops sets it, whose
	// own identity never applies (gitops-operator-design.md 5.2).
	TokenRequired bool
	// LayerBound is what the layers of the workbook can't leave, as the
	// error of a layer that leaves it names it (LocalRootIn); empty is the
	// repository, the fetched one of a binding.
	LayerBound string

	// mu guards Config and Self, which a reload replaces (SetConfig),
	// graphs and regions.
	mu sync.RWMutex
	// graphs are the graphs of the trees of the last runs, by binding.
	graphs map[string]treeGraph
	// regions are the regions the last runs were built for, by binding.
	regions map[string]string
}

// treeGraph is the graph of the tree of a run and its commit.
type treeGraph struct {
	commit string
	graph  []GraphStack
}

// RenderGraph writes the order of the stacks and the dependencies of their
// releases of the tree of the binding's last run (design §7.10) as text,
// dot, mermaid or json, and returns its commit; ok is false before a run
// built the tree.
func (a *BindingApplier) RenderGraph(binding, format string) (commit string, out []byte, ok bool, err error) {
	a.mu.RLock()
	g, ok := a.graphs[binding]
	a.mu.RUnlock()
	if !ok {
		return "", nil, false, nil
	}
	var buf bytes.Buffer
	if format == "json" {
		err = json.NewEncoder(&buf).Encode(g.graph)
	} else {
		err = RenderGraph(&buf, g.graph, format)
	}
	return g.commit, buf.Bytes(), true, err
}

// keepGraph records the graph of the tree of a run.
func (a *BindingApplier) keepGraph(binding, commit string, graph []GraphStack) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.graphs == nil {
		a.graphs = map[string]treeGraph{}
	}
	a.graphs[binding] = treeGraph{commit: commit, graph: graph}
}

// SetConfig replaces the startup configuration and the own job (a reload
// of tree watch); a run under way keeps what it started with.
func (a *BindingApplier) SetConfig(cfg *Config, self *SelfJob) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Config, a.Self = cfg, self
}

// current is the startup configuration and the own job.
func (a *BindingApplier) current() (*Config, *SelfJob) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.Config, a.Self
}

// ApplyTree is the run of a tree binding after the fetch and the
// verification. Stage A holds for the whole tree: an invalid file, a
// version outside the tree's requires, or a stack a guard blocks applies
// nothing. Mixed server versions are retried later. A plan-only binding
// stops after the plans. A non-nil isolation asks the servers before the
// first stack is sent: no signature vouches for the tree.
func (a *BindingApplier) ApplyTree(ctx context.Context, b *config.GitOpsBinding, fetched *gitops.FetchResult, origin *gitops.Origin, client gitops.APIClient, report func(gitops.Event), isolation *gitops.IsolationCheck) (*gitops.Result, error) {
	repo, dir, err := fetchedFS(fetched)
	if err != nil {
		return nil, err
	}

	return a.ApplyFS(ctx, b, repo, dir, fetched.CommitSHA, origin, client, report, isolation)
}

// fetchedFS is the file system of a fetched tree, and the directory of the
// tree in it: the fetched part of the repository, the tree at its subpath
// and the layers the fetch was asked for at their paths (LayerDirs).
func fetchedFS(fetched *gitops.FetchResult) (repo fstest.MapFS, dir string, err error) {
	dir = cleanDir(fetched.Subpath)
	repo = fstest.MapFS{}

	add := func(name, at string, data []byte) error {
		// The fetch gives valid names; a name that is none ("." hides the
		// tree, a leading "/" loops a walk) is refused here too.
		if name == "." || !fs.ValidPath(name) {
			return fmt.Errorf("the fetched workbook has the file %q, which is no path below its root", name)
		}
		repo[path.Join(at, name)] = &fstest.MapFile{Data: data, Mode: 0o644}

		return nil
	}

	for name, data := range fetched.Files {
		if err := add(name, dir, data); err != nil {
			return nil, "", err
		}
	}

	for name, data := range fetched.Layers {
		if err := add(name, rootLayer, data); err != nil {
			return nil, "", err
		}
	}

	return repo, dir, nil
}

// builtTree is the tree of a binding's run built into its stacks, with
// what the run takes of the startup configuration.
type builtTree struct {
	tree   *Tree
	stacks []*Stack
	cfg    *Config
	self   *SelfJob
	kinds  map[string]bool
	region string
}

// build loads the tree of a binding's run and builds its stacks, the value
// forms resolved as the startup configuration allows; it checks them and
// the versions of the servers of the region (stage A). keepGraph records
// the graph of the tree for the binding.
func (a *BindingApplier) build(ctx context.Context, b *config.GitOpsBinding, repo fs.FS, dir, commit string, client gitops.APIClient,
	say func(phase, format string, args ...any), keepGraph bool,
) (*builtTree, error) {
	t, err := loadAt(repo, dir, cmp.Or(a.LayerBound, boundRepository))
	if err != nil {
		return nil, fmt.Errorf("the workbook: %w", err)
	}

	region, err := a.buildRegion(ctx, b, client)
	if err != nil {
		return nil, err
	}

	cfg, self := a.current()
	if cfg == nil {
		cfg = &Config{}
	}

	if b.Prune() && !cfg.PruneAllowed() {
		return nil, errors.New("the policy prunes, and limits.prune of the workbook configuration does not allow it")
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
		return nil, fmt.Errorf("the workbook: %w", err)
	}

	if keepGraph {
		a.keepGraph(b.Name, commit, Graph(t, stacks))
	}

	SetAtomic(stacks, cfg.Limits.OnFailure != OnFailureStop)

	if err := CheckSyntax(stacks); err != nil {
		return nil, fmt.Errorf("the workbook: %w", err)
	}

	if a.Plan != nil {
		if err := PlanConflicts(t, stacks, a.Plan); err != nil {
			return nil, fmt.Errorf("the workbook and the plan: %w", err)
		}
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
		return nil, fmt.Errorf("%w: the servers of the region %s run %s: an upgrade runs, the workbook is applied after it", gitops.ErrRetryLater, region, rep.ServerList())
	}

	return &builtTree{tree: t, stacks: stacks, cfg: cfg, self: self, kinds: kinds, region: region}, nil
}

// ApplyFS is ApplyTree of the tree in the directory dir of repo, whose
// layers stay in repo (LoadAt): a fetched one, or the directory the tree
// line of a node plan names (commit and origin empty, and no isolation: the
// plan's own files).
func (a *BindingApplier) ApplyFS(ctx context.Context, b *config.GitOpsBinding, repo fs.FS, dir, commit string, origin *gitops.Origin, client gitops.APIClient,
	report func(gitops.Event), isolation *gitops.IsolationCheck,
) (*gitops.Result, error) {
	say := func(phase, format string, args ...any) {
		report(gitops.Event{Phase: phase, Details: fmt.Sprintf(format, args...), Commit: commit})
	}

	bt, err := a.build(ctx, b, repo, dir, commit, client, say, true)
	if err != nil {
		return nil, err
	}

	t, stacks, cfg, self, kinds, region := bt.tree, bt.stacks, bt.cfg, bt.self, bt.kinds, bt.region

	auto, err := autoApply(b)
	if err != nil {
		return nil, err
	}

	clientFor, err := scopedClients(cfg, region, client, a.TokenRequired)
	if err != nil {
		return nil, err
	}

	runner := &Runner{
		Client: client, ClientFor: clientFor, Report: report, Tree: t.Manifest.Tree.Name,
		Guards: Guards{Prune: b.Prune(), PruneJobs: a.PruneJobs, PruneData: b.PruneData(), Kinds: kinds}, Commit: commit, Origin: origin,
		TestAfterApply: cfg.Limits.Test == TestAfterApply,
		RollbackRun:    cfg.Limits.RollbackScope == RollbackScopeRun,
		Isolation:      isolation,
		Packer:         gitops.PackerOf(ctx),
		Full:           b.Full(),
		// gitops run --adopt, apply --adopt: for this run only.
		Adopt:       gitops.AdoptOf(ctx),
		AdoptFlag:   gitops.AdoptFlagOf(ctx),
		PlanObjects: a.planObjects(),
	}
	runner.RollbackTests = runner.TestAfterApply && cfg.Limits.OnFailure != OnFailureStop

	orphans, err := runner.Orphans(ctx, stacks, region)
	switch {
	case err != nil && b.Prune():
		// Without the search the commit would count as applied, and nothing
		// would remove the releases later.
		return nil, fmt.Errorf("prune: the releases of removed namespace directories were not looked for: %w", err)
	case err != nil:
		say(gitops.PhasePlan, "warning: the releases of removed namespace directories were not looked for: %v", err)
	}

	stacks = WithOrphans(stacks, orphans, region)

	plans, err := runner.Plan(ctx, stacks)
	if err != nil {
		return nil, err
	}

	res := &gitops.Result{Stack: t.Manifest.Tree.Name, Commit: commit, Stacks: []gitops.StackOutcome{}}
	pending := []*Stack{}

	for _, p := range plans {
		outcome := gitops.OutcomeInSync

		switch {
		case p.NotSent:
			// In sync, as a stack the servers planned unchanged.
			outcome = gitops.OutcomeUnchanged
		case HasChanges(p):
			outcome = gitops.OutcomePlanned
			pending = append(pending, p.Stack)
		}

		say(gitops.PhasePlan, "stack %s: %s", p.Stack.Name, planLine(p))
		res.Stacks = append(res.Stacks, gitops.StackOutcome{Stack: p.Stack.Name, Namespace: p.Stack.Namespace, Outcome: outcome, SendReason: p.SendReason})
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

	// The policy per stack: a stack whose plan changes a kind outside
	// auto_apply is held for a person, and so is every stack after it.
	var apply []*Stack

	held := ""

	for _, p := range plans {
		if !HasChanges(p) {
			continue
		}

		reason := ""

		switch {
		case held != "":
			reason = "the stack " + held + " before it is held"
		case touchesSelf(p, self):
			reason = "its plan changes the watcher's own job " + self.String() + ", which only a workbook apply changes"
			held = p.Stack.Name
		default:
			if kind := outside(p, auto); kind != "" {
				reason = "its plan changes the kind " + kind + ", which policy.auto_apply does not name"
				held = p.Stack.Name
			}
		}

		if reason == "" {
			apply = append(apply, p.Stack)

			continue
		}

		for i := range res.Stacks {
			if res.Stacks[i].Stack == p.Stack.Name {
				res.Stacks[i].Outcome, res.Stacks[i].Reason = gitops.OutcomeHeld, reason
			}
		}

		say(gitops.PhasePlan, "stack %s is held for workbook apply: %s", p.Stack.Name, reason)
	}

	if len(apply) == 0 {
		res.Outcome = gitops.OutcomePlanned

		return res, nil
	}

	applied, err := runner.Apply(ctx, apply)

	for _, ar := range applied {
		for i := range res.Stacks {
			if res.Stacks[i].Stack == ar.Stack {
				res.Stacks[i].Outcome, res.Stacks[i].Operation = ar.Outcome, ar.Operation
			}
		}

		if ar.Operation != "" {
			res.Operation = ar.Operation
		}

		// The releases whose deployments wait for approval: the stacks
		// after them are applied, as the servers apply the releases after
		// one in a stack.
		res.Gated = append(res.Gated, ar.Gated...)
	}

	if err != nil {
		return nil, err
	}

	// A stack that waited for another operation and then had nothing to do
	// applied nothing: the run is in sync unless a stack applied, as the run
	// of a stack binding is.
	res.Outcome = gitops.OutcomeInSync

	for _, s := range res.Stacks {
		if s.Outcome == gitops.OutcomeApplied {
			res.Outcome = gitops.OutcomeApplied

			break
		}
	}

	return res, nil
}

// planObjects are the objects of the node plan a refused take-over is
// hinted for: PlanObjects, else those of Plan.
func (a *BindingApplier) planObjects() map[string]bool {
	if a.PlanObjects != nil {
		return a.PlanObjects
	}

	return PlanObjects(a.Plan)
}

// HealTree heals the drift of releases whose write-only secrets changed (a
// CSI volume's secrets, the OIDC client secret of an auth method), which a
// rollback can't restore: a revision holds no secrets (gitops.TreeHealer).
// The fetched tree (the binding's last good commit) is built as a run
// builds it, so the value forms of the secrets are resolved again, and
// only the stacks that own the drifted releases are planned and applied:
// each with the client given (the daemon's token, not the scoped tokens),
// whatever policy.auto_apply says (the heal policy decided). A stack's plan
// must apply exactly the drifted releases again with the content of their
// deployed revision (the servers plan a drifted release of unchanged
// content as an upgrade with its drift): a release that would be
// installed, upgraded to other content, or removed, a secret written, a
// value generated, or the watcher's own job blocks the heal, and so do the
// guards of a run (prune, the kinds of limits.kinds, max_changes). Nothing
// is applied when a stack is blocked. No tests run.
func (a *BindingApplier) HealTree(ctx context.Context, b *config.GitOpsBinding, fetched *gitops.FetchResult, origin *gitops.Origin, client gitops.APIClient,
	report func(gitops.Event), isolation *gitops.IsolationCheck, drifted []gitops.DriftedRelease,
) (*gitops.Result, error) {
	commit := fetched.CommitSHA
	say := func(phase, format string, args ...any) {
		report(gitops.Event{Phase: phase, Details: fmt.Sprintf(format, args...), Commit: commit})
	}

	repo, dir, err := fetchedFS(fetched)
	if err != nil {
		return nil, err
	}

	bt, err := a.build(ctx, b, repo, dir, commit, client, say, false)
	if err != nil {
		return nil, err
	}

	stacks, err := healStacks(bt.stacks, drifted)
	if err != nil {
		return nil, err
	}

	runner := &Runner{
		Client: client, Report: report, Tree: bt.tree.Manifest.Tree.Name,
		Guards: Guards{Prune: b.Prune(), PruneJobs: a.PruneJobs, PruneData: b.PruneData(), Kinds: bt.kinds}, Commit: commit, Origin: origin,
		Isolation: isolation,
		Only:      healOnly(drifted, b.Prune(), bt.self),
		Packer:    gitops.PackerOf(ctx),
		// A drifted release is applied again whatever the record of its
		// stack says: the servers' check does not look at the resources
		// of a release.
		Full: true,
	}

	// A heal of the daemon and the watcher goes with their client's token;
	// with TokenRequired each stack goes with its own token, as in a run.
	if a.TokenRequired {
		if runner.ClientFor, err = scopedClients(bt.cfg, bt.region, client, true); err != nil {
			return nil, err
		}
	}

	plans, err := runner.Plan(ctx, stacks)
	if err != nil {
		return nil, err
	}

	res := &gitops.Result{Stack: bt.tree.Manifest.Tree.Name, Commit: commit, Stacks: []gitops.StackOutcome{}}

	var blocked []string

	for _, p := range plans {
		say(gitops.PhasePlan, "heal: stack %s: %s", p.Stack.Name, planLine(p))
		res.Stacks = append(res.Stacks, gitops.StackOutcome{Stack: p.Stack.Name, Namespace: p.Stack.Namespace, Outcome: gitops.OutcomeInSync})

		if p.Blocked != nil {
			blocked = append(blocked, "stack "+p.Stack.Name+": "+p.Blocked.Error())
		}
	}

	if err := CheckChanges(plans, bt.cfg.MaxChanges(), false); err != nil {
		blocked = append(blocked, err.Error())
	}

	if len(blocked) > 0 {
		return nil, fmt.Errorf("%w: nothing is healed: %s", ErrBlocked, strings.Join(blocked, "; "))
	}

	applied, err := runner.Apply(ctx, stacks)

	for _, ar := range applied {
		for i := range res.Stacks {
			if res.Stacks[i].Stack == ar.Stack {
				res.Stacks[i].Outcome, res.Stacks[i].Operation = ar.Outcome, ar.Operation
			}
		}

		if ar.Operation != "" {
			res.Operation = ar.Operation
		}

		if ar.Outcome == gitops.OutcomeApplied {
			res.Outcome = gitops.OutcomeApplied
		}
	}

	if err != nil {
		return nil, err
	}

	if res.Outcome == "" {
		res.Outcome = gitops.OutcomeInSync
	}

	return res, nil
}

// healStacks are the stacks of the tree that own the drifted releases, in
// the order of the tree; a stack the tree no longer has is an error.
func healStacks(stacks []*Stack, drifted []gitops.DriftedRelease) ([]*Stack, error) {
	want := map[string]bool{}
	for _, d := range drifted {
		want[d.Stack] = true
	}

	var out []*Stack

	for _, s := range stacks {
		if want[s.Name] {
			out = append(out, s)
			delete(want, s.Name)
		}
	}

	if len(want) > 0 {
		return nil, fmt.Errorf("the workbook has no stack %s, which owns drifted releases", strings.Join(slices.Sorted(maps.Keys(want)), ", "))
	}

	return out, nil
}

// healOnly is the check of a heal's plan of a stack: the plan applies the
// drifted releases again with the content of their deployed revision (an
// upgrade the servers planned for the drift) and nothing else. A drifted
// release planned unchanged blocks it too: its drift is gone, or the
// servers do not apply a drifted release of unchanged content again, and
// a heal that applies nothing would leave the secrets as they are.
func healOnly(drifted []gitops.DriftedRelease, prune bool, self *SelfJob) func(*Stack, *gitops.StackPlan) error {
	want := map[gitops.ReleaseRef]bool{}
	for _, d := range drifted {
		want[gitops.ReleaseRef{Namespace: d.Namespace, Name: d.Release}] = true
	}

	return func(s *Stack, p *gitops.StackPlan) error {
		var reasons []string

		for _, rp := range p.Releases {
			name := rp.Release.Namespace + "/" + rp.Release.Name

			switch {
			case rp.Action == actionUnchanged || rp.Action == actionDisabled:
				if want[rp.Release] {
					reasons = append(reasons, "the servers plan the drifted release "+name+
						" as "+rp.Action+": its drift is gone, or they do not apply a drifted release of unchanged content again")
				}
			case rp.Action == actionRemove && !prune:
				// The servers keep it.
			case !want[rp.Release]:
				reasons = append(reasons, "the plan would "+rp.Action+" the release "+name+", which did not drift")
			case rp.Action != actionUpgrade || len(rp.Drift) == 0:
				reasons = append(reasons, "the release "+name+" at this commit is not what it deployed (the plan would "+rp.Action+
					" it): a heal applies only the deployed content again; apply the commit with workbook apply")
			}
		}

		for _, sp := range p.Secrets {
			if sp.Action != secretKeep {
				reasons = append(reasons, "the plan would "+sp.Action+" the secret "+sp.Path)
			}
		}

		if len(p.Generate) > 0 {
			reasons = append(reasons, "the plan would generate values")
		}

		if touchesSelf(&Planned{Stack: s, Plan: p, Prune: prune}, self) {
			reasons = append(reasons, "the plan changes the watcher's own job "+self.String()+", which only a workbook apply changes")
		}

		if len(reasons) == 0 {
			return nil
		}

		return fmt.Errorf("%w: a heal applies only the drifted releases again: %s", ErrBlocked, strings.Join(reasons, "; "))
	}
}

// planLine is the plan of a stack in one line, for the log.
func planLine(p *Planned) string {
	var parts []string

	for _, rp := range p.Plan.Releases {
		var part strings.Builder

		part.WriteString(rp.Release.Name + " " + rp.Action)
		if n := len(rp.Changes); n > 0 {
			fmt.Fprintf(&part, " (%d changes)", n)
		}

		if rp.TakesOver != "" {
			part.WriteString(" (takes over " + rp.TakesOver + ")")
		}

		for _, c := range rp.Changes {
			if mark := gitops.TakeOverMark(c); mark != "" {
				part.WriteString(" [" + c.Kind + " " + c.Name + " " + mark + "]")
			}
		}

		parts = append(parts, part.String())
	}

	for _, sp := range p.Plan.Secrets {
		if sp.Action != secretKeep {
			parts = append(parts, "secret "+sp.Path+" "+sp.Action)
		}
	}

	line := strings.Join(parts, ", ")

	switch {
	case p.NotSent:
		return gitops.NotSent
	case len(parts) == 0:
		line = "nothing to do"
	case p.Blocked != nil:
		line += "; blocked"
	}

	if p.SendReason != "" {
		line += " (sent: " + p.SendReason + ")"
	}

	return line
}

// touchesSelf reports whether the plan of a stack changes the watcher's own
// job: a change of the job, or a release of the job's namespace installed
// with the job in its files or removed whole (the servers list no changes
// for them).
func touchesSelf(p *Planned, self *SelfJob) bool {
	if self == nil || p.Stack.Namespace != self.Namespace {
		return false
	}

	for _, rp := range p.Plan.Releases {
		if kept(p, rp) {
			continue
		}

		for _, c := range rp.Changes {
			if isSelf(self, p.Stack.Namespace, c.Kind, c.Name) {
				return true
			}
		}

		switch {
		case rp.Action == actionRemove:
			return true
		case rp.Action == actionInstall && len(rp.Changes) == 0 && definesJob(p.Stack, self.Job):
			return true
		}
	}

	return false
}

// kept reports whether the plan would remove the release and the run does
// not prune: the servers keep it, and it changes nothing.
func kept(p *Planned, rp gitops.ReleasePlan) bool {
	return rp.Action == actionRemove && !p.Prune
}

// isSelf reports whether a resource is the watcher's own job.
func isSelf(self *SelfJob, namespace, resourceType, name string) bool {
	return self != nil && namespace == self.Namespace && resourceKind(resourceType) == KindJob && name == self.Job
}

// definesJob reports whether a job file of a stack defines the job id.
func definesJob(s *Stack, id string) bool {
	needle := []byte(`job "` + id + `"`)
	for name, data := range s.Files {
		if strings.HasSuffix(name, ".norca.hcl") && bytes.Contains(data, needle) {
			return true
		}
	}

	return false
}

// autoApply is the set of kinds the policy of a binding applies by
// itself: nil (every kind) when the policy names none, empty for [].
func autoApply(b *config.GitOpsBinding) (map[string]bool, error) {
	if b.Policy == nil || b.Policy.AutoApply == nil {
		return nil, nil
	}

	if len(*b.Policy.AutoApply) == 0 {
		return map[string]bool{}, nil
	}

	set, err := KindSelector(*b.Policy.AutoApply)
	if err != nil {
		return nil, fmt.Errorf("policy auto_apply: %w", err)
	}

	return set, nil
}

// outside is a kind the plan changes that auto is without; "" when every
// kind it changes is in it, or auto is nil.
func outside(p *Planned, auto map[string]bool) string {
	if auto == nil {
		return ""
	}

	for _, rp := range p.Plan.Releases {
		if kept(p, rp) {
			continue
		}

		for _, c := range rp.Changes {
			if kind := resourceKind(c.Kind); !auto[kind] {
				return kind
			}
		}
	}

	for _, sp := range p.Plan.Secrets {
		if sp.Action != secretKeep && !auto[KindSecret] {
			return KindSecret
		}
	}

	if len(p.Plan.Generate) > 0 && !auto[KindSecret] {
		return KindSecret
	}

	return ""
}

// scopedClients gives each stack the token of the tree configuration's
// region block (design §5.3): its scoped token, else the region's token,
// else the daemon's own; with required, a stack none of them names is
// blocked. A token that is named and gives nothing blocks the stack: it is
// never applied with another token.
func scopedClients(cfg *Config, region string, base gitops.APIClient, required bool) (func(stack string, plan bool) (gitops.APIClient, error), error) {
	if len(cfg.Regions) == 0 {
		if required {
			return nil, fmt.Errorf("%w: no token for any stack: the configuration has no region block with tokens", ErrBlocked)
		}

		return nil, nil
	}

	reg, err := cfg.Region(region)
	if err != nil {
		return nil, err
	}

	hc, ok := base.(*gitops.HTTPClient)
	if !ok {
		if required {
			return nil, fmt.Errorf("%w: the tokens of the stacks need an HTTP client of the API, not %T", ErrBlocked, base)
		}

		return nil, nil
	}

	return func(stack string, plan bool) (gitops.APIClient, error) {
		source, name := reg.TokenFor(stack, plan)
		if source.IsZero() {
			if required {
				return nil, fmt.Errorf("%w: no token for stack %s: no scoped token names it and the region %s has no token", ErrBlocked, stack, reg.Name)
			}

			return base, nil
		}

		token, err := source.resolve(cfg)
		if err != nil || token == "" {
			what := "the token of the region " + reg.Name
			if name != "" {
				what = "the scoped token " + name
			}

			if err == nil {
				err = errors.New("it is empty")
			}

			return nil, fmt.Errorf("%w: %s gives no token (%w): the stack is never applied with another token", ErrBlocked, what, err)
		}

		scoped := *hc
		scoped.Token = token

		return &scoped, nil
	}, nil
}

// StackTokens reports whether the stacks go with tokens of their own
// (gitops.StackClients): with TokenRequired.
func (a *BindingApplier) StackTokens() bool { return a.TokenRequired }

// StackClient is the client of a stack of the tree binding b outside a run
// (gitops.StackClients): the rollback of a heal, the cancel of its
// operations, the reads that settle the image updates. With TokenRequired it
// is the client of a run of the stack (its scoped token, else the region's
// token), and an error when the stack has no token, which then goes with no
// other; without, the daemon's and the watcher's, it is base.
func (a *BindingApplier) StackClient(b *config.GitOpsBinding, base gitops.APIClient, stack string) (gitops.APIClient, error) {
	if !a.TokenRequired {
		return base, nil
	}

	cfg, _ := a.current()
	if cfg == nil {
		cfg = &Config{}
	}

	clientFor, err := scopedClients(cfg, a.knownRegion(b), base, true)
	if err != nil {
		return nil, err
	}

	return clientFor(stack, false)
}

// BindingClient is the client of what is the binding's and no stack's (the
// marker of its image updates, gitops.StackClients): with TokenRequired the
// region's token of the configuration (tokens.default of norca-gitops), and
// an error when there is none; without, base.
func (a *BindingApplier) BindingClient(b *config.GitOpsBinding, base gitops.APIClient) (gitops.APIClient, error) {
	if !a.TokenRequired {
		return base, nil
	}

	cfg, _ := a.current()
	if cfg == nil || len(cfg.Regions) == 0 {
		return nil, fmt.Errorf("%w: no token for the binding %s: the configuration has no region block with tokens", ErrBlocked, b.Name)
	}

	reg, err := cfg.Region(a.knownRegion(b))
	if err != nil {
		return nil, err
	}

	source := reg.TokenSource()
	if source.IsZero() {
		return nil, fmt.Errorf("%w: no token for the binding %s: the region %s has no token", ErrBlocked, b.Name, reg.Name)
	}

	hc, ok := base.(*gitops.HTTPClient)
	if !ok {
		return nil, fmt.Errorf("%w: the token of the binding %s needs an HTTP client of the API, not %T", ErrBlocked, b.Name, base)
	}

	token, err := source.resolve(cfg)
	if err == nil && token == "" {
		err = errors.New("it is empty")
	}

	if err != nil {
		return nil, fmt.Errorf("%w: the token of the region %s gives no token for the binding %s (%w)", ErrBlocked, reg.Name, b.Name, err)
	}

	own := *hc
	own.Token = token

	return &own, nil
}

// resolve reads a token: an environment variable, a file next to the
// configuration, or a plain value. An encrypted value needs the master
// key of the deployer, which a tree binding does not read.
func (t TokenSource) resolve(cfg *Config) (string, error) {
	switch {
	case t.Env != "":
		return os.Getenv(t.Env), nil
	case t.File != "":
		data, err := os.ReadFile(cfg.Path(t.File))
		if err != nil {
			return "", err
		}

		return strings.TrimSpace(string(data)), nil
	case strings.HasPrefix(strings.TrimSpace(t.Value), "!enc:"):
		return "", errors.New("an encrypted token is not read by a workbook binding: use token_env or token_file")
	}

	return t.Value, nil
}

// HealAllowed is the heal policy of a tree binding (design §11): a drift is
// healed when every drifted resource of every drifted release is of a kind
// policy.heal names. Jobs are not healed unless named: an operator's
// emergency job scale or stop should not be undone.
func (a *BindingApplier) HealAllowed(b *config.GitOpsBinding, drifted []gitops.DriftedRelease) (bool, error) {
	_, self := a.current()
	if b.Policy == nil || len(b.Policy.Heal) == 0 {
		return false, nil
	}

	heal, err := KindSelector(b.Policy.Heal)
	if err != nil {
		return false, fmt.Errorf("policy heal: %w", err)
	}

	for _, d := range drifted {
		for _, r := range d.Resources {
			if !heal[resourceKind(r.Type)] || isSelf(self, d.Namespace, r.Type, r.Name) {
				return false, nil
			}
		}
	}

	return len(drifted) > 0, nil
}
