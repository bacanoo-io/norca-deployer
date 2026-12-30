// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"net/http"
	"testing"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// changesOfBinding are changes of a binding, and whether each is one of what the
// binding deploys.
var changesOfBinding = map[string]struct {
	change  func(b *config.GitOpsBinding)
	deploys bool
}{
	"nothing":            {func(*config.GitOpsBinding) {}, false},
	"another repository": {func(b *config.GitOpsBinding) { b.Forgejo.URL = "https://git.example/o/other.git" }, true},
	"another host":       {func(b *config.GitOpsBinding) { b.Forgejo.URL = "https://other.example/o/r.git" }, true},
	"another subpath":    {func(b *config.GitOpsBinding) { b.Forgejo.Subpath = "other" }, true},
	"a value":            {func(b *config.GitOpsBinding) { b.Values = map[string]any{"count": 3} }, true},
	"no values":          {func(b *config.GitOpsBinding) { b.Values = nil }, true},
	"a values file":      {func(b *config.GitOpsBinding) { b.ValuesFiles = []string{"more.vars.hcl"} }, true},
	"a registry to sync": {func(b *config.GitOpsBinding) { b.SyncRegistries = []string{"mine"} }, true},
	"another namespace":  {func(b *config.GitOpsBinding) { b.Namespace = "staging" }, true},
	"another region":     {func(b *config.GitOpsBinding) { b.Region = "us" }, true},
	"a published stack":  {func(b *config.GitOpsBinding) { b.Forgejo, b.Source = nil, "o/r" }, true},
	"a workbook":         {func(b *config.GitOpsBinding) { b.Tree = &config.GitOpsTree{} }, true},

	"another way to the repository": {func(b *config.GitOpsBinding) { b.Forgejo.URL = "git@git.example:o/r.git" }, false},
	"another token":                 {func(b *config.GitOpsBinding) { b.Forgejo.AuthSecret = "t2" }, false},
	"a branch, whose commit counts": {func(b *config.GitOpsBinding) { b.Forgejo.Branch = "next" }, false},
	"a poll interval":               {func(b *config.GitOpsBinding) { b.Policy.PollInterval = "5m" }, false},
	"a change window":               {func(b *config.GitOpsBinding) { b.Policy.Window = "Mon-Fri 07:00-19:00 UTC" }, false},
	"another limit of failures":     {func(b *config.GitOpsBinding) { n := 9; b.Policy.MaxFailures = &n }, false},
	"a webhook":                     {func(b *config.GitOpsBinding) { b.Webhook = &config.WebhookConfig{SecretKey: "s2"} }, false},
	"a key to verify with":          {func(b *config.GitOpsBinding) { b.Verify = &config.VerifyConfig{PublicKeys: []string{"k"}} }, false},
	"the same count of JSON":        {func(b *config.GitOpsBinding) { b.Values = map[string]any{"count": 2.0} }, false},
	"the default namespace":         {func(b *config.GitOpsBinding) { b.Namespace = "default" }, false},
	"the secrets are read": {func(b *config.GitOpsBinding) {
		b.WrittenValues, b.Values, b.SecretValues = b.Values, map[string]any{"count": "42"}, []string{"42"}
	}, false},
}

// Only the binding of a run has WrittenValues, also when the plan has an empty map of
// values: both deploy the same.
func TestDeployPrint_NoValues(t *testing.T) {
	want := deployPrint(&config.GitOpsBinding{Name: "b"})
	for name, b := range map[string]*config.GitOpsBinding{
		"an empty map":         {Values: map[string]any{}},
		"an empty map, in run": {Values: map[string]any{}, WrittenValues: map[string]any{}},
		"no map, in a run":     {WrittenValues: map[string]any{}},
	} {
		if got := deployPrint(b); got != want {
			t.Errorf("%s: print %s, want %s", name, got, want)
		}
	}
}

func TestDeployPrint(t *testing.T) {
	binding := func() *config.GitOpsBinding {
		return &config.GitOpsBinding{Name: "b", Values: map[string]any{"count": 2}, Policy: &config.GitOpsPolicy{},
			Forgejo: &config.RepoConfig{URL: "https://git.example/o/r.git", Branch: "main"}}
	}
	was := deployPrint(binding())
	if len(was) != 16 {
		t.Fatalf("print %q", was)
	}
	for name, tc := range changesOfBinding {
		b := binding()
		tc.change(b)
		if got := deployPrint(b); (got != was) != tc.deploys {
			t.Errorf("%s: print %s, was %s", name, got, was)
		}
	}
}

// A rejection, and a failure that is not retried, are of a commit with what the binding
// deployed then. A changed value lets the commit run again, in the daemon and in an
// apply. A change of how the binding runs does not.
func TestSpec_AChangeAfterARejection(t *testing.T) {
	value := func(b *config.GitOpsBinding) { b.Values = map[string]any{"count": 2} }
	policy := func(b *config.GitOpsBinding) {
		p := *b.Policy
		p.PollInterval = "5m"
		b.Policy = &p
	}
	head := func(f *follower) func() (string, error) { return func() (string, error) { return f.repo.v2, nil } }
	rejected := func(t *testing.T, f *follower) {
		f.norca.setRelease("cache", awaiting)
		f.push(t, "v2")
		f.norca.setRelease("cache", releaseAnswer("False", reasonRejected, "no"))
		f.poll(t)
		f.norca.setRelease("cache", releaseAnswer("True", "Deployed", ""))
		if st := f.status(t); st.RejectedCommit != f.repo.v2 || st.RejectedSpec == "" {
			t.Fatalf("status %+v", st)
		}
	}
	failed := func(t *testing.T, f *follower) {
		f.norca.applies = []fakeAnswer{{status: http.StatusBadRequest, body: "refused"}, {}}
		f.push(t, "v2")
	}
	approvedAndFailed := func(t *testing.T, f *follower) {
		f.norca.setRelease("cache", awaiting)
		f.push(t, "v2")
		f.norca.setRelease("cache", releaseAnswer("False", "DeploymentFailed", "no"))
		f.poll(t)
		f.norca.setRelease("cache", releaseAnswer("True", "Deployed", ""))
		if st := f.status(t); st.FailedApprovalCommit != f.repo.v2 {
			t.Fatalf("status %+v", st)
		}
	}
	for _, tc := range []struct {
		name   string
		before func(t *testing.T, f *follower)
		change func(b *config.GitOpsBinding)
		runs   bool
		// the operator runs a failed version after each change of its object
		operator bool
		held     bool // an apply leaves the binding out
	}{
		{"rejected, a value", rejected, value, true, true, false},
		{"rejected, a poll interval", rejected, policy, false, false, true},
		{"failed, a value", failed, value, true, true, false},
		{"failed, a poll interval", failed, policy, false, true, false},
		{"failed after the approval, a value", approvedAndFailed, value, true, true, false},
		{"failed after the approval, a poll interval", approvedAndFailed, policy, false, true, false},
	} {
		for _, by := range []string{"poll", "push", "operator"} {
			t.Run(tc.name+", "+by, func(t *testing.T) {
				t.Parallel()
				f := newFollower(t)
				f.push(t, "v1")
				tc.before(t, f)
				tc.change(&f.b)
				f.RegisterBinding(f.b)
				held, err := f.status(t).LeftOut(&f.b, f.now(), head(f))
				if err != nil || (held != "") != tc.held {
					t.Fatalf("an apply says %q, %v", held, err)
				}

				want := []string{"v1", "v2"}
				runs := tc.runs
				switch by {
				case "poll":
					f.poll(t)
				case "push":
					f.push(t, "v2")
				case "operator":
					f.changed(t)
					f.settle(t)
					runs = tc.operator
				}
				if runs {
					want = append(want, "v2")
				}
				f.wantApplied(t, "after the change", want...)
				f.later(time.Hour)
				f.poll(t)
				f.wantApplied(t, "the next poll", want...)
			})
		}
	}
}

// The status of an earlier version does not say what was rejected: it counts for each.
func TestSpec_AStatusOfAnEarlierVersion(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")
	f.push(t, "v2")
	f.reject(t, f.repo.v2)
	if _, err := f.store.Change(t.Context(), &f.b, func(st *BindingStatus) { st.RejectedSpec = "" }); err != nil {
		t.Fatal(err)
	}
	f.b.Values = map[string]any{"count": 2}
	f.RegisterBinding(f.b)
	f.poll(t)
	f.wantApplied(t, "the poll", "v1", "v2")
}

// A commit that was good before it failed runs again after a change too.
func TestSpec_AChangeOfAGoodCommitThatFailed(t *testing.T) {
	f := newFollower(t)
	f.sync(t)
	f.norca.applies = []fakeAnswer{{status: http.StatusBadRequest, body: "refused"}, {}}
	f.sync(t)
	f.b.Values = map[string]any{"count": 2}
	f.RegisterBinding(f.b)
	f.poll(t)
	const head = "the head of the branch"
	f.wantApplied(t, "the poll", head, head, head)
}

// A run has the secrets in the place of what is written, and the binding of the polls has
// not: both are the same binding.
func TestSpec_ARejectionOfARunWithSecrets(t *testing.T) {
	f := newFollower(t)
	f.b.Values = map[string]any{"password": "!enc:x"}
	f.RegisterBinding(f.b)
	f.SetPreparer(func(_ context.Context, b config.GitOpsBinding) (*RunSetup, error) {
		b.Values = map[string]any{"password": "secret"}
		return &RunSetup{Binding: b, Client: f.norca}, nil
	})
	f.norca.setRelease("cache", awaiting)
	f.push(t, "v2")
	f.norca.setRelease("cache", releaseAnswer("False", reasonRejected, "no"))
	f.poll(t)
	f.poll(t)
	f.wantApplied(t, "the rejected version", "v2")
}

// A poll looked during another run: at its turn it counts as the poll itself does.
func TestSpec_StillNeededAfterAChange(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")
	f.push(t, "v2")
	f.reject(t, f.repo.v2)
	if _, err := f.store.Change(t.Context(), &f.b, func(st *BindingStatus) { st.RejectedSpec, st.LastGoodCommit = deployPrint(&f.b), f.repo.v1 }); err != nil {
		t.Fatal(err)
	}
	event := &WebhookEvent{Event: "poll", Tag: "v2", CommitSHA: f.repo.v2}
	if f.stillNeeded(t.Context(), "b", event) {
		t.Fatal("a rejected version is needed")
	}
	f.b.Values = map[string]any{"count": 2}
	f.RegisterBinding(f.b)
	if !f.stillNeeded(t.Context(), "b", event) {
		t.Fatal("the version with other values is not needed")
	}
}
