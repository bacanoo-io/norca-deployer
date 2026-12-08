// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

// A release the plan would remove is kept when the run does not prune:
// it changes nothing, so it neither touches the watcher's own job nor
// changes a kind outside auto_apply (doc/errors.md 4.6). With prune it
// does both.
func TestKeptReleaseHoldsNothing(t *testing.T) {
	self := &SelfJob{Namespace: "apps", Job: "api"}
	plan := &gitops.StackPlan{Releases: []gitops.ReleasePlan{
		{Release: gitops.ReleaseRef{Namespace: "apps", Name: "old"}, Action: actionRemove,
			Changes: []gitops.ResourceChange{{Kind: "job", Name: "worker", Action: "delete"}}},
		{Release: gitops.ReleaseRef{Namespace: "apps", Name: "web"}, Action: "upgrade",
			Changes: []gitops.ResourceChange{{Kind: "variable", Name: "web", Action: "update"}}},
	}}
	auto := map[string]bool{KindVariable: true}

	kept := &Planned{Stack: &Stack{Name: "apps", Namespace: "apps"}, Plan: plan}
	if touchesSelf(kept, self) {
		t.Error("a kept release touches the watcher's job")
	}
	if kind := outside(kept, auto); kind != "" {
		t.Errorf("a kept release changes the kind %s", kind)
	}

	pruned := &Planned{Stack: kept.Stack, Plan: plan, Prune: true}
	if !touchesSelf(pruned, self) {
		t.Error("a removed release of the watcher's namespace does not touch it")
	}
	if kind := outside(pruned, auto); kind != KindJob {
		t.Errorf("a removed release changes %q, want job", kind)
	}
}
