// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"bytes"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// checkCluster is the cluster of the sample tree whose stack workbook-ns-apps
// upgrades a job; the others are unchanged.
func checkCluster(checks map[string]string) *cluster {
	return &cluster{members: oneServer, checks: checks, plans: map[string]string{
		"default": planOf("workbook-cluster", "default", "unchanged", ""),
		"apps":    planOf("workbook-ns-apps", "apps", "upgrade", `{"kind":"job","name":"api","action":"update"}`),
		"web":     planOf("workbook-ns-web", "web", "unchanged", ""),
	}}
}

// applyChecked applies the sample tree with the binding b against c and
// returns the result and the details of the events.
func applyChecked(t *testing.T, b *config.GitOpsBinding, c *cluster) (*gitops.Result, []string) {
	t.Helper()

	var events []string

	res, err := (&BindingApplier{}).ApplyTree(t.Context(), b, fetchedTree(), &gitops.Origin{}, c, func(e gitops.Event) { events = append(events, e.Details) }, nil)
	if err != nil {
		t.Fatalf("ApplyTree: %v\n%s", err, strings.Join(events, "\n"))
	}

	return res, events
}

// outcomes are the outcomes of the stacks of a run by name.
func outcomes(res *gitops.Result) map[string]string {
	out := map[string]string{}
	for _, s := range res.Stacks {
		out[s.Stack] = s.Outcome
	}

	return out
}

// A run asks the servers once for all its stacks and sends only those they
// answer to send: the two unchanged stacks are neither planned nor applied,
// and the outcome lists them as unchanged.
func TestRun_SkipsUnchanged(t *testing.T) {
	t.Parallel()

	b := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply}}
	c := checkCluster(map[string]string{"workbook-cluster": "unchanged", "workbook-ns-apps": "package", "workbook-ns-web": "unchanged"})

	res, events := applyChecked(t, b, c)

	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.checked) != 1 || !slices.Equal(c.checked[0], []string{"workbook-cluster", "workbook-ns-apps", "workbook-ns-web"}) {
		t.Fatalf("checked %v", c.checked)
	}

	// workbook-ns-apps is planned by the run, then by its apply.
	if c.planned != 2 || c.operated != 1 || !slices.Equal(c.applies, []string{"apps"}) {
		t.Fatalf("planned %d, applies %v", c.planned, c.applies)
	}

	want := map[string]string{"workbook-cluster": gitops.OutcomeUnchanged, "workbook-ns-apps": gitops.OutcomeApplied, "workbook-ns-web": gitops.OutcomeUnchanged}
	if got := outcomes(res); !maps.Equal(got, want) || res.Outcome != gitops.OutcomeApplied {
		t.Fatalf("outcomes %v, run %s", got, res.Outcome)
	}

	if !slices.Contains(events, "stack workbook-ns-web: "+gitops.NotSent) {
		t.Fatalf("events:\n%s", strings.Join(events, "\n"))
	}

	// A skipped stack counts as in sync for the status of the binding.
	st := &gitops.BindingStatus{}
	st.Succeeded(res, time.Now())

	if st.Phase != gitops.PhaseInSync {
		t.Fatalf("phase %s", st.Phase)
	}
}

// A run of a binding whose policy says full, and the runner of workbook
// plan and apply with --full, ask nothing and plan every stack.
func TestRun_Full(t *testing.T) {
	t.Parallel()

	b := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply, Full: true}}
	c := checkCluster(map[string]string{"workbook-cluster": "unchanged", "workbook-ns-apps": "unchanged", "workbook-ns-web": "unchanged"})

	res, _ := applyChecked(t, b, c)

	c.mu.Lock()
	// Three plans of the run, one of the apply.
	if len(c.checked) != 0 || c.planned != 4 || !slices.Equal(c.applies, []string{"apps"}) || res.Outcome != gitops.OutcomeApplied {
		t.Fatalf("checked %v, planned %d, applies %v, run %s", c.checked, c.planned, c.applies, res.Outcome)
	}
	c.mu.Unlock()

	tr, stacks := sampleStacks(t)
	c = checkCluster(map[string]string{"workbook-cluster": "unchanged", "workbook-ns-apps": "unchanged", "workbook-ns-web": "unchanged"})

	plans, err := (&Runner{Client: c, Tree: tr.Manifest.Tree.Name, Full: true}).Plan(t.Context(), stacks)
	if err != nil {
		t.Fatal(err)
	}

	if len(c.checked) != 0 || c.planned != 3 || slices.ContainsFunc(plans, func(p *Planned) bool { return p.NotSent }) {
		t.Fatalf("checked %v, planned %d", c.checked, c.planned)
	}

	// Without --full the plan asks, plans nothing, and shows the stacks as
	// not sent.
	c = checkCluster(map[string]string{"workbook-cluster": "unchanged", "workbook-ns-apps": "unchanged", "workbook-ns-web": "unchanged"})

	if plans, err = (&Runner{Client: c, Tree: tr.Manifest.Tree.Name}).Plan(t.Context(), stacks); err != nil {
		t.Fatal(err)
	}

	if len(c.checked) != 1 || c.planned != 0 || len(plans) != 3 || !plans[1].NotSent || HasChanges(plans[1]) {
		t.Fatalf("checked %v, planned %d, plans %+v", c.checked, c.planned, plans)
	}

	var out bytes.Buffer
	if RenderPlan(&out, tr, "global", plans) || strings.Count(out.String(), gitops.NotSent) != 3 {
		t.Fatalf("the plan:\n%s", out.String())
	}
}

// Servers without the check have every stack sent, with one warning for
// the run.
func TestRun_CheckUnavailable(t *testing.T) {
	t.Parallel()

	b := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply}}
	c := checkCluster(nil)

	res, events := applyChecked(t, b, c)

	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.checked) != 1 || c.planned != 4 || !slices.Equal(c.applies, []string{"apps"}) || res.Outcome != gitops.OutcomeApplied {
		t.Fatalf("checked %v, planned %d, applies %v", c.checked, c.planned, c.applies)
	}

	warning := "warning: the servers cannot check stacks; every stack is sent"
	if n := slices.Index(events, warning); n < 0 || slices.Index(events[n+1:], warning) >= 0 {
		t.Fatalf("events:\n%s", strings.Join(events, "\n"))
	}
}

// The servers have a stack sent whose last apply kept a release to remove
// because prune was off. A run without prune plans the remove, keeps the
// release, and is in sync: the stack is no failure, and its outcome gives
// the reason it was sent. A run with prune removes the release.
func TestRun_KeptReleaseIsSent(t *testing.T) {
	t.Parallel()

	newCluster := func() *cluster {
		return &cluster{members: oneServer, checks: map[string]string{"workbook-cluster": "unchanged", "workbook-ns-apps": "failed", "workbook-ns-web": "unchanged"}, plans: map[string]string{
			"apps": planOf("workbook-ns-apps", "apps", "remove", `{"kind":"service","name":"api","action":"delete"}`),
		}}
	}

	b := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply}}
	c := newCluster()

	res, events := applyChecked(t, b, c)

	var apps gitops.StackOutcome

	for _, s := range res.Stacks {
		if s.Stack == "workbook-ns-apps" {
			apps = s
		}
	}

	if res.Outcome != gitops.OutcomeInSync || apps.Outcome != gitops.OutcomeInSync || !strings.Contains(apps.SendReason, "kept a release to remove without prune") || c.operated != 0 {
		t.Fatalf("result %+v, operated %d", res, c.operated)
	}

	if !slices.ContainsFunc(events, func(e string) bool {
		return strings.HasPrefix(e, "stack workbook-ns-apps: r remove (1 changes) (sent: its last apply did not do all it planned")
	}) {
		t.Fatalf("events:\n%s", strings.Join(events, "\n"))
	}

	pruned := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply, Prune: true}}
	c = newCluster()

	if res, _ = applyChecked(t, pruned, c); res.Outcome != gitops.OutcomeApplied || !slices.Equal(c.applies, []string{"apps"}) {
		t.Fatalf("result %+v, applies %v", res, c.applies)
	}
}

// A heal applies the drifted releases again whatever the servers' record
// says: it asks nothing.
func TestHealTree_DoesNotCheck(t *testing.T) {
	t.Parallel()

	c := checkCluster(map[string]string{"workbook-ns-apps": "unchanged"})
	c.plans["apps"] = planOf("workbook-ns-apps", "apps", "upgrade", `{"kind":"job","name":"api","action":"update"}`)

	b := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply}}
	_, _ = (&BindingApplier{}).HealTree(t.Context(), b, fetchedTree(), &gitops.Origin{}, c, func(gitops.Event) {}, nil,
		[]gitops.DriftedRelease{{Stack: "workbook-ns-apps", Namespace: "apps", Release: "r"}})

	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.checked) != 0 || c.planned == 0 {
		t.Fatalf("checked %v, planned %d", c.checked, c.planned)
	}
}

// sampleStacks are the sample tree and its stacks in the region global.
func sampleStacks(t *testing.T) (*Tree, []*Stack) {
	t.Helper()

	tr, err := Load(sampleTree())
	if err != nil {
		t.Fatal(err)
	}

	stacks, err := Build(tr, "global", nil, testResolver())
	if err != nil {
		t.Fatal(err)
	}

	return tr, stacks
}
