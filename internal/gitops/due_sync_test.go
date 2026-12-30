// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/object"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// failedRuns is how many runs failed.
func (f *follower) failedRuns() int {
	n := 0
	for _, e := range f.logger.All() {
		if e.Phase == "FAILED" {
			n++
		}
	}
	return n
}

// polls polls once an hour.
func (f *follower) polls(t *testing.T, hours int) {
	t.Helper()
	for range hours {
		f.later(time.Hour)
		f.poll(t)
	}
}

// noStack makes the head of the branch a commit without a stack.
func (r *releaseRepo) noStack(t *testing.T) {
	t.Helper()
	w, err := r.repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.dir, "README"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Remove("stack.hcl"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Add("README"); err != nil {
		t.Fatal(err)
	}
	h, err := w.Commit("no stack", &git.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	r.head = h.String()
}

// The head of the branch never works, and a run fails before it says its commit. The
// second failure answers the request, and what the binding follows runs again.
func TestDueSync_AHeadThatNeverWorks(t *testing.T) {
	for name, tc := range map[string]struct {
		breaks func(t *testing.T, f *follower)
		pushes bool // a good tag after the request
	}{
		"no signature": {breaks: func(t *testing.T, f *follower) {
			_, key := newKey(t, "release")
			f.b.Verify = &config.VerifyConfig{PublicKeys: []string{key}}
			f.RegisterBinding(f.b)
		}},
		"another subpath": {breaks: func(_ *testing.T, f *follower) {
			repo := *f.b.Forgejo
			repo.Subpath = "stacks/web"
			f.b.Forgejo = &repo
			f.RegisterBinding(f.b)
		}},
		"no stack":                 {breaks: func(t *testing.T, f *follower) { f.repo.noStack(t) }},
		"no stack, then a new tag": {breaks: func(t *testing.T, f *follower) { f.repo.noStack(t) }, pushes: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFollower(t)
			f.push(t, "v1")
			tc.breaks(t, f)
			want := []string{"v1"}
			ask(t, f.Reconciler, &f.b, RunRequest{Sync: "s1"})
			f.settle(t)
			if tc.pushes {
				f.later(time.Second)
				f.push(t, "v2")
				want = append(want, "v2")
			}
			f.polls(t, 24)
			st := f.status(t)
			if st.SyncRequestServed != "s1" || st.SyncRequestPending != "" {
				t.Fatalf("the request is not answered: %+v", st)
			}
			if n := f.failedRuns(); n > 2 {
				t.Fatalf("%d runs failed", n)
			}
			if tc.pushes {
				if st.Phase != PhaseInSync || f.repo.name(st.LastGoodCommit) != "v2" {
					t.Fatalf("the tag does not count: %+v", st)
				}
				want = f.applied() // v2 may run again after the failure
				if want[len(want)-1] != "v2" {
					t.Fatalf("applied %q", want)
				}
			} else if st.LastFailedCommit != f.repo.head || st.LastError == "" {
				t.Fatalf("the status does not say what failed: %+v", st)
			}
			f.wantApplied(t, "a day later", want...)
		})
	}
}

// A branch that does not exist has no commit. A request for it ends after as many failures
// as a commit has, and the status says so. When the branch is there, it runs. A sync without
// a request waits for the branch: the poll says that it is not there.
func TestDueSync_NoSuchBranch(t *testing.T) {
	outage := errors.New("the secret store is sealed")
	for _, asked := range []bool{true, false} {
		for _, broken := range []int{0, 5} {
			t.Run(fmt.Sprintf("a request %t, %d failures of another kind", asked, broken), func(t *testing.T) {
				t.Parallel()
				f := newFollower(t)
				f.push(t, "v1")
				repo := *f.b.Forgejo
				repo.Branch = "next"
				f.b.Forgejo = &repo
				f.RegisterBinding(f.b)
				down := broken > 0
				f.SetPreparer(func(_ context.Context, b config.GitOpsBinding) (*RunSetup, error) {
					if down {
						return nil, outage
					}
					return &RunSetup{Binding: b, Client: f.norca}, nil
				})
				if asked {
					ask(t, f.Reconciler, &f.b, RunRequest{Sync: "s1"})
				} else {
					f.ScheduleTrigger("b", TriggerManual, nil)
				}
				f.settle(t)
				if down {
					f.polls(t, broken-1)
					if st := f.status(t); asked && st.SyncRequestPending != "s1" {
						t.Fatalf("an outage ended the request: %+v", st)
					}
					down = false
				}
				f.polls(t, 24)
				st := f.status(t)
				if asked {
					if n := f.failedRuns() - broken; n != f.b.MaxFailures() {
						t.Fatalf("%d runs found no branch, want %d: %+v", n, f.b.MaxFailures(), st)
					}
					if st.SyncRequestServed != "s1" || st.SyncRequestPending != "" {
						t.Fatalf("the request is not answered: %+v", st)
					}
					if !strings.Contains(st.LastError, "branch next") || !strings.Contains(st.LastError, "sync ended after 3 failures") {
						t.Fatalf("the status says %q", st.LastError)
					}
				} else if n := f.failedRuns(); n != 1 || !strings.Contains(st.LastPollError, "branch next") {
					t.Fatalf("%d runs failed, the poll says %q", n, st.LastPollError)
				} else {
					for range f.b.MaxFailures() {
						f.sync(t)
					}
					if st = f.status(t); strings.Contains(st.LastError, "sync ended") {
						t.Fatalf("a run is still due, but the status says %q", st.LastError)
					}
				}

				f.repo.branchAt(t, "next", f.repo.v2)
				f.polls(t, 2)
				f.wantApplied(t, "the branch is there", "v1", "v2")
				if st := f.status(t); st.Phase != PhaseInSync {
					t.Fatalf("status %+v", st)
				}
			})
		}
	}
}

// Without a limit of failures, a request waits for its branch without an end.
func TestDueSync_NoSuchBranchWithoutALimit(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")
	repo, none := *f.b.Forgejo, 0
	repo.Branch = "next"
	f.b.Forgejo, f.b.Policy.MaxFailures = &repo, &none
	f.RegisterBinding(f.b)
	ask(t, f.Reconciler, &f.b, RunRequest{Sync: "s1"})
	f.settle(t)
	f.polls(t, 6)
	if st := f.status(t); st.SyncRequestPending != "s1" {
		t.Fatalf("status %+v", st)
	}
	f.repo.branchAt(t, "next", f.repo.v2)
	f.polls(t, 1)
	f.wantApplied(t, "the branch is there", "v1", "v2")
	if st := f.status(t); st.SyncRequestServed != "s1" {
		t.Fatalf("status %+v", st)
	}
}

// The Git host says its head, and then it or the servers do not answer the run: that is an
// outage too, and no failure of the commit.
func TestDueSync_AnOutageAfterTheHead(t *testing.T) {
	servers := func(f *follower, status int) {
		f.norca.mu.Lock()
		defer f.norca.mu.Unlock()
		f.norca.regionsStatus = status
	}
	for name, begin := range map[string]func(t *testing.T, f *follower) (end func()){
		"the servers": func(_ *testing.T, f *follower) func() {
			servers(f, http.StatusBadGateway)
			return func() { servers(f, 0) }
		},
		"the Git host": func(t *testing.T, f *follower) func() {
			hangsUp := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
			t.Cleanup(hangsUp.Close)
			var down atomic.Bool
			down.Store(true)
			f.head = func(context.Context, *FetchOptions) (string, error) { return f.repo.head, nil }
			f.SetPreparer(func(_ context.Context, b config.GitOpsBinding) (*RunSetup, error) {
				if down.Load() {
					repo := *b.Forgejo
					repo.URL = hangsUp.URL + "/o/r.git"
					b.Forgejo = &repo
				}
				return &RunSetup{Binding: b, Client: f.norca}, nil
			})
			return func() { down.Store(false) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFollower(t)
			f.b.Region = "eu"
			f.RegisterBinding(f.b)
			f.push(t, "v1")
			end := begin(t, f)
			ask(t, f.Reconciler, &f.b, RunRequest{Sync: "s1"})
			f.settle(t)
			f.polls(t, 5)
			if st := f.status(t); st.SyncRequestPending != "s1" || !st.FailedEarly || st.Phase == PhaseDegraded {
				t.Fatalf("status %+v", st)
			}
			end()
			f.polls(t, 1)
			f.wantApplied(t, "after the outage", "v1", "the head of the branch")
		})
	}
}

// A sync request does not run a binding that a rollback paused, also when the head is a new
// commit by now.
func TestDueSync_AfterARollback(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")
	if _, err := f.store.Change(t.Context(), &f.b, func(st *BindingStatus) {
		st.SyncRequestPending, st.SyncRequestedAt = "s1", f.now().Add(-time.Hour)
		st.RolledBack(f.repo.v1, f.repo.v2)
	}); err != nil {
		t.Fatal(err)
	}
	f.poll(t)
	if st := f.status(t); st.SyncRequestPending != "s1" {
		t.Fatalf("the poll ended the request: %+v", st)
	}
	ask(t, f.Reconciler, &f.b, RunRequest{Sync: "s1"})
	f.settle(t)
	f.wantApplied(t, "the rollback holds", "v1")
}
