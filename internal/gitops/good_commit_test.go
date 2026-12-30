// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"fmt"
	"testing"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// v1 is good, and v2 waits for its approval or was rejected. What the servers have of v2
// besides the release that waits is not known, so v1 runs once when the binding goes back
// to it.
func TestGoodCommit_AfterAnotherVersion(t *testing.T) {
	for state, decision := range map[string]*fakeAnswer{"it waits": nil, "rejected": &rejected} {
		for _, value := range []int{0, 2} {
			for _, mode := range []string{"", "the window is closed", "it only plans"} {
				t.Run(fmt.Sprint(state, ", value ", value, " ", mode), func(t *testing.T) {
					t.Parallel()
					f := newFollower(t)
					f.b.Policy.Window = "Mon-Fri 07:00-19:00 UTC"
					f.RegisterBinding(f.b)
					f.norca.setRelease("cache", deployed)
					f.push(t, "v1")
					f.norca.setRelease("cache", awaiting)
					if value > 0 {
						f.b.Values = map[string]any{"count": value}
						f.RegisterBinding(f.b)
					}
					f.push(t, "v2")
					if decision != nil {
						f.norca.setRelease("cache", *decision)
						f.CheckApproval(t.Context(), "b")
					}
					f.polls(t, 2)
					f.wantApplied(t, "at v2", "v1", "v2")

					switch mode {
					case "the window is closed":
						f.at(time.Date(2026, 12, 2, 20, 0, 0, 0, time.UTC))
					case "it only plans":
						policy := *f.b.Policy
						policy.Mode = config.GitOpsModePlanOnly
						f.b.Policy = &policy
						f.RegisterBinding(f.b)
					}
					f.backTo(t, "v1")
					planned := f.norca.count("PUT /v1/rigger/stack/plan")
					f.poll(t)
					f.poll(t)
					f.poll(t)
					if mode != "" {
						f.wantApplied(t, "it may not apply", "v1", "v2")
						if n := f.norca.count("PUT /v1/rigger/stack/plan") - planned; n != 1 {
							t.Fatalf("%d plans in 3 polls, want 1", n)
						}
					}
					want := []string{"v1", "v2", "v1"}
					switch mode {
					case "the window is closed":
						f.at(time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC))
						f.poll(t)
						f.poll(t)
					case "it only plans":
						want = want[:2]
					}
					f.wantApplied(t, "back at v1", want...)
				})
			}
		}
	}
}

// v2 was approved: it is the good commit, with what it deployed. So was a version that the
// binding never left.
func TestGoodCommit_RunsOnce(t *testing.T) {
	f := newFollower(t)
	f.norca.setRelease("cache", awaiting)
	f.push(t, "v2")
	f.norca.setRelease("cache", deployed)
	f.polls(t, 3)
	f.wantApplied(t, "approved", "v2")
	st := f.status(t)
	if st.LastGoodCommit != f.repo.v2 || st.GoodSpec != deployPrint(&f.b) {
		t.Fatalf("status %+v", st)
	}

	// Nothing came after it, so a poll does not look at the values.
	values := f.b.Values
	f.b.Values = map[string]any{"count": 1}
	f.RegisterBinding(f.b)
	f.polls(t, 1)
	f.wantApplied(t, "a value that only a poll sees", "v2")
	f.b.Values = values
	f.RegisterBinding(f.b)

	// The servers deployed it again, for example after a heal, and that one is rejected.
	if _, err := f.store.Change(t.Context(), &f.b, func(st *BindingStatus) {
		st.ApprovalSpec = deployPrint(&f.b)
		rejects(st, f.repo.v2, reasonRejected)
	}); err != nil {
		t.Fatal(err)
	}
	f.polls(t, 3)
	f.wantApplied(t, "rejected", "v2")

	// The good commit with a value that a person rejected, and then with another value.
	f.b.Values = map[string]any{"count": 2}
	f.RegisterBinding(f.b)
	f.norca.setRelease("cache", awaiting)
	f.changed(t)
	f.settle(t)
	f.norca.setRelease("cache", rejected)
	f.polls(t, 3)
	f.wantApplied(t, "the value is rejected", "v2", "v2")
	f.norca.setRelease("cache", deployed)
	f.b.Values = map[string]any{"count": 3}
	f.RegisterBinding(f.b)
	f.polls(t, 3)
	f.wantApplied(t, "another value", "v2", "v2", "v2")
}
