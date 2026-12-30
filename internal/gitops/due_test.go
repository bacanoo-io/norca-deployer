// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// away takes the Git host away, or brings it back.
func (r *releaseRepo) away(t *testing.T, gone bool) {
	t.Helper()
	from, to := filepath.Join(r.dir, ".git"), filepath.Join(r.dir, ".gone")
	if !gone {
		from, to = to, from
	}
	// Another program may still have a file of it open for a moment.
	eventually(t, "the move of the repository", func() bool { return os.Rename(from, to) == nil })
}

// reject records that a person rejected the deployment of a commit.
func (f *follower) reject(t *testing.T, commit string) {
	t.Helper()
	if _, err := f.store.Change(t.Context(), &f.b, func(st *BindingStatus) { rejects(st, commit, reasonRejected) }); err != nil {
		t.Fatal(err)
	}
}

// refusedApply is an answer of the servers that no retry changes.
var refusedApply = fakeAnswer{status: http.StatusBadRequest, body: "the stack is refused"}

// A run that ends before it knows its commit did not run what a person asked for.
// It is tried again after the present waits, and it does not make the binding
// Degraded.
func TestDue_RunThatEndsEarly(t *testing.T) {
	const head = "the head of the branch"
	resume := func(t *testing.T, f *follower) {
		t.Helper()
		if _, err := f.SetPaused(t.Context(), "b", false, ""); err != nil {
			t.Fatal(err)
		}
		f.poll(t)
	}
	sync := func(t *testing.T, f *follower) { t.Helper(); f.sync(t) }
	outages := map[string]func(t *testing.T, f *follower) (end func()){
		"the Git host is away": func(t *testing.T, f *follower) func() {
			f.repo.away(t, true)
			return func() { f.repo.away(t, false) }
		},
		"the secrets are not read": func(_ *testing.T, f *follower) func() {
			var down atomic.Bool
			down.Store(true)
			f.SetPreparer(func(_ context.Context, b config.GitOpsBinding) (*RunSetup, error) {
				if down.Load() {
					return nil, errors.New("the secret store is sealed")
				}
				return &RunSetup{Binding: b, Client: f.norca}, nil
			})
			return func() { down.Store(false) }
		},
	}
	for outage, begin := range outages {
		for _, tc := range []struct {
			name   string
			before func(t *testing.T, f *follower)
			ask    func(t *testing.T, f *follower)
			want   []string
		}{
			{"sync of a new commit", func(t *testing.T, f *follower) { f.push(t, "v1") }, sync, []string{"v1", head}},
			{"sync of the good commit", sync, sync, []string{head, head}},
			{"sync of a commit that failed", func(t *testing.T, f *follower) {
				f.norca.applies = []fakeAnswer{refusedApply, {}}
				f.sync(t)
			}, sync, []string{head, head}},
			{"resume of a commit that failed", func(t *testing.T, f *follower) {
				f.push(t, "v1")
				f.norca.applies = []fakeAnswer{refusedApply, {}}
				f.push(t, "v2")
			}, resume, []string{"v1", "v2", "v2"}},
		} {
			t.Run(outage+"/"+tc.name, func(t *testing.T) {
				f := newFollower(t)
				two := 2
				f.b.Policy.MaxFailures = &two
				f.RegisterBinding(f.b)
				tc.before(t, f)
				before := len(f.applied())

				end := begin(t, f)
				tc.ask(t, f)
				for range 3 {
					f.later(time.Hour)
					f.poll(t)
				}
				if got := f.applied(); len(got) != before {
					t.Fatalf("applied %q during the outage", got)
				}
				if st := f.status(t); st.Phase == PhaseDegraded {
					t.Fatalf("an outage is no failure of the stack: %+v", st)
				}

				end()
				f.later(time.Hour)
				f.poll(t)
				f.wantApplied(t, "after the outage", tc.want...)
				f.later(time.Hour)
				f.poll(t)
				f.wantApplied(t, "the next poll", tc.want...)
				if st := f.status(t); st.Phase != PhaseInSync {
					t.Fatalf("after the outage: %+v", st)
				}
			})
		}
	}
}

// A sync that failed early is tried again at the time of a retry, not at each poll.
func TestDue_WaitsForItsRetry(t *testing.T) {
	f := newFollower(t)
	f.sync(t)
	f.repo.away(t, true)
	f.sync(t)
	f.repo.away(t, false)
	st := f.status(t)
	if st.Phase != PhaseFailed || !st.Retryable || !st.NextRetry.After(f.now()) {
		t.Fatalf("status %+v", st)
	}
	f.poll(t)
	f.wantApplied(t, "before the retry", "the head of the branch")
	f.at(st.NextRetry)
	f.poll(t)
	f.wantApplied(t, "the retry", "the head of the branch", "the head of the branch")
}

// The request of a person stays pending until a run knew its commit.
func TestDue_RequestOutlivesAnEarlyEnd(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")
	f.repo.away(t, true)
	ask(t, f.Reconciler, &f.b, RunRequest{Sync: "s1"})
	f.settle(t)
	if st := f.status(t); st.SyncRequestPending != "s1" || st.SyncRequestServed != "" {
		t.Fatalf("status %+v", st)
	}
	f.repo.away(t, false)
	f.later(time.Hour)
	f.poll(t)
	f.wantApplied(t, "after the outage", "v1", "the head of the branch")
	if st := f.status(t); st.SyncRequestPending != "" || st.SyncRequestServed != "s1" {
		t.Fatalf("status %+v", st)
	}
}

// A sync whose run ends because the status is not read runs when it is read again:
// the head is the good commit, which no poll runs by itself.
func TestDue_TheStatusIsNotRead(t *testing.T) {
	for _, restart := range []bool{false, true} {
		f := newFollower(t)
		f.sync(t)
		f.store.failLoad.Store(true)
		f.sync(t)
		f.store.failLoad.Store(false)
		if restart {
			f.Close()
			f.start(t)
		}
		f.poll(t)
		f.poll(t)
		f.wantApplied(t, "after the store is back", "the head of the branch", "the head of the branch")
	}
}

// A sync that the end of the process stops is run by the next one: in the debounce
// time, before the status knows of it, and during its run.
func TestDue_StoppedRun(t *testing.T) {
	const head = "the head of the branch"
	for _, when := range []string{"debounce", "prepare", "apply"} {
		t.Run(when, func(t *testing.T) {
			f := newFollower(t)
			f.sync(t)
			reached := make(chan struct{})
			want := []string{head, head}
			switch when {
			case "debounce":
				f.debounce = time.Hour
				close(reached)
			case "prepare":
				f.SetPreparer(func(ctx context.Context, _ config.GitOpsBinding) (*RunSetup, error) {
					close(reached)
					<-ctx.Done()
					return nil, ctx.Err()
				})
			case "apply":
				want = append(want, head)
				f.norca.logs = func(ctx context.Context, _ int) *fakeAnswer {
					close(reached)
					<-ctx.Done()
					return &fakeAnswer{err: ctx.Err()}
				}
			}
			f.ScheduleTrigger("b", TriggerManual, nil)
			<-reached
			f.Close()
			f.norca.logs = nil
			f.start(t)
			f.poll(t)
			f.wantApplied(t, "the next process", want...)
			f.poll(t)
			f.wantApplied(t, "the next poll", want...)
		})
	}
}

// A push whose head was not read does not run a version that a person rejected.
// Nothing tells which version that is.
func TestDue_PushWithoutTheHead(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")
	f.push(t, "v2")
	f.reject(t, f.repo.v2)
	real := f.head
	f.head = func(context.Context, *FetchOptions) (string, error) {
		return "", errors.New("the Git host does not answer")
	}
	f.push(t, "v2")
	f.wantApplied(t, "without the head", "v1", "v2")
	if st := f.status(t); !strings.Contains(st.LastError, "does not answer") {
		t.Fatalf("status %+v", st)
	}
	f.head = real
	f.later(time.Hour)
	f.poll(t)
	f.wantApplied(t, "with the head", "v1", "v2")
}

// When a change window opens and the head is not read, nothing runs: the version may
// be a rejected one. The wait stays, and the poll or a timer tries again.
func TestDue_WindowWithoutTheHead(t *testing.T) {
	closed := time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name           string
		rejected, poll bool
	}{{"a poll", false, true}, {"the timer", false, false}, {"a poll, rejected", true, true}, {"the timer, rejected", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFollower(t)
			f.push(t, "v1")
			f.b.Policy.Window = "Mon-Fri 07:00-19:00 UTC"
			f.RegisterBinding(f.b)
			f.at(closed)
			f.push(t, "v2")
			if tc.rejected {
				f.reject(t, f.repo.v2)
			}
			real := f.head
			f.head = func(context.Context, *FetchOptions) (string, error) {
				return "", errors.New("the Git host does not answer")
			}
			f.open(t, closed.Add(5*time.Hour))
			f.wantApplied(t, "without the head", "v1")
			if f.waited != time.Minute {
				t.Fatalf("the timer waits %s", f.waited)
			}
			if st := f.status(t); st.WindowWait.IsZero() || !strings.Contains(st.LastPollError, "does not answer") || st.LastError != "" {
				t.Fatalf("status %+v", st)
			}

			f.head = real
			if tc.poll {
				f.poll(t)
			} else {
				f.open(t, f.now().Add(time.Minute))
			}
			if tc.rejected {
				f.wantApplied(t, "with the head", "v1")
			} else {
				f.wantApplied(t, "with the head", "v1", "v2")
			}
		})
	}
}

// When the status is not read at the opening, the timer tries again too.
func TestDue_WindowWithoutTheStatus(t *testing.T) {
	closed := time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC)
	f := newFollower(t)
	f.b.Policy.Window = "Mon-Fri 07:00-19:00 UTC"
	f.RegisterBinding(f.b)
	f.at(closed)
	f.push(t, "v2")
	f.store.failLoad.Store(true)
	f.open(t, closed.Add(5*time.Hour))
	f.wantApplied(t, "without the status")
	if f.waited != time.Minute {
		t.Fatalf("the timer waits %s", f.waited)
	}
	f.store.failLoad.Store(false)
	f.open(t, f.now().Add(time.Minute))
	f.wantApplied(t, "with the status", "v2")
}
