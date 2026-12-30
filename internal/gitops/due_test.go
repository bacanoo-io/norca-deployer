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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v6/plumbing"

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

// hold keeps the events that come from now on, until turn runs them.
func (f *follower) hold() {
	f.Reconciler.mu.Lock()
	defer f.Reconciler.mu.Unlock()
	f.debounce = time.Hour
}

// turn ends the debounce time of the events that hold keeps, and waits for their runs.
func (f *follower) turn(t *testing.T) {
	t.Helper()
	f.Reconciler.mu.Lock()
	f.debounce = time.Millisecond
	d := f.debouncers["b"]
	d.timer.Stop()
	f.Reconciler.mu.Unlock()
	f.fire("b", d)
	f.settle(t)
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
				t.Parallel()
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

// A changed Binding runs with whatever runs next, also when a push takes the place of
// its run, and also at a commit that failed and is not retried.
func TestDue_ChangedBinding(t *testing.T) {
	v2 := &WebhookEvent{Event: "push", Ref: "refs/tags/v2", Tag: "v2"}
	for _, tc := range []struct {
		name   string
		events func(t *testing.T, f *follower)
	}{
		{"alone", func(t *testing.T, f *follower) { f.changed(t) }},
		{"then a push of the version", func(t *testing.T, f *follower) { f.changed(t); f.Schedule("b", v2) }},
		{"after a push of the version", func(t *testing.T, f *follower) { f.Schedule("b", v2); f.changed(t) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFollower(t)
			one := 1
			f.b.Policy.MaxFailures = &one
			f.RegisterBinding(f.b)
			f.push(t, "v1")
			f.norca.applies = []fakeAnswer{refusedApply, {}}
			f.push(t, "v2")
			if st := f.status(t); st.Phase != PhaseDegraded {
				t.Fatalf("status %+v", st)
			}

			f.hold()
			tc.events(t, f)
			f.turn(t)
			f.wantApplied(t, "the changed binding", "v1", "v2", "v2")
			f.later(time.Hour)
			f.poll(t)
			f.wantApplied(t, "the next poll", "v1", "v2", "v2")
			if st := f.status(t); st.Phase != PhaseInSync {
				t.Fatalf("status %+v", st)
			}
		})
	}
}

// The Binding names another branch now, and a push to the one before stands in the
// place of its run. The push is left out, and the change runs without a poll.
func TestDue_ChangedBindingAfterAPushThatIsLeftOut(t *testing.T) {
	for _, first := range []string{"the push", "the change"} {
		t.Run(first, func(t *testing.T) {
			f := newFollower(t)
			f.b.Webhook.FilterTags = nil
			f.RegisterBinding(f.b)
			f.sync(t)
			if err := f.repo.repo.Storer.SetReference(plumbing.NewHashReference("refs/heads/next", plumbing.NewHash(f.repo.v2))); err != nil {
				t.Fatal(err)
			}

			f.hold()
			push := &WebhookEvent{Event: "push", Ref: "refs/heads/" + f.repo.branch, Branch: f.repo.branch}
			repo := *f.b.Forgejo
			repo.Branch = "next"
			f.b.Forgejo = &repo
			if first == "the push" {
				f.Schedule("b", push)
				f.RegisterBinding(f.b)
				f.changed(t)
			} else {
				f.RegisterBinding(f.b)
				f.changed(t)
				f.Schedule("b", push)
			}
			f.turn(t)
			f.wantApplied(t, "the changed binding", "the head of the branch", "v2")
			if st := f.status(t); st.asked() {
				t.Fatalf("a run is still due: %+v", st)
			}
		})
	}
}

// A binding that changes while a run is under way needs a run of its own: before the
// run has read the status, after it, and while the servers apply.
func TestDue_BindingChangesDuringARun(t *testing.T) {
	for _, when := range []string{"prepare", "apply"} {
		for _, polled := range []bool{false, true} {
			t.Run(when+map[bool]string{true: ", the event is lost"}[polled], func(t *testing.T) {
				f := newFollower(t)
				f.push(t, "v1")
				var once sync.Once
				debounce := func(d time.Duration) {
					f.Reconciler.mu.Lock()
					defer f.Reconciler.mu.Unlock()
					f.debounce = d
				}
				change := func() {
					once.Do(func() {
						if polled {
							debounce(time.Hour)
						}
						f.b.Values = map[string]any{"count": 2}
						f.RegisterBinding(f.b)
						f.changed(t)
						if polled {
							// The process forgets the event, as one that stops.
							f.mu.Lock()
							defer f.mu.Unlock()
							f.Reconciler.mu.Lock()
							defer f.Reconciler.mu.Unlock()
							d := f.debouncers["b"]
							d.timer.Stop()
							d.pending, d.waiting = nil, false
						}
					})
				}
				if when == "prepare" {
					f.SetPreparer(func(_ context.Context, b config.GitOpsBinding) (*RunSetup, error) {
						change()
						return &RunSetup{Binding: b, Client: f.norca}, nil
					})
				} else {
					f.norca.logs = func(context.Context, int) *fakeAnswer { change(); return nil }
				}
				// The run starts as the ones of the program do, so the run of the change
				// waits for its end.
				f.push(t, "v2")
				debounce(time.Millisecond)
				f.poll(t)
				f.wantApplied(t, "the change", "v1", "v2", "v2")
				if got := f.norca.asked(); !strings.Contains(string(got[len(got)-1].ValuesJSON), `"count":2`) {
					t.Fatalf("the last run has the values %s", got[len(got)-1].ValuesJSON)
				}
				f.poll(t)
				f.wantApplied(t, "the next poll", "v1", "v2", "v2")
			})
		}
	}
}

// A change that the status cannot take starts nothing and is an error: the operator
// brings it again.
func TestDue_ChangedBindingIsNotRecorded(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")
	f.store.failSave.Store(true)
	if err := f.ScheduleFollowed(t.Context(), "b"); !errors.Is(err, errNoStore) {
		t.Fatalf("got %v", err)
	}
	f.settle(t)
	f.wantApplied(t, "without a record", "v1")
}

// A push whose binding changed before its turn runs nothing when the plan of now would
// not take it, and the status says why.
func TestDue_PushThatNoLongerFits(t *testing.T) {
	const head = "the head of the branch"
	branch := func(f *follower) *WebhookEvent {
		return &WebhookEvent{Event: "push", Ref: "refs/heads/" + f.repo.branch, Branch: f.repo.branch}
	}
	tag := func(*follower) *WebhookEvent { return &WebhookEvent{Event: "push", Ref: "refs/tags/v2", Tag: "v2"} }
	other := func(t *testing.T, f *follower) {
		t.Helper()
		repo := *f.b.Forgejo
		repo.URL = f.repo.copy(t)
		f.b.Forgejo = &repo
	}
	for _, tc := range []struct {
		name   string
		before func(b *config.GitOpsBinding)
		push   func(f *follower) *WebhookEvent
		change func(t *testing.T, f *follower)
		says   string
		polled []string // what a poll runs after it
	}{
		{"a tag, another repository", nil, tag, other, "of another repository", nil},
		{"a branch, another repository", func(b *config.GitOpsBinding) { b.Webhook.FilterTags = nil }, branch, other, "names another repository now", []string{head}},
		{"a tag, other filters", nil, tag, func(_ *testing.T, f *follower) { f.b.Webhook.FilterTags = []string{"r*"} }, "no longer let in", nil},
		{"the branch of the plan, other filters", func(b *config.GitOpsBinding) { b.Webhook.FilterTags = nil }, branch,
			func(_ *testing.T, f *follower) { f.b.Webhook.FilterBranches = []string{"release-*"} }, "no longer lets in its tag or branch", []string{head}},
		{"another kind of event", nil, tag, func(_ *testing.T, f *follower) { f.b.Webhook.Events = []string{"release"} }, "no longer lets in its tag or branch", []string{"v2"}},
		{"no webhook", func(b *config.GitOpsBinding) { b.Webhook.FilterTags = nil }, branch, func(_ *testing.T, f *follower) { f.b.Webhook = nil }, "no longer lets in its tag or branch", []string{head}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFollower(t)
			if tc.before != nil {
				tc.before(&f.b)
				f.RegisterBinding(f.b)
			}
			f.hold()
			f.Schedule("b", tc.push(f))
			hook := *f.b.Webhook
			f.b.Webhook = &hook
			tc.change(t, f)
			f.RegisterBinding(f.b)
			f.turn(t)
			f.wantApplied(t, "the push")
			if st := f.status(t); !strings.Contains(st.LastPollError, tc.says) {
				t.Fatalf("the status says %q, want %q", st.LastPollError, tc.says)
			}

			f.poll(t)
			f.wantApplied(t, "the poll", tc.polled...)
			if st := f.status(t); (st.LastPollError == "") != (tc.polled != nil) {
				t.Fatalf("the status says %q", st.LastPollError)
			}
		})
	}
}

// One push runs several bindings, and each of them has its own repository.
func TestDue_OnePushOfTwoBindings(t *testing.T) {
	f := newFollower(t)
	b := f.b
	repo := *b.Forgejo
	repo.URL = f.repo.copy(t)
	b.Name, b.Forgejo = "c", &repo
	f.RegisterBinding(b)
	f.debounce = 50 * time.Millisecond
	event := &WebhookEvent{Event: "push", Ref: "refs/tags/v2", Tag: "v2"}
	f.Schedule("b", event)
	f.Schedule("c", event)
	eventually(t, "the runs", func() bool { return !f.active("b") && !f.active("c") })
	f.wantApplied(t, "the push", "v2", "v2")
}

// A run that ends well takes the error of the poll away: a binding may have no polls.
func TestDue_ARunEndsThePollError(t *testing.T) {
	f := newFollower(t)
	if _, err := f.store.Change(t.Context(), &f.b, func(st *BindingStatus) { st.LastPollError = "a push was left out: why" }); err != nil {
		t.Fatal(err)
	}
	f.push(t, "v1")
	if st := f.status(t); st.LastPollError != "" {
		t.Fatalf("status %+v", st)
	}
}

// The repository changes between the look at the push and its run.
func TestDue_PushThatNoLongerFitsAtItsRun(t *testing.T) {
	f := newFollower(t)
	b := f.b
	repo := *b.Forgejo
	repo.URL = f.repo.copy(t)
	b.Forgejo = &repo
	f.store.loaded = func() {
		f.Reconciler.mu.Lock()
		running := f.debouncers["b"].running
		f.Reconciler.mu.Unlock()
		if running {
			f.RegisterBinding(b)
		}
	}
	f.push(t, "v2")
	f.wantApplied(t, "the push")
	if st := f.status(t); !strings.Contains(st.LastPollError, "of another repository") {
		t.Fatalf("status %+v", st)
	}
}

// Only a run that does what a sync request asks for ends it. The request here is of an
// earlier process, so no event of it waits in this one.
func TestDue_RequestOfAnEarlierProcess(t *testing.T) {
	const head = "the head of the branch"
	closed := time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC)
	tag := &WebhookEvent{Event: "push", Ref: "refs/tags/v2", Tag: "v2"}
	noTags := func(b *config.GitOpsBinding) { b.Webhook.FilterTags = nil }
	for _, tc := range []struct {
		name   string
		change func(b *config.GitOpsBinding)
		event  func(t *testing.T, f *follower)
		want   []string
	}{
		{"a push of a tag", nil, func(_ *testing.T, f *follower) { f.Schedule("b", tag) }, []string{head, "v2"}},
		{"a poll", nil, func(t *testing.T, f *follower) { f.poll(t) }, []string{head}},
		{"an earlier look of a poll", noTags, func(t *testing.T, f *follower) {
			f.ScheduleTrigger("b", triggerPoll, &WebhookEvent{Event: "poll", Branch: f.repo.branch, CommitSHA: f.repo.v1})
		}, []string{head}},
		{"a changed binding", nil, func(t *testing.T, f *follower) { f.changed(t) }, []string{head}},
		{"a push outside the change window", func(b *config.GitOpsBinding) { noTags(b); b.Policy.Window = "Mon-Fri 07:00-19:00 UTC" },
			func(_ *testing.T, f *follower) {
				f.at(closed)
				f.Schedule("b", &WebhookEvent{Event: "push", Ref: "refs/heads/" + f.repo.branch, Branch: f.repo.branch})
			}, []string{head}},
		{"a push of the branch", noTags, func(_ *testing.T, f *follower) {
			f.Schedule("b", &WebhookEvent{Event: "push", Ref: "refs/heads/" + f.repo.branch, Branch: f.repo.branch})
		}, []string{head}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFollower(t)
			f.push(t, "v1")
			f.debounce = time.Hour
			ask(t, f.Reconciler, &f.b, RunRequest{Sync: "s1"})
			f.kill()
			if tc.change != nil {
				tc.change(&f.b)
			}
			f.start(t)
			f.SetPreparer(func(_ context.Context, b config.GitOpsBinding) (*RunSetup, error) {
				f.later(time.Second) // a run starts later than its event came
				return &RunSetup{Binding: b, Client: f.norca}, nil
			})
			tc.event(t, f)
			f.settle(t)
			f.wantApplied(t, "the runs", append([]string{"v1"}, tc.want...)...)
			if st := f.status(t); st.SyncRequestPending != "" || st.SyncRequestServed != "s1" {
				t.Fatalf("the request is not served: %+v", st)
			}
			f.poll(t)
			f.wantApplied(t, "the next poll", append([]string{"v1"}, tc.want...)...)
		})
	}
}

// A push or a changed binding at a rejected version does not run, so it serves no request:
// the sync that a person asked for runs in its place.
func TestDue_ARequestBesideARejectedVersion(t *testing.T) {
	const head = "the head of the branch"
	for name, event := range map[string]func(f *follower){
		"a push": func(f *follower) {
			f.Schedule("b", &WebhookEvent{Event: "push", Ref: "refs/heads/" + f.repo.branch, Branch: f.repo.branch})
		},
		"a changed binding": func(f *follower) { f.changed(t) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFollower(t)
			f.b.Webhook = &config.WebhookConfig{SecretKey: "s"}
			f.RegisterBinding(f.b)
			f.reject(t, f.repo.head)
			f.debounce = time.Hour
			ask(t, f.Reconciler, &f.b, RunRequest{Sync: "s1"})
			f.kill()
			f.start(t)
			event(f)
			f.settle(t)
			f.wantApplied(t, "the run", head)
			if st := f.status(t); st.SyncRequestServed != "s1" || st.RejectedCommit != "" {
				t.Fatalf("status %+v", st)
			}
		})
	}
}

// Events that arrive while the push of a tag starts, which a pending request has to
// go before: a newer push takes the place of the older one, and so does a sync.
func TestDue_NewerEventsBesideARequest(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event func(f *follower)
		want  []string
	}{
		{"a push", func(f *follower) { f.Schedule("b", &WebhookEvent{Event: "push", Ref: "refs/tags/v2", Tag: "v2"}) }, []string{"the head of the branch", "v2"}},
		{"a sync", func(f *follower) { f.ScheduleTrigger("b", TriggerManual, nil) }, []string{"the head of the branch"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFollower(t)
			f.debounce = time.Hour
			ask(t, f.Reconciler, &f.b, RunRequest{Sync: "s1"})
			f.kill()
			f.start(t)
			var once sync.Once
			f.SetPreparer(func(_ context.Context, b config.GitOpsBinding) (*RunSetup, error) {
				once.Do(func() { tc.event(f) })
				return &RunSetup{Binding: b, Client: f.norca}, nil
			})
			f.Schedule("b", &WebhookEvent{Event: "push", Ref: "refs/tags/v1", Tag: "v1"})
			f.settle(t)
			f.wantApplied(t, "the runs", tc.want...)
		})
	}
}

// A sync that waits for its retry holds no push up. The push does not end the request,
// and the poll runs the sync at its time.
func TestDue_APushBeforeTheRetryOfARequest(t *testing.T) {
	const head = "the head of the branch"
	f := newFollower(t)
	f.norca.applies = []fakeAnswer{{status: http.StatusServiceUnavailable, body: "no leader"}, {}}
	ask(t, f.Reconciler, &f.b, RunRequest{Sync: "s1"})
	f.settle(t)
	f.later(time.Second)
	f.push(t, "v2")
	f.wantApplied(t, "the push", head, "v2")
	if st := f.status(t); st.SyncRequestPending != "s1" {
		t.Fatalf("status %+v", st)
	}
	f.later(time.Hour)
	f.poll(t)
	f.wantApplied(t, "the poll", head, "v2", head)
	if st := f.status(t); st.SyncRequestPending != "" || st.SyncRequestServed != "s1" {
		t.Fatalf("status %+v", st)
	}
	f.poll(t)
	f.wantApplied(t, "the next poll", head, "v2", head, "v2")
}

// The rejected version of a push is not submitted again after a sync that ran late: the
// sync ran the branch, and the binding still follows the push.
func TestDue_ALateRequestAndARejectedPush(t *testing.T) {
	const head = "the head of the branch"
	f := newFollower(t)
	f.repo.away(t, true)
	ask(t, f.Reconciler, &f.b, RunRequest{Sync: "s1"})
	f.settle(t)
	f.later(time.Second)
	f.push(t, "v2")
	f.reject(t, f.repo.v2)
	f.repo.away(t, false)
	for range 3 {
		f.later(time.Hour)
		f.poll(t)
	}
	f.wantApplied(t, "the polls", head)
	if st := f.status(t); st.RejectedCommit != f.repo.v2 || st.RejectedReason != reasonRejected || st.SyncRequestPending != "" {
		t.Fatalf("status %+v", st)
	}

	// A sync that a person asks for now ends it.
	f.later(time.Second)
	f.sync(t)
	f.poll(t)
	f.wantApplied(t, "a sync", head, head)
	if st := f.status(t); st.RejectedCommit != "" || st.FollowedRef != "" {
		t.Fatalf("status %+v", st)
	}
}

// A sync request that runs late does what it asked for, and the binding goes on with
// what was chosen last: a push after the request, or the sync itself.
func TestDue_ARequestRunsLate(t *testing.T) {
	const head = "the head of the branch"
	push := func(t *testing.T, f *follower) { t.Helper(); f.push(t, "v2") }
	restart := func(t *testing.T, f *follower) { t.Helper(); f.kill(); f.start(t) }
	for _, tc := range []struct {
		name  string
		after []func(t *testing.T, f *follower) // what happens after the request
		want  []string
	}{
		{"nothing else", nil, []string{"v1", head}},
		{"a push, a changed binding with the Git host", []func(*testing.T, *follower){push, func(t *testing.T, f *follower) {
			t.Helper()
			f.repo.away(t, false)
			f.later(time.Hour)
			f.changed(t)
			f.settle(t)
			f.wantApplied(t, "the changed binding", "v1", head)
			f.repo.away(t, true)
		}}, []string{"v1", head, "v2"}},
		{"a push", []func(*testing.T, *follower){push}, []string{"v1", head, "v2"}},
		{"a push, a new process", []func(*testing.T, *follower){push, restart}, []string{"v1", head, "v2"}},
		{"a push, a sync of the daemon", []func(*testing.T, *follower){push, func(t *testing.T, f *follower) { t.Helper(); f.later(time.Second); f.sync(t) }}, []string{"v1", head}},
		{"another request, a push", []func(*testing.T, *follower){func(t *testing.T, f *follower) {
			t.Helper()
			ask(t, f.Reconciler, &f.b, RunRequest{Sync: "s2"})
			f.settle(t)
			f.later(time.Second)
		}, push}, []string{"v1", head, "v2"}},
		{"a push, another request", []func(*testing.T, *follower){push, func(t *testing.T, f *follower) {
			t.Helper()
			f.later(time.Second)
			ask(t, f.Reconciler, &f.b, RunRequest{Sync: "s2"})
			f.settle(t)
		}}, []string{"v1", head}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFollower(t)
			f.push(t, "v1")
			f.later(time.Second)
			f.repo.away(t, true)
			ask(t, f.Reconciler, &f.b, RunRequest{Sync: "s1"})
			f.settle(t)
			f.later(time.Second)
			for _, after := range tc.after {
				after(t, f)
			}
			f.repo.away(t, false)
			for range 3 {
				f.later(time.Hour)
				f.poll(t)
			}
			f.wantApplied(t, "with the Git host", tc.want...)
			if st := f.status(t); st.SyncRequestPending != "" || !st.SyncRequestedAt.IsZero() {
				t.Fatalf("status %+v", st)
			}
		})
	}
}

// A choice that is written late does not replace one that was made after it.
func TestDue_LateWriteOfAChoice(t *testing.T) {
	const head = "the head of the branch"
	newer := func(f *follower, c choice) {
		if _, err := f.store.MemoryStore.Change(t.Context(), &f.b, func(st *BindingStatus) { st.follow(c, c.at) }); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		event func(f *follower) // the late one
		other func(f *follower) // of another process, later
		want  string
		ref   string
	}{
		{"a push after a push", func(f *follower) { f.Schedule("b", &WebhookEvent{Event: "push", Ref: "refs/tags/v1", Tag: "v1"}) },
			func(f *follower) { newer(f, chosenAt(&f.b, "refs/tags/v2", f.now())) }, "v2", "refs/tags/v2"},
		{"a push after a sync", func(f *follower) { f.Schedule("b", &WebhookEvent{Event: "push", Ref: "refs/tags/v1", Tag: "v1"}) },
			func(f *follower) { newer(f, chosenAt(&f.b, "", f.now())) }, head, ""},
		{"a sync after a push", func(f *follower) { f.ScheduleTrigger("b", TriggerManual, nil) },
			func(f *follower) { newer(f, chosenAt(&f.b, "refs/tags/v2", f.now())) }, "v2", "refs/tags/v2"},
		{"a push of the same time", func(f *follower) { f.Schedule("b", &WebhookEvent{Event: "push", Ref: "refs/tags/v1", Tag: "v1"}) },
			func(f *follower) { f.later(-time.Minute); newer(f, chosenAt(&f.b, "refs/tags/v2", f.now())) }, "v1", "refs/tags/v1"},
		{"the clock was set back", func(f *follower) { f.Schedule("b", &WebhookEvent{Event: "push", Ref: "refs/tags/v1", Tag: "v1"}) },
			func(f *follower) { newer(f, chosenAt(&f.b, "refs/tags/v2", f.now().Add(time.Hour))) }, "v1", "refs/tags/v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFollower(t)
			f.store.failLoad.Store(true)
			f.debounce = 50 * time.Millisecond
			tc.event(f)
			f.settle(t)
			f.wantApplied(t, "without the status")
			f.later(time.Minute)
			tc.other(f)
			f.store.failLoad.Store(false)
			f.poll(t)
			f.poll(t)
			if got := f.applied(); len(got) == 0 || got[len(got)-1] != tc.want {
				t.Fatalf("applied %q, want %s", got, tc.want)
			}
			if st := f.status(t); st.FollowedRef != tc.ref {
				t.Fatalf("follows %q, want %q", st.FollowedRef, tc.ref)
			}
		})
	}
}

// Another process records the push of v2 while an older event waits here for its
// turn: v2 stays what the binding follows.
func TestDue_AnOlderEventRunsLate(t *testing.T) {
	const head = "the head of the branch"
	for _, tc := range []struct {
		name  string
		event func(f *follower)
		want  []string
	}{
		// A person asked for the branch, so it runs once.
		{"a sync", func(f *follower) { f.ScheduleTrigger("b", TriggerManual, nil) }, []string{head, "v2"}},
		{"a push before the filters", func(f *follower) {
			hook := *f.b.Webhook
			f.b.Webhook = &hook
			f.b.Webhook.FilterTags = nil
			f.RegisterBinding(f.b)
			f.Schedule("b", &WebhookEvent{Event: "push", Ref: "refs/heads/" + f.repo.branch, Branch: f.repo.branch})
			hook.FilterTags = []string{"v*"}
			f.RegisterBinding(f.b)
		}, []string{"v2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFollower(t)
			f.hold()
			tc.event(f)
			f.later(time.Minute)
			if _, err := f.store.MemoryStore.Change(t.Context(), &f.b, func(st *BindingStatus) {
				st.follow(chosenAt(&f.b, "refs/tags/v2", f.now()), f.now())
			}); err != nil {
				t.Fatal(err)
			}
			f.later(time.Minute)
			f.turn(t)
			f.poll(t)
			f.wantApplied(t, "the runs", tc.want...)
			if st := f.status(t); st.FollowedRef != "refs/tags/v2" {
				t.Fatalf("follows %q", st.FollowedRef)
			}
		})
	}
}

// The run that takes the place of a push that is left out waits for the change window,
// as the push had to.
func TestDue_ARunInThePlaceOfAPushWaitsForTheWindow(t *testing.T) {
	const head = "the head of the branch"
	f := newFollower(t)
	f.b.Policy.Window = "Mon-Fri 07:00-19:00 UTC"
	f.b.Webhook.FilterTags = nil
	f.RegisterBinding(f.b)
	f.norca.applies = []fakeAnswer{refusedApply, {}}
	f.sync(t)
	if _, err := f.SetPaused(t.Context(), "b", false, ""); err != nil {
		t.Fatal(err)
	}

	closed := time.Date(2026, 12, 3, 3, 0, 0, 0, time.UTC)
	f.at(closed)
	f.hold()
	f.Schedule("b", &WebhookEvent{Event: "push", Ref: "refs/heads/" + f.repo.branch, Branch: f.repo.branch})
	hook := *f.b.Webhook
	hook.FilterBranches = []string{"release-*"}
	f.b.Webhook = &hook
	f.RegisterBinding(f.b)
	f.turn(t)
	f.wantApplied(t, "outside the window", head)

	f.open(t, closed.Add(5*time.Hour))
	f.wantApplied(t, "the window opened", head, head)
}

// A process that dies during a sync leaves the run due, also at a commit that is not
// retried.
func TestDue_TheProcessDiesDuringTheRun(t *testing.T) {
	const head = "the head of the branch"
	f := newFollower(t)
	f.norca.applies = []fakeAnswer{refusedApply, {}}
	f.sync(t)
	f.store.followed = func(string) {
		if st, err := f.store.MemoryStore.Load(t.Context(), &f.b); err == nil && st.Phase == PhaseApplying {
			f.store.failSave.Store(true) // nothing is written any more
		}
	}
	f.sync(t)
	f.kill()
	f.store.followed = nil
	f.wantApplied(t, "the process that died", head, head)
	if st := f.status(t); st.Phase != PhaseApplying {
		t.Fatalf("status %+v", st)
	}

	f.start(t)
	f.poll(t)
	f.wantApplied(t, "the next process", head, head, head)
	f.poll(t)
	f.wantApplied(t, "the next poll", head, head, head)
}

// The failures of a Binding before its change do not count for the changed one.
func TestDue_AChangedBindingCountsItsFailuresAnew(t *testing.T) {
	const head = "the head of the branch"
	down := fakeAnswer{status: http.StatusServiceUnavailable, body: "no leader"}
	f := newFollower(t)
	f.norca.applies = []fakeAnswer{down, down, down, {}}
	two := 2
	f.b.Policy.MaxFailures = &two
	f.RegisterBinding(f.b)
	f.sync(t)
	f.later(time.Hour)
	f.poll(t)
	if st := f.status(t); st.Phase != PhaseDegraded {
		t.Fatalf("status %+v", st)
	}

	f.b.Values = map[string]any{"count": 2}
	f.RegisterBinding(f.b)
	f.changed(t)
	f.settle(t)
	if st := f.status(t); st.Phase != PhaseFailed || st.ConsecutiveFailures != 1 {
		t.Fatalf("status %+v", st)
	}
	f.later(time.Hour)
	f.poll(t)
	f.wantApplied(t, "the retry", head, head, head, head)
}

// The runs that were asked for and the ones that ended: a run ends those that were asked
// for before it started, and none of another count.
func TestBindingStatus_RunAsked(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		asked, taken, take int
		want               int
		due                bool
	}{
		"the only one":                        {asked: 1, take: 1, want: 1},
		"one more during the run":             {asked: 2, take: 1, want: 1, due: true},
		"an older run ends after a newer one": {asked: 3, taken: 3, take: 2, want: 3},
		"a status of another count":           {asked: 1, take: 5, want: 1},
	} {
		t.Run(name, func(t *testing.T) {
			st := &BindingStatus{RunAsked: tc.asked, RunTaken: tc.taken}
			st.take(tc.take)
			if st.RunTaken != tc.want || st.asked() != tc.due {
				t.Fatalf("taken %d, due %t", st.RunTaken, st.asked())
			}
		})
	}

	// After an early end the binding waits for its retry, and a run that was asked for
	// since then does not.
	st := &BindingStatus{Phase: PhaseFailed, LastGoodCommit: sha, FailedEarly: true, Retryable: true, NextRetry: now.Add(time.Minute)}
	if st.NeedsRun(sha, 3, now) {
		t.Error("the retry does not wait")
	}
	if st.ask(); !st.NeedsRun(sha, 3, now) {
		t.Error("a run that was asked for waits for the retry")
	}
}
