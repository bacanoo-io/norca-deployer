// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// purge is the delete of a namespace with secrets in it, as the servers plan
// it.
func purge(name, counts string) gitops.ResourceChange {
	return gitops.ResourceChange{Kind: KindNamespace, Name: name, Action: actionDelete, Purge: counts}
}

// The secrets of a namespace are deleted with it only with --prune-data: the
// block names each such namespace and what would go.
func TestGuards_CheckPurge(t *testing.T) {
	t.Parallel()

	plan := planWith("upgrade", purge("team", "2 secret(s)"), purge("old", "1 secret(s), 1 secret engine(s)"), purge("empty", ""))

	tests := []struct {
		name   string
		guards Guards
		plan   *gitops.StackPlan
		want   []string
	}{
		{name: "prune alone", guards: Guards{Prune: true}, plan: plan, want: []string{
			"the delete of the namespace team of the release apps/workbook-apps deletes its secrets too (2 secret(s)): it needs --prune-data",
			"the namespace old of the release apps/workbook-apps deletes its secrets too (1 secret(s), 1 secret engine(s)): it needs --prune-data",
		}},
		{name: "prune-data", guards: Guards{Prune: true, PruneData: true}, plan: plan},
		{name: "no secrets", guards: Guards{Prune: true}, plan: planWith("upgrade", purge("empty", ""))},
		{name: "without prune", plan: planWith("upgrade", purge("team", "2 secret(s)")), want: []string{"needs --prune"}},
		{name: "a release that stays", plan: planWith("remove", purge("team", "2 secret(s)"))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := tt.guards.Check(tt.plan)
			if len(tt.want) == 0 {
				if err != nil {
					t.Fatalf("Check = %v, want none", err)
				}

				return
			}

			if !errors.Is(err, ErrBlocked) {
				t.Fatalf("Check = %v, want a block", err)
			}

			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Check = %v, want %q", err, want)
				}
			}

			if strings.Contains(err.Error(), "namespace empty") {
				t.Errorf("Check = %v, which names a namespace without secrets", err)
			}
		})
	}
}

// The servers are told that secrets may go only with both flags.
func TestRunner_PurgeSecrets(t *testing.T) {
	t.Parallel()

	for _, g := range []Guards{{}, {Prune: true}, {PruneData: true}, {Prune: true, PruneData: true}} {
		r := &Runner{Client: &fakeAPI{}, Guards: g}

		want := g.Prune && g.PruneData
		if got := r.run(context.Background(), r.Client, testStack(), false).PurgeSecrets; got != want {
			t.Errorf("%+v: PurgeSecrets %t, want %t", g, got, want)
		}
	}
}

func TestRenderPlan_Purge(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	tr := &Tree{Manifest: &Manifest{Tree: TreeBlock{Name: "acme"}}}
	RenderPlan(&buf, tr, "eu-1", []*Planned{{Stack: testStack(), Plan: planWith("upgrade", purge("team", "2 secret(s)")), Prune: true}})

	if want := "- namespace        team (deletes its secrets too: 2 secret(s))\n"; !strings.Contains(buf.String(), want) {
		t.Errorf("the plan has no %q:\n%s", want, buf.String())
	}
}

// A saved plan names the secrets that go, and one that named none is stale
// when there are some now.
func TestSavedPlan_Purge(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	tr := &Tree{Manifest: &Manifest{Tree: TreeBlock{Name: "acme"}}}
	g := Guards{Prune: true, PruneData: true}
	plan := func(counts string) *SavedPlan {
		p := &Planned{Stack: testStack(), Plan: planWith("upgrade", purge("team", counts)), Prune: true}

		return NewSavedPlan(tr, "eu-1", []*Planned{p}, g, false, nil, "v0.9.1", now)
	}

	if got := plan("2 secret(s)").Stacks[0].Releases[0].Changes[0].Purge; got != "2 secret(s)" {
		t.Errorf("the saved plan has the purge %q", got)
	}

	if err := CheckApply(plan("2 secret(s)"), plan("2 secret(s)"), DefaultMaxPlanAge, now); err != nil {
		t.Errorf("the same plan: %v", err)
	}

	if err := CheckApply(plan(""), plan("2 secret(s)"), DefaultMaxPlanAge, now); err == nil || !strings.Contains(err.Error(), "2 secret(s)") {
		t.Errorf("a plan with secrets that the approved one had not: %v", err)
	}
}

// A workbook binding follows the rule from its policy: without prune_data
// the stack is blocked before its apply.
func TestBindingApplier_PruneData(t *testing.T) {
	t.Parallel()

	for _, pruneData := range []bool{false, true} {
		b := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{},
			Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply, Prune: true, PruneData: pruneData}}
		c := &cluster{members: oneServer, plans: map[string]string{
			"default": planOf("workbook-shared", "default", "upgrade", `{"kind":"namespace","name":"gone","action":"delete","purge":"2 secret(s)"}`),
			"apps":    planOf("workbook-ns-apps", "apps", "unchanged", ""),
			"web":     planOf("workbook-ns-web", "web", "unchanged", ""),
		}}

		_, err := (&BindingApplier{}).ApplyTree(t.Context(), b, fetchedTree(), &gitops.Origin{}, c, func(gitops.Event) {}, nil)

		if pruneData {
			if err != nil || len(c.applies) != 1 {
				t.Errorf("with prune_data: %v, applied %q", err, c.applies)
			}

			continue
		}

		if err == nil || !strings.Contains(err.Error(), "namespace gone") || !strings.Contains(err.Error(), "--prune-data") || len(c.applies) != 0 {
			t.Errorf("without prune_data: %v, applied %q", err, c.applies)
		}
	}
}
