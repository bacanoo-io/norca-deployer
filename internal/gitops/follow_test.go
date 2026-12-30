// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/object"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// releaseRepo is a repository whose releases are tags: v1 and v2 name a
// commit each, and head, the head of the branch, is a commit that nobody
// released.
type releaseRepo struct {
	repo          *git.Repository
	dir, branch   string
	v1, v2, head  string
	commitCounter int
}

func newReleaseRepo(t *testing.T) *releaseRepo {
	t.Helper()
	r := &releaseRepo{dir: t.TempDir()}
	var err error
	if r.repo, err = git.PlainInit(r.dir, false); err != nil {
		t.Fatal(err)
	}
	r.v1 = r.commit(t)
	r.tag(t, "v1", r.v1)
	r.v2 = r.commit(t)
	r.tag(t, "v2", r.v2)
	r.head = r.commit(t)
	r.branch = branchOf(t, r.dir)
	return r
}

func (r *releaseRepo) commit(t *testing.T) string {
	t.Helper()
	r.commitCounter++
	w, err := r.repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	version := "1." + string(rune('0'+r.commitCounter)) + ".0"
	if err := os.WriteFile(filepath.Join(r.dir, "stack.hcl"), []byte(stackAt(version)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Add("stack.hcl"); err != nil {
		t.Fatal(err)
	}
	h, err := w.Commit(version, &git.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	return h.String()
}

func (r *releaseRepo) tag(t *testing.T, name, commit string) {
	t.Helper()
	if _, err := r.repo.CreateTag(name, plumbing.NewHash(commit), nil); err != nil {
		t.Fatal(err)
	}
}

// name is what a commit is in the tests: a failure names it, not its hash.
func (r *releaseRepo) name(commit string) string {
	switch commit {
	case r.v1:
		return "v1"
	case r.v2:
		return "v2"
	case r.head:
		return "the head of the branch"
	}
	return commit
}

// faultyStore is a MemoryStore that fails while a test says so.
type faultyStore struct {
	MemoryStore
	failLoad, failSave atomic.Bool
	followed           func(ref string) // called with what each write follows
	loaded             func()           // called after each read
	tries              atomic.Int64     // of Change
}

var errNoStore = errors.New("the store does not answer")

func (s *faultyStore) Load(ctx context.Context, b *config.GitOpsBinding) (*BindingStatus, error) {
	if s.failLoad.Load() {
		return nil, errNoStore
	}
	st, err := s.MemoryStore.Load(ctx, b)
	if s.loaded != nil {
		s.loaded()
	}
	return st, err
}

func (s *faultyStore) Change(ctx context.Context, b *config.GitOpsBinding, change func(*BindingStatus)) (*BindingStatus, error) {
	s.tries.Add(1)
	if s.failLoad.Load() || s.failSave.Load() {
		return nil, errNoStore
	}
	st, err := s.MemoryStore.Change(ctx, b, change)
	if s.followed != nil && err == nil {
		s.followed(st.FollowedRef)
	}
	return st, err
}

// follower is a reconciler of the binding b, which filter_tags lets run the
// tags v*, over a releaseRepo.
type follower struct {
	*Reconciler
	repo  *releaseRepo
	b     config.GitOpsBinding
	norca *fakeNorca
	store *faultyStore

	mu     sync.Mutex
	clock  time.Time
	opened func()        // the run at the opening of the change window
	waited time.Duration // the time until it
}

func newFollower(t *testing.T) *follower {
	t.Helper()
	return newFollowerOf(t, newReleaseRepo(t))
}

func newFollowerOf(t *testing.T, repo *releaseRepo) *follower {
	t.Helper()
	f := &follower{repo: repo, norca: &fakeNorca{}, store: &faultyStore{},
		// A Wednesday, inside the change window that some tests set.
		clock: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC),
		b: config.GitOpsBinding{Name: "b", Namespace: "production",
			Forgejo: &config.RepoConfig{URL: "file://" + filepath.ToSlash(repo.dir), Branch: repo.branch},
			Webhook: &config.WebhookConfig{SecretKey: "s", Events: []string{"push"}, FilterTags: []string{"v*"}},
			Policy:  &config.GitOpsPolicy{Mode: config.GitOpsModeApply}}}
	f.start(t)
	return f
}

// start starts a reconciler, a new process after the first one, on the same
// status.
func (f *follower) start(t *testing.T) {
	t.Helper()
	f.Reconciler = NewReconciler(NewRingLogger(200), f.norca, time.Millisecond)
	t.Cleanup(f.Close)
	f.SetStore(f.store)
	f.errOut = io.Discard
	f.now = func() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.clock }
	f.afterFunc = func(wait time.Duration, run func()) *time.Timer {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.opened, f.waited = run, wait
		return time.NewTimer(time.Hour)
	}
	f.RegisterBinding(f.b)
}

func (f *follower) at(clock time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clock = clock
}

func (f *follower) later(d time.Duration) { f.at(f.now().Add(d)) }

// open opens the change window at a time.
func (f *follower) open(t *testing.T, clock time.Time) {
	t.Helper()
	f.at(clock)
	f.mu.Lock()
	run := f.opened
	f.mu.Unlock()
	if run == nil {
		t.Fatal("no run waits for the change window")
	}
	run()
	f.settle(t)
}

// settle waits until no run is under way or scheduled, also none that starts at the
// end of another one.
func (f *follower) settle(t *testing.T) {
	t.Helper()
	eventually(t, "the runs of the binding", func() bool {
		f.Reconciler.mu.Lock()
		defer f.Reconciler.mu.Unlock()
		d, ok := f.debouncers["b"]
		return !ok || (!d.running && !d.waiting && (d.pending == nil || f.closed))
	})
}

// push is a push of a tag as the webhook of the daemon hands it on.
func (f *follower) push(t *testing.T, tag string) {
	t.Helper()
	f.Schedule("b", &WebhookEvent{Event: "push", Ref: "refs/tags/" + tag, Tag: tag})
	f.settle(t)
}

func (f *follower) sync(t *testing.T) {
	t.Helper()
	f.ScheduleTrigger("b", TriggerManual, nil)
	f.settle(t)
}

// changed is what the operator does with a changed Binding.
func (f *follower) changed(t *testing.T) {
	t.Helper()
	if err := f.ScheduleFollowed(t.Context(), "b"); err != nil {
		t.Error(err)
	}
}

func (f *follower) poll(t *testing.T) {
	t.Helper()
	f.PollOnce(t.Context(), "b")
	f.settle(t)
}

func (f *follower) status(t *testing.T) *BindingStatus {
	t.Helper()
	st, err := f.store.MemoryStore.Load(t.Context(), &f.b)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// applied names the commits that the servers were asked to apply, in their
// order.
func (f *follower) applied() []string {
	var out []string
	for _, req := range f.norca.asked() {
		if strings.HasPrefix(req.Path, "/v1/rigger/stack/apply") {
			out = append(out, f.repo.name(req.Origin["commit"]))
		}
	}
	return out
}

func (f *follower) wantApplied(t *testing.T, what string, want ...string) {
	t.Helper()
	if got := f.applied(); !slices.Equal(got, want) {
		t.Fatalf("%s: applied %q, want %q (status %+v)", what, got, want, f.status(t))
	}
}

// The run at the opening of the change window applies the tag that was pushed
// while it was closed, never the head of the branch, which nobody released.
func TestFollow_WindowAppliesThePushedTag(t *testing.T) {
	closed := time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		restart bool // a new process sets the timer from the status
	}{{"the process that planned", false}, {"after a restart", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFollower(t)
			f.b.Policy.Window = "Mon-Fri 07:00-19:00 UTC"
			f.RegisterBinding(f.b)
			f.push(t, "v1")
			f.wantApplied(t, "inside the window", "v1")

			f.at(closed)
			f.push(t, "v2")
			f.wantApplied(t, "outside the window", "v1")

			if tc.restart {
				f.Close()
				f.opened = nil
				f.start(t)
				f.armStoredWindows(t.Context(), []string{"b"})
			}
			f.open(t, closed.Add(5*time.Hour))
			f.wantApplied(t, "the window opened", "v1", "v2")

			f.poll(t)
			f.wantApplied(t, "the next poll", "v1", "v2")
		})
	}
}

// A tag whose first run fails stays what the binding follows: the poll tries
// it again when its time comes, and does not put the last good version in its
// place, which would also take the failure out of the status.
func TestFollow_ANewTagThatFailed(t *testing.T) {
	t.Run("a failure that passes", func(t *testing.T) {
		f := newFollower(t)
		f.push(t, "v1")
		f.norca.applies = []fakeAnswer{{status: http.StatusServiceUnavailable, body: "no leader"}, {}}
		f.push(t, "v2")
		if st := f.status(t); st.Phase != PhaseFailed || !st.Retryable || st.LastFailedCommit != f.repo.v2 {
			t.Fatalf("after the failure: %+v", st)
		}

		f.poll(t)
		f.wantApplied(t, "before the retry", "v1", "v2")
		if st := f.status(t); st.Phase != PhaseFailed || st.LastError == "" {
			t.Fatalf("the poll took the failure away: %+v", st)
		}

		f.later(time.Hour)
		f.poll(t)
		f.wantApplied(t, "the retry", "v1", "v2", "v2")
		if st := f.status(t); st.Phase != PhaseInSync || st.LastGoodCommit != f.repo.v2 {
			t.Fatalf("after the retry: %+v", st)
		}
	})

	t.Run("a failure that stays", func(t *testing.T) {
		f := newFollower(t)
		f.push(t, "v1")
		f.norca.applies = []fakeAnswer{{status: http.StatusBadRequest, body: "the stack is refused"}}
		f.push(t, "v2")

		f.later(time.Hour)
		f.poll(t)
		f.wantApplied(t, "the poll", "v1", "v2")
		if st := f.status(t); st.Phase != PhaseFailed || st.LastFailedCommit != f.repo.v2 || st.LastError == "" {
			t.Fatalf("the status lost the failure: %+v", st)
		}
	})
}

// A tag that is pushed while the binding is paused runs after gitops resume.
func TestFollow_ATagPushedDuringAPause(t *testing.T) {
	for _, tc := range []struct {
		name    string
		restart bool
	}{{"one process", false}, {"a restart before the resume", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFollower(t)
			f.push(t, "v1")
			if _, err := f.SetPaused(t.Context(), "b", true, "incident"); err != nil {
				t.Fatal(err)
			}
			f.push(t, "v2")
			f.wantApplied(t, "during the pause", "v1")

			if tc.restart {
				f.Close()
				f.start(t)
			}
			if _, err := f.SetPaused(t.Context(), "b", false, ""); err != nil {
				t.Fatal(err)
			}
			f.poll(t)
			f.wantApplied(t, "after the resume", "v1", "v2")
		})
	}
}

// A push that the status could not take, because the store did not answer, is
// not lost: the poll runs it once the store is back.
func TestFollow_TheStoreFailsAtThePush(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")
	f.store.failLoad.Store(true)
	f.store.failSave.Store(true)
	f.push(t, "v2")
	f.wantApplied(t, "without a status", "v1")

	f.store.failLoad.Store(false)
	f.poll(t)
	f.store.failSave.Store(false)
	f.poll(t)
	f.poll(t)
	if got := f.applied(); got[len(got)-1] != "v2" {
		t.Fatalf("applied %q", got)
	}
	if st := f.status(t); st.LastGoodCommit != f.repo.v2 {
		t.Fatalf("status %+v", st)
	}
}

// A poll that cannot read the status does not know what the binding follows:
// it does not take the head of the branch for it.
func TestFollow_APollWithoutTheStatus(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")

	// The first read of the poll fails, and the store is back after it.
	f.SetStore(&failOnce{StatusStore: f.store})
	f.poll(t)

	f.wantApplied(t, "the poll", "v1")
	if st := f.status(t); st.LastSeenCommit != f.repo.v1 {
		t.Fatalf("the poll saw %s", f.repo.name(st.LastSeenCommit))
	}
	if entries := f.logger.Tail(1, "b"); len(entries) != 1 || entries[0].Phase != "WARN" || !strings.Contains(entries[0].Error, errNoStore.Error()) {
		t.Fatalf("the poll does not say why it did not look: %+v", entries)
	}
}

// failOnce fails the first read of the status.
type failOnce struct {
	StatusStore
	failed atomic.Bool
}

func (s *failOnce) Load(ctx context.Context, b *config.GitOpsBinding) (*BindingStatus, error) {
	if s.failed.CompareAndSwap(false, true) {
		return nil, errNoStore
	}
	return s.StatusStore.Load(ctx, b)
}

// gitops sync applies the branch of the plan and makes it the one the polls
// follow. A sync that does not run, because the binding is paused, changes
// nothing: the tag stays what the binding follows.
func TestFollow_Sync(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")
	if _, err := f.SetPaused(t.Context(), "b", true, "incident"); err != nil {
		t.Fatal(err)
	}
	f.sync(t)
	if _, err := f.SetPaused(t.Context(), "b", false, ""); err != nil {
		t.Fatal(err)
	}
	f.poll(t)
	f.wantApplied(t, "a sync during the pause", "v1")

	f.sync(t)
	f.wantApplied(t, "a sync", "v1", "the head of the branch")
	f.poll(t)
	f.wantApplied(t, "the poll after the sync", "v1", "the head of the branch")
	if st := f.status(t); st.LastSeenCommit != f.repo.head {
		t.Fatalf("the poll saw %s", f.repo.name(st.LastSeenCommit))
	}
}

// A push to the branch of the plan makes the branch the one the polls follow.
func TestFollow_APushToTheBranch(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")
	f.Schedule("b", &WebhookEvent{Event: "push", Branch: f.repo.branch})
	f.settle(t)
	next := f.repo.commit(t)
	f.poll(t)
	if got := f.applied(); !slices.Equal(got, []string{"v1", "the head of the branch", next}) {
		t.Fatalf("applied %q", got)
	}
}

// A status of an earlier version names only where its good commit came from:
// the binding follows that, until a push or gitops sync says otherwise.
func TestFollow_AnEarlierStatus(t *testing.T) {
	for _, tc := range []struct {
		name string
		next func(*testing.T, *follower)
		want string
	}{
		{"a new tag", func(t *testing.T, f *follower) { f.push(t, "v2") }, "v2"},
		{"gitops sync", func(t *testing.T, f *follower) { f.sync(t) }, "the head of the branch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFollower(t)
			if err := f.store.Save(t.Context(), &f.b, &BindingStatus{Binding: "b", Phase: PhaseInSync,
				LastSeenCommit: f.repo.v1, LastGoodCommit: f.repo.v1, LastAppliedCommit: f.repo.v1, LastGoodRef: "refs/tags/v1"}); err != nil {
				t.Fatal(err)
			}
			f.poll(t)
			f.wantApplied(t, "the poll")
			tc.next(t, f)
			f.poll(t)
			f.wantApplied(t, tc.name, tc.want)
		})
	}
}

// A push that waits for the end of a run is not lost when the opening of the
// change window takes its place: that run applies the tag of the push. This
// also holds when the run under way is a gitops sync, which came before the
// push.
func TestFollow_APushThatWaits(t *testing.T) {
	for _, trigger := range []string{triggerWindow, TriggerManual} {
		t.Run(trigger, func(t *testing.T) {
			f := newFollower(t)
			f.push(t, "v1")

			running, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			f.SetPreparer(func(_ context.Context, b config.GitOpsBinding) (*RunSetup, error) {
				once.Do(func() { close(running); <-release })
				return &RunSetup{Binding: b}, nil
			})
			f.ScheduleTrigger("b", trigger, nil)
			<-running
			f.Schedule("b", &WebhookEvent{Event: "push", Tag: "v2"})
			f.ScheduleTrigger("b", triggerWindow, nil)
			close(release)
			f.settle(t)
			if got := f.applied(); got[len(got)-1] != "v2" {
				t.Fatalf("applied %q", got)
			}
			f.poll(t)
			if st := f.status(t); st.LastGoodCommit != f.repo.v2 || st.LastSeenCommit != f.repo.v2 {
				t.Fatalf("after the poll: %+v", st)
			}
		})
	}
}

// A poll that asked for the head of the tag of then does not bring it back
// after a newer tag: neither when the newer one ran meanwhile, nor when its
// run is still under way.
func TestFollow_APollThatIsLate(t *testing.T) {
	t.Run("the newer tag ran", func(t *testing.T) {
		f := newFollower(t)
		f.push(t, "v1")
		asked, answer := make(chan struct{}), make(chan struct{})
		var once sync.Once
		f.head = func(ctx context.Context, opts *FetchOptions) (string, error) {
			head, err := HeadCommit(ctx, opts)
			if opts.Tag == "v1" {
				once.Do(func() { close(asked); <-answer })
			}
			return head, err
		}
		polled := make(chan struct{})
		go func() { defer close(polled); f.PollOnce(t.Context(), "b") }()
		<-asked
		f.push(t, "v2")
		close(answer)
		<-polled
		f.settle(t)
		f.wantApplied(t, "the late poll", "v1", "v2")
		if st := f.status(t); st.LastSeenCommit != f.repo.v2 {
			t.Fatalf("the late poll left %s as the commit seen last", f.repo.name(st.LastSeenCommit))
		}
	})

	t.Run("the event of the poll waited", func(t *testing.T) {
		f := newFollower(t)
		f.push(t, "v1")
		f.push(t, "v2")
		f.ScheduleTrigger("b", triggerPoll, &WebhookEvent{Event: "poll", Tag: "v1", CommitSHA: f.repo.v1})
		f.settle(t)
		f.wantApplied(t, "the late event", "v1", "v2")
	})
}

// A tag that is pushed while a run is under way is not lost when the daemon
// stops: the next process runs it.
func TestFollow_TheDaemonStopsBeforeTheRun(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")

	running := make(chan struct{})
	f.SetPreparer(func(ctx context.Context, _ config.GitOpsBinding) (*RunSetup, error) {
		close(running)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	f.ScheduleTrigger("b", triggerWindow, nil)
	<-running
	f.Schedule("b", &WebhookEvent{Event: "push", Tag: "v2"})
	f.Close()

	f.start(t)
	f.poll(t)
	f.wantApplied(t, "the next process", "v1", "v2")
}

// A poll that looks while gitops sync waits for its turn saw the tag that the
// sync leaves: the sync applies the branch of the plan.
func TestFollow_ASyncBeforeAPoll(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")
	f.push(t, "v2")
	f.ScheduleTrigger("b", TriggerManual, nil)
	f.ScheduleTrigger("b", triggerPoll, &WebhookEvent{Event: "poll", Tag: "v2", CommitSHA: f.repo.v2})
	f.settle(t)
	f.wantApplied(t, "the sync", "v1", "v2", "the head of the branch")
}

// A tag whose deployments wait for an approval is what the binding follows:
// the poll does not apply the version before it, which would replace the
// deployments that wait.
func TestFollow_ATagThatWaitsForApproval(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")
	f.norca.setRelease("cache", awaiting)
	f.norca.setDeployment("web", deploymentAnswer("d-1", "pending"))
	f.push(t, "v2")
	f.poll(t)
	f.wantApplied(t, "the poll", "v1", "v2")
	if st := f.status(t); st.Phase != PhaseAwaitingApproval || st.ApprovalCommit != f.repo.v2 {
		t.Fatalf("status %+v", st)
	}
}

// After gitops destroy and gitops resume the binding installs the tag that it
// had, not the head of the branch.
func TestFollow_ResumeAfterADestroy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		earlier bool // the status of an earlier version
	}{{"a status of now", false}, {"a status of an earlier version", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFollower(t)
			f.push(t, "v1")
			if _, err := UpdateStatus(t.Context(), f.store, &f.b, func(st *BindingStatus) {
				if tc.earlier {
					st.FollowedRef, st.LastGoodRef = "", st.FollowedRef
				}
				st.Destroyed()
				st.Resume()
			}); err != nil {
				t.Fatal(err)
			}
			f.poll(t)
			f.wantApplied(t, "after the resume", "v1", "v1")
		})
	}
}

// A binding whose filters let in nothing beside its own branch follows its
// plan, whatever a status of before says.
func TestFollow_WithoutFilters(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")
	f.b.Webhook = &config.WebhookConfig{SecretKey: "s", Events: []string{"push"}}
	f.RegisterBinding(f.b)
	f.poll(t)
	f.wantApplied(t, "the poll", "v1", "the head of the branch")
}

// A rollback holds a binding at the head of what it follows. When the tag was
// deleted on the Git host, that is the last commit that the binding saw.
func TestRollbackHead(t *testing.T) {
	repo := newReleaseRepo(t)
	b := &config.GitOpsBinding{Name: "b", Namespace: "production",
		Forgejo: &config.RepoConfig{URL: "file://" + filepath.ToSlash(repo.dir), Branch: repo.branch},
		Webhook: &config.WebhookConfig{FilterTags: []string{"v*"}, FilterBranches: []string{"release-*"}}}
	pinned := &config.GitOpsBinding{Name: "b", Webhook: b.Webhook,
		Forgejo: &config.RepoConfig{URL: b.Forgejo.URL, Ref: "v1"}}
	gone := &config.GitOpsBinding{Name: "b", Forgejo: &config.RepoConfig{URL: b.Forgejo.URL, Branch: "gone"}}
	noHost := &config.GitOpsBinding{Name: "b", Webhook: b.Webhook, Forgejo: &config.RepoConfig{URL: b.Forgejo.URL + "/nothing"}}

	for name, tc := range map[string]struct {
		b    *config.GitOpsBinding
		st   BindingStatus
		want string // "" is an error
	}{
		"nothing chosen":                 {b, BindingStatus{}, repo.head},
		"a tag":                          {b, BindingStatus{FollowedRef: "refs/tags/v2"}, repo.v2},
		"a tag of an earlier status":     {b, BindingStatus{LastGoodRef: "refs/tags/v2"}, repo.v2},
		"a deleted tag":                  {b, BindingStatus{FollowedRef: "refs/tags/v9", LastSeenCommit: sha, LastAppliedCommit: repo.v1}, sha},
		"a deleted tag, nothing seen":    {b, BindingStatus{FollowedRef: "refs/tags/v9", LastAppliedCommit: repo.v1}, repo.v1},
		"a deleted tag, an empty status": {b, BindingStatus{FollowedRef: "refs/tags/v9"}, ""},
		"a deleted branch":               {b, BindingStatus{FollowedRef: "refs/heads/release-1", LastSeenCommit: sha}, sha},
		"a binding with a ref":           {pinned, BindingStatus{FollowedRef: "refs/tags/v2"}, repo.v1},
		"the branch of the plan is gone": {gone, BindingStatus{LastSeenCommit: sha}, ""},
		// Only a tag that is gone is known by the commit of before.
		"no repository": {noHost, BindingStatus{FollowedRef: "refs/tags/v2", LastSeenCommit: sha}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			head, err := RollbackHead(t.Context(), tc.b, &tc.st)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("no error, head %s", head)
				}
				return
			}
			if err != nil || head != tc.want {
				t.Fatalf("head %s, error %v, want %s", head, err, tc.want)
			}
		})
	}
}

// What a stopped binding that follows a pushed tag waits for, as its texts say:
// gitops resume runs the tag that failed again, and gitops sync the branch.
func TestFollow_WhatRunsAStoppedTagAgain(t *testing.T) {
	refused := fakeAnswer{status: http.StatusBadRequest, body: "the stack is refused"}
	failing := func(t *testing.T, maxFailures int, told *Notifier) *follower {
		t.Helper()
		f := newFollower(t)
		f.SetNotifier(told)
		f.b.Policy.MaxFailures = &maxFailures
		f.RegisterBinding(f.b)
		f.push(t, "v1")
		f.norca.applies = []fakeAnswer{refused, {}}
		f.push(t, "v2")
		f.poll(t)
		f.wantApplied(t, "after the failure", "v1", "v2")
		return f
	}

	for _, tc := range []struct {
		name        string
		maxFailures int
		phase       string
		told        string // the notification of a Degraded binding
	}{
		{"failed", 3, PhaseFailed, ""},
		{"Degraded", 1, PhaseDegraded, "the binding is Degraded (max_failures = 1 reached): it waits for a new commit or gitops resume"},
	} {
		t.Run(tc.name+", resume", func(t *testing.T) {
			rc := &receiver{}
			srv := httptest.NewServer(rc)
			t.Cleanup(srv.Close)
			told := newNotifier([]config.GitOpsNotification{{Name: "chat", URL: srv.URL, Events: []string{config.NotifyDegraded}}}, nil, nil)
			f := failing(t, tc.maxFailures, told)
			if st := f.status(t); st.Phase != tc.phase {
				t.Fatalf("after the failure: %+v", st)
			}
			told.Wait(t.Context())
			if got := strings.Join(rc.received(), "\n"); (tc.told == "") != (got == "") || !strings.Contains(got, tc.told) {
				t.Fatalf("notifications %q, want %q", got, tc.told)
			}
			if _, err := f.SetPaused(t.Context(), "b", false, ""); err != nil {
				t.Fatal(err)
			}
			f.poll(t)
			f.wantApplied(t, "after gitops resume", "v1", "v2", "v2")
		})
		t.Run(tc.name+", sync", func(t *testing.T) {
			f := failing(t, tc.maxFailures, nil)
			f.sync(t)
			f.wantApplied(t, "after gitops sync", "v1", "v2", "the head of the branch")
		})
	}

	// The commit was good before, and a later run of it failed (a changed spec, a
	// sync): the poll sees nothing new in it, but the resume runs it.
	for _, filters := range []bool{true, false} {
		t.Run(fmt.Sprintf("good before, resume, filters %t", filters), func(t *testing.T) {
			f := newFollower(t)
			version, again := "v1", func() { f.changed(t); f.settle(t) }
			if filters {
				f.push(t, "v1")
			} else {
				f.b.Webhook = nil
				f.RegisterBinding(f.b)
				f.poll(t)
				version, again = "the head of the branch", func() { f.sync(t) }
			}
			f.norca.applies = []fakeAnswer{refused, {}}
			again()
			f.later(time.Hour)
			f.poll(t)
			f.wantApplied(t, "after the failure", version, version)
			if _, err := f.SetPaused(t.Context(), "b", false, ""); err != nil {
				t.Fatal(err)
			}
			f.poll(t)
			f.poll(t)
			f.wantApplied(t, "after gitops resume", version, version, version)
			if st := f.status(t); st.Phase != PhaseInSync {
				t.Fatalf("after gitops resume: %+v", st)
			}
		})
	}

	// A resume is no second submission of a version that a person rejected.
	t.Run("rejected", func(t *testing.T) {
		f := newFollower(t)
		f.push(t, "v1")
		f.push(t, "v2")
		if _, err := UpdateStatus(t.Context(), f.store, &f.b, func(st *BindingStatus) {
			st.LastGoodCommit, st.ApprovalCommit, st.Phase = f.repo.v1, f.repo.v2, PhaseAwaitingApproval
			st.Rejected(reasonRejected)
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.SetPaused(t.Context(), "b", false, ""); err != nil {
			t.Fatal(err)
		}
		f.poll(t)
		f.push(t, "v2")
		f.wantApplied(t, "after gitops resume", "v1", "v2")
		f.sync(t)
		f.wantApplied(t, "after gitops sync", "v1", "v2", "the head of the branch")
	})
}

// Save puts a status in the place of the one of a binding.
func (m *MemoryStore) Save(ctx context.Context, b *config.GitOpsBinding, st *BindingStatus) error {
	_, err := m.Change(ctx, b, func(cur *BindingStatus) { *cur = *st })
	return err
}

// racingStore has another writer change the status before the first write of the
// reconciler, which is then made again.
type racingStore struct {
	*MemoryStore
	other func(*BindingStatus)
	once  sync.Once
}

func (s *racingStore) Change(ctx context.Context, b *config.GitOpsBinding, change func(*BindingStatus)) (*BindingStatus, error) {
	var err error
	s.once.Do(func() {
		var st *BindingStatus
		if st, err = s.Load(ctx, b); err != nil {
			return
		}
		change(st)
		_, err = s.MemoryStore.Change(ctx, b, s.other)
	})
	if err != nil {
		return nil, err
	}
	return s.MemoryStore.Change(ctx, b, change)
}

// A poll whose write came after the one of another writer decides on the status
// of now: another daemon has recorded a newer tag, so the head of the older one
// needs no run.
func TestFollow_APollAfterAnotherWriter(t *testing.T) {
	f := newFollower(t)
	if err := f.store.Save(t.Context(), &f.b, &BindingStatus{Binding: "b", FollowedRef: "refs/tags/v1"}); err != nil {
		t.Fatal(err)
	}
	f.SetStore(&racingStore{MemoryStore: &f.store.MemoryStore, other: func(st *BindingStatus) { st.FollowedRef = "refs/tags/v2" }})
	f.poll(t)
	for _, e := range f.logger.Tail(10, "b") {
		if e.Phase == "TRIGGER" {
			t.Fatalf("the poll started a run: %+v", e)
		}
	}
	if st := f.status(t); st.FollowedRef != "refs/tags/v2" || st.LastPoll.IsZero() || st.LastSeenCommit != "" {
		t.Fatalf("status %+v", st)
	}
}

// replan has a new process take a changed plan of the binding, as a reload does.
func (f *follower) replan(t *testing.T, change func(*config.GitOpsBinding)) {
	t.Helper()
	f.Close()
	repo, webhook := *f.b.Forgejo, config.WebhookConfig{}
	if f.b.Webhook != nil {
		webhook = *f.b.Webhook
	}
	f.b.Forgejo, f.b.Webhook = &repo, &webhook
	change(&f.b)
	f.start(t)
}

func (r *releaseRepo) branchAt(t *testing.T, name, commit string) {
	t.Helper()
	if err := r.repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(name), plumbing.NewHash(commit))); err != nil {
		t.Fatal(err)
	}
}

// A tag that a push chose before the plan chose something else does not come back
// when the plan lets a push choose again: the binding stays at the branch.
func TestFollow_AnOldTagDoesNotComeBack(t *testing.T) {
	for _, tc := range []struct {
		name       string
		away, back func(*follower) func(*config.GitOpsBinding)
		meanwhile  string
	}{
		{"a pin that goes", func(*follower) func(*config.GitOpsBinding) {
			return func(b *config.GitOpsBinding) { b.Forgejo.Ref, b.Forgejo.Branch = "v2", "" }
		}, func(f *follower) func(*config.GitOpsBinding) {
			return func(b *config.GitOpsBinding) { b.Forgejo.Ref, b.Forgejo.Branch = "", f.repo.branch }
		}, "v2"},
		{"filters that come back", func(*follower) func(*config.GitOpsBinding) {
			return func(b *config.GitOpsBinding) { b.Webhook.FilterTags = nil }
		}, func(*follower) func(*config.GitOpsBinding) {
			return func(b *config.GitOpsBinding) { b.Webhook.FilterTags = []string{"v*"} }
		}, "the head of the branch"},
		// The filters let in no tag any more, and still a branch.
		{"filters of branches", func(*follower) func(*config.GitOpsBinding) {
			return func(b *config.GitOpsBinding) {
				b.Webhook.FilterTags, b.Webhook.FilterBranches = nil, []string{"release-*"}
			}
		}, func(*follower) func(*config.GitOpsBinding) {
			return func(b *config.GitOpsBinding) { b.Webhook.FilterTags = []string{"v*"} }
		}, "the head of the branch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFollower(t)
			f.push(t, "v1")
			f.replan(t, tc.away(f))
			f.poll(t)
			f.wantApplied(t, "the changed plan", "v1", tc.meanwhile)
			if st := f.status(t); st.FollowedRef != "" || st.LastGoodRef != "" || st.FollowedRepo != "" {
				t.Fatalf("the status still names what no longer counts: %+v", st)
			}
			f.replan(t, tc.back(f))
			f.poll(t)
			f.poll(t)
			want := []string{"v1", tc.meanwhile}
			if tc.meanwhile != "the head of the branch" {
				want = append(want, "the head of the branch")
			}
			f.wantApplied(t, "the plan of before", want...)
			f.push(t, "v1")
			f.wantApplied(t, "a push", append(want, "v1")...)
		})
	}
}

// A branch that a push chose counts while the filters let it in, and only in the
// repository of the push. After that the binding goes to the branch of the plan.
func TestFollow_ABranchThatNoLongerCounts(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *follower) func(*config.GitOpsBinding){
		"other filters": func(*testing.T, *follower) func(*config.GitOpsBinding) {
			return func(b *config.GitOpsBinding) {
				b.Forgejo.Branch, b.Webhook.FilterBranches = "production", []string{"production"}
			}
		},
		"filters of tags too": func(*testing.T, *follower) func(*config.GitOpsBinding) {
			return func(b *config.GitOpsBinding) {
				b.Forgejo.Branch, b.Webhook.FilterBranches, b.Webhook.FilterTags = "production", []string{"production"}, []string{"v*"}
			}
		},
		"another repository": func(t *testing.T, f *follower) func(*config.GitOpsBinding) {
			t.Helper()
			return func(b *config.GitOpsBinding) { b.Forgejo.URL, b.Forgejo.Branch = f.repo.copy(t), "production" }
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFollower(t)
			f.repo.branchAt(t, "release-1", f.repo.v1)
			f.repo.branchAt(t, "production", f.repo.v2)
			f.b.Webhook = &config.WebhookConfig{SecretKey: "s", FilterBranches: []string{"release-*"}}
			f.RegisterBinding(f.b)
			f.Schedule("b", &WebhookEvent{Event: "push", Branch: "release-1"})
			f.settle(t)
			f.poll(t)
			f.wantApplied(t, "the pushed branch", "v1")

			f.replan(t, change(t, f))
			if opts := FollowOptions(&f.b, f.status(t)); opts.Branch != "production" {
				t.Fatalf("apply takes the branch %q", opts.Branch)
			}
			f.changed(t)
			f.settle(t)
			f.poll(t)
			f.wantApplied(t, "the changed plan", "v1", "v2")
			if st := f.status(t); st.FollowedRef != "" || st.FollowedRepo != "" {
				t.Fatalf("status %+v", st)
			}
		})
	}
}

// copy is the URL of a second repository with the same content.
func (r *releaseRepo) copy(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(r.dir)); err != nil {
		t.Fatal(err)
	}
	return "file://" + filepath.ToSlash(dir)
}

// A tag that the filters no longer let in, or that a push chose in another
// repository: nobody knows which version is released, so nothing runs by itself,
// and the status says what the binding waits for. A push that the filters let in
// runs, and so does gitops sync.
func TestFollow_ATagThatNoLongerCounts(t *testing.T) {
	const ends = "; a push that its webhook filters let in, or gitops sync, ends that"
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *follower) func(*config.GitOpsBinding)
		says   string
		tag    string // of the push that runs again
	}{
		{"other filters", func(*testing.T, *follower) func(*config.GitOpsBinding) {
			return func(b *config.GitOpsBinding) { b.Webhook.FilterTags = []string{"rel-*"} }
		}, "it follows the tag v1, which its webhook filters no longer let in" + ends, "rel-2"},
		{"another repository", func(t *testing.T, f *follower) func(*config.GitOpsBinding) {
			t.Helper()
			return func(b *config.GitOpsBinding) { b.Forgejo.URL = f.repo.copy(t) }
		}, "it follows the tag v1 of another repository than the one it names now" + ends, "v2"},
	} {
		for _, goesOn := range []string{"a push", "gitops sync"} {
			t.Run(tc.name+", "+goesOn, func(t *testing.T) {
				f := newFollower(t)
				f.repo.tag(t, "rel-2", f.repo.v2)
				f.b.Policy.Window = "Mon-Fri 07:00-19:00 UTC"
				f.RegisterBinding(f.b)
				f.push(t, "v1")
				f.replan(t, tc.change(t, f))

				f.changed(t)
				f.settle(t)
				f.poll(t)
				f.ScheduleTrigger("b", triggerWindow, nil)
				f.settle(t)
				f.ScheduleTrigger("b", triggerPoll, &WebhookEvent{Event: "poll", Tag: "v1", CommitSHA: f.repo.v1})
				f.settle(t)
				f.wantApplied(t, "after the change", "v1")
				st := f.status(t)
				if st.FollowedRef != "refs/tags/v1" || !strings.HasSuffix(st.LastPollError, tc.says) || st.Phase != PhaseInSync {
					t.Fatalf("status %+v, want %s", st, tc.says)
				}
				for _, named := range []bool{false, true} {
					held, err := st.Held(&f.b, f.now(), named, nil)
					if want := map[bool]string{false: tc.says}[named]; err != nil || held != want {
						t.Fatalf("held %q, %v, want %q", held, err, want)
					}
				}
				if left, err := st.LeftOut(&f.b, f.now(), nil); err != nil || left != tc.says {
					t.Fatalf("left out %q, %v", left, err)
				}
				// --force runs the tag.
				if opts := FollowOptions(&f.b, st); opts.Tag != "v1" || opts.Branch != "" {
					t.Fatalf("options %+v", opts)
				}

				want := "the head of the branch"
				if goesOn == "a push" {
					want = "v2"
					f.push(t, tc.tag)
				} else {
					f.sync(t)
				}
				if st := f.status(t); st.LastPollError != "" {
					t.Fatalf("after %s, without a poll: %+v", goesOn, st)
				}
				f.poll(t)
				f.wantApplied(t, goesOn, "v1", want)
				if st := f.status(t); st.LastPollError != "" || st.Phase != PhaseInSync {
					t.Fatalf("after %s: %+v", goesOn, st)
				}
			})
		}
	}
}

// The status names the repository without its credentials, and the same one by
// another URL is not another one.
func TestFollow_TheRepositoryOfAPush(t *testing.T) {
	st := &BindingStatus{}
	b := &config.GitOpsBinding{Name: "b", Webhook: &config.WebhookConfig{FilterTags: []string{"v*"}},
		Forgejo: &config.RepoConfig{URL: "https://user:s3cr3t@Git.example.com:3000/Acme/Platform.git"}}
	st.follow(chosenAt(b, "refs/tags/v1", time.Now()), time.Now())
	if st.FollowedRepo == "" || strings.Contains(st.FollowedRepo, "s3cr3t") {
		t.Fatalf("repository %q", st.FollowedRepo)
	}
	for url, same := range map[string]bool{
		"https://git.example.com:3000/acme/platform": true,
		"git@git.example.com:acme/platform.git":      true,
		"https://git.example.com/acme/other.git":     false,
		"https://other.example.com/acme/platform":    false,
	} {
		b.Forgejo.URL = url
		if f := followsOf(b, st); f.ref != "refs/tags/v1" || (f.waits == "") != same {
			t.Errorf("%s: %+v", url, f)
		}
	}
	local := &config.GitOpsBinding{Name: "b", Webhook: b.Webhook, Forgejo: &config.RepoConfig{URL: "/srv/one"}}
	st.follow(chosenAt(local, "refs/tags/v1", time.Now()), time.Now())
	local.Forgejo.URL = "/srv/two"
	if f := followsOf(local, st); f.waits == "" {
		t.Errorf("a local path: %+v", f)
	}
}

// within schedules events that come within one debounce time, and then ends it.
func (f *follower) within(t *testing.T, events ...func()) {
	t.Helper()
	was := f.debounce
	f.debounce = time.Hour
	for _, event := range events {
		event()
	}
	f.debounce = was
	f.Reconciler.mu.Lock()
	d := f.debouncers["b"]
	f.Reconciler.mu.Unlock()
	f.fire("b", d)
	f.settle(t)
}

// Of events that become one, a sync of a person comes first, then a push, then a
// changed Binding, then the change window or a poll, whichever came first. A push
// that comes after the sync is not lost: it runs after it.
func TestFollow_EventsWithinTheDebounceTime(t *testing.T) {
	const branch = "the head of the branch"
	events := func(f *follower) map[string]func() {
		return map[string]func(){
			"sync":     func() { f.ScheduleTrigger("b", TriggerManual, nil) },
			"push":     func() { f.Schedule("b", &WebhookEvent{Event: "push", Tag: "v2", CommitSHA: f.repo.v1}) },
			"main":     func() { f.Schedule("b", &WebhookEvent{Event: "push", Branch: f.repo.branch, CommitSHA: f.repo.v1}) },
			"followed": func() { f.changed(t) },
			"window":   func() { f.ScheduleTrigger("b", triggerWindow, nil) },
			"poll": func() {
				f.ScheduleTrigger("b", triggerPoll, &WebhookEvent{Event: "poll", Tag: "v1", CommitSHA: f.repo.v1})
			},
		}
	}
	for _, tc := range []struct {
		events, triggers, applied []string
	}{
		{[]string{"sync", "push"}, []string{TriggerManual, triggerWebhook}, []string{branch, "v2"}},
		{[]string{"sync", "followed"}, []string{TriggerManual}, []string{branch}},
		{[]string{"sync", "window"}, []string{TriggerManual}, []string{branch}},
		{[]string{"sync", "poll"}, []string{TriggerManual}, []string{branch}},
		{[]string{"push", "sync"}, []string{TriggerManual}, []string{branch}},
		{[]string{"push", "followed"}, []string{triggerWebhook}, []string{"v2"}},
		{[]string{"push", "window"}, []string{triggerWebhook}, []string{"v2"}},
		{[]string{"push", "poll"}, []string{triggerWebhook}, []string{"v2"}},
		{[]string{"followed", "sync"}, []string{TriggerManual}, []string{branch}},
		{[]string{"followed", "push"}, []string{triggerWebhook}, []string{"v2"}},
		{[]string{"followed", "window"}, []string{TriggerManual}, []string{"v1"}},
		{[]string{"followed", "poll"}, []string{TriggerManual}, []string{"v1"}},
		{[]string{"window", "sync"}, []string{TriggerManual}, []string{branch}},
		{[]string{"window", "push"}, []string{triggerWebhook}, []string{"v2"}},
		{[]string{"window", "followed"}, []string{TriggerManual}, []string{"v1"}},
		{[]string{"window", "poll"}, []string{triggerWindow}, []string{"v1"}},
		{[]string{"poll", "sync"}, []string{TriggerManual}, []string{branch}},
		{[]string{"poll", "push"}, []string{triggerWebhook}, []string{"v2"}},
		{[]string{"poll", "followed"}, []string{TriggerManual}, []string{"v1"}},
		{[]string{"poll", "window"}, []string{triggerWindow}, []string{"v1"}},
		{[]string{"sync", "push", "followed", "window", "poll"}, []string{TriggerManual, triggerWebhook}, []string{branch, "v2"}},
		{[]string{"sync", "push", "sync"}, []string{TriggerManual}, []string{branch}},
		// A push to the branch of the plan needs no run after the sync.
		{[]string{"sync", "main"}, []string{TriggerManual}, []string{branch}},
		{[]string{"sync", "push", "main"}, []string{TriggerManual}, []string{branch}},
		{[]string{"push", "sync", "push"}, []string{TriggerManual, triggerWebhook}, []string{branch, "v2"}},
	} {
		t.Run(strings.Join(tc.events, ", "), func(t *testing.T) {
			f := newFollower(t)
			f.push(t, "v1")
			var schedule []func()
			for _, e := range tc.events {
				schedule = append(schedule, events(f)[e])
			}
			f.within(t, schedule...)
			f.wantApplied(t, "the events", append([]string{"v1"}, tc.applied...)...)
			var triggers []string
			for _, e := range f.logger.Tail(200, "b") {
				if e.Phase == "TRIGGER" && strings.HasPrefix(e.Details, "Reconciliation triggered") {
					triggers = append(triggers, e.Trigger)
				}
			}
			if want := append([]string{triggerWebhook}, tc.triggers...); !slices.Equal(triggers, want) {
				t.Fatalf("triggers %q, want %q", triggers, want)
			}
			// The polls stay at what ran last.
			f.poll(t)
			f.wantApplied(t, "the next poll", append([]string{"v1"}, tc.applied...)...)
		})
	}
}

// The commit in a payload may be old: a push that comes within the debounce time
// of a sync does not make it run.
func TestFollow_APushAfterASyncTakesTheHead(t *testing.T) {
	for name, filters := range map[string][]string{"a filter of tags": {"v*"}, "no filter": nil} {
		t.Run(name, func(t *testing.T) {
			f := newFollower(t)
			f.b.Webhook = &config.WebhookConfig{SecretKey: "s", FilterTags: filters}
			f.RegisterBinding(f.b)
			f.within(t,
				func() { f.ScheduleTrigger("b", TriggerManual, nil) },
				func() { f.Schedule("b", &WebhookEvent{Event: "push", Branch: f.repo.branch, CommitSHA: f.repo.v1}) })
			f.wantApplied(t, "the sync and the push", "the head of the branch")
		})
	}
}

// A sync that a person asked of a Binding is not served by the run of a changed
// spec: the branch of the spec runs.
func TestFollow_ASyncRequestAndAChangedSpec(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")
	f.within(t,
		func() {
			if ok, err := f.ScheduleRequest(t.Context(), "b", RunRequest{Sync: "s1"}); !ok || err != nil {
				t.Fatal(ok, err)
			}
		},
		func() { f.changed(t) })
	f.wantApplied(t, "the sync", "v1", "the head of the branch")
	if st := f.status(t); st.SyncRequestServed != "s1" || st.FollowedRef != "" {
		t.Fatalf("status %+v", st)
	}
}

// kill ends the process of the reconciler as a crash does: it writes nothing more.
func (f *follower) kill() {
	f.store.failSave.Store(true)
	f.Close()
	f.store.failSave.Store(false)
}

func waitTried(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("still waiting after a minute")
	}
}

// What a push chose is in the status before its run starts, so the next process
// runs it when this one is killed within the debounce time.
func TestFollow_APushIsWrittenAtOnce(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")
	f.debounce = time.Hour
	waitTried(t, f.Schedule("b", &WebhookEvent{Event: "push", Tag: "v2"}))
	if st := f.status(t); st.FollowedRef != "refs/tags/v2" || st.LastAppliedCommit != f.repo.v1 {
		t.Fatalf("status %+v", st)
	}
	// A push to the branch of the plan is a choice too.
	waitTried(t, f.Schedule("b", &WebhookEvent{Event: "push", Branch: f.repo.branch}))
	if st := f.status(t); st.FollowedRef != "" || st.FollowedRepo != "" {
		t.Fatalf("status %+v", st)
	}
	waitTried(t, f.Schedule("b", &WebhookEvent{Event: "push", Tag: "v2"}))
	f.wantApplied(t, "within the debounce time", "v1")
	f.kill()

	f.start(t)
	f.poll(t)
	f.wantApplied(t, "the next process", "v1", "v2")
}

// Servers that do not answer get the choice when they answer again, also without a
// poll and without a run. The log says so once.
func TestFollow_AChoiceThatIsWrittenLater(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")
	f.debounce, f.recordEvery = time.Hour, time.Millisecond
	f.store.failSave.Store(true)
	for _, tag := range []string{"v2", "v1", "v2"} {
		waitTried(t, f.Schedule("b", &WebhookEvent{Event: "push", Tag: tag}))
	}
	// Some more tries that fail.
	tries := f.store.tries.Load()
	eventually(t, "more tries", func() bool { return f.store.tries.Load() > tries+5 })
	warnings := func() (n int) {
		for _, e := range f.logger.Tail(200, "b") {
			if e.Phase == "WARN" && strings.HasPrefix(e.Details, "The tag or branch of the push was not written") {
				n++
			}
		}
		return n
	}
	if n := warnings(); n != 1 {
		t.Fatalf("%d warnings", n)
	}
	f.store.failSave.Store(false)
	eventually(t, "the choice in the status", func() bool { return f.status(t).FollowedRef == "refs/tags/v2" })
	eventually(t, "the end of the tries", func() bool {
		f.Reconciler.mu.Lock()
		defer f.Reconciler.mu.Unlock()
		return !f.recorders["b"].retrying
	})

	// The next time is told again.
	f.store.failSave.Store(true)
	waitTried(t, f.Schedule("b", &WebhookEvent{Event: "push", Tag: "v1"}))
	eventually(t, "the second warning", func() bool { return warnings() == 2 })
	f.store.failSave.Store(false)
	eventually(t, "the second choice in the status", func() bool { return f.status(t).FollowedRef == "refs/tags/v1" })
}

// A binding that is taken away gets no status from a try that is under way.
func TestFollow_NoChoiceOfABindingThatIsGone(t *testing.T) {
	// The end does not wait for the next try.
	for _, every := range []time.Duration{time.Millisecond, time.Hour} {
		t.Run(every.String(), func(t *testing.T) {
			f := newFollower(t)
			f.debounce, f.recordEvery = time.Hour, every
			f.store.failSave.Store(true)
			waitTried(t, f.Schedule("b", &WebhookEvent{Event: "push", Tag: "v2"}))
			waitTried(t, f.UnregisterBinding("b"))
			f.store.failSave.Store(false)
			tries := f.store.tries.Load()
			f.Close()
			if st := f.status(t); f.store.tries.Load() != tries || st.FollowedRef != "" {
				t.Fatalf("written after the end: %+v", st)
			}
		})
	}
}

// A process that stops, or whose run comes late, does not put an older choice over
// the newer one of another process.
func TestFollow_AnOlderChoiceOfAnotherProcess(t *testing.T) {
	for _, late := range []string{"the stop", "the run"} {
		t.Run(late, func(t *testing.T) {
			f := newFollower(t)
			f.debounce = time.Hour
			waitTried(t, f.Schedule("b", &WebhookEvent{Event: "push", Tag: "v1"}))

			other := &follower{repo: f.repo, b: f.b, norca: f.norca, store: f.store, clock: f.now()}
			other.start(t)
			other.push(t, "v2")
			if late == "the run" {
				f.Reconciler.mu.Lock()
				d := f.debouncers["b"]
				f.Reconciler.mu.Unlock()
				f.fire("b", d)
				f.settle(t)
			}
			f.Close()
			other.poll(t)
			other.wantApplied(t, late, "v2")
			if st := f.status(t); st.FollowedRef != "refs/tags/v2" {
				t.Fatalf("status %+v", st)
			}
		})
	}
}

// A push that waits runs only when the plan still lets it in at its turn.
func TestFollow_APushAndAChangeOfThePlan(t *testing.T) {
	for name, tc := range map[string]struct {
		before, after func(*config.GitOpsBinding)
		event         WebhookEvent
		want          []string
	}{
		"other filters": {after: func(b *config.GitOpsBinding) { b.Webhook.FilterTags = []string{"rel-*"} },
			event: WebhookEvent{Event: "push", Tag: "v2"}},
		"no filters": {after: func(b *config.GitOpsBinding) { b.Webhook.FilterTags = nil },
			event: WebhookEvent{Event: "push", Tag: "v2"}},
		"another branch": {before: func(b *config.GitOpsBinding) { b.Webhook.FilterTags = nil },
			after: func(b *config.GitOpsBinding) { b.Webhook.FilterTags, b.Forgejo.Branch = nil, "other" },
			event: WebhookEvent{Event: "push", Branch: "BRANCH"}},
		"another pin": {after: func(b *config.GitOpsBinding) { b.Forgejo.Ref = "v1" },
			event: WebhookEvent{Event: "push", Tag: "v2"}},
		"the same pin": {after: func(b *config.GitOpsBinding) { b.Forgejo.Ref = "refs/tags/v2" },
			event: WebhookEvent{Event: "push", Tag: "v2"}, want: []string{"v2"}},
		"filters that let it in": {before: func(b *config.GitOpsBinding) { b.Webhook.FilterTags = nil },
			event: WebhookEvent{Event: "push", Tag: "v2"}, want: []string{"v2"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFollower(t)
			f.repo.branchAt(t, "other", f.repo.v1)
			if tc.event.Branch == "BRANCH" {
				tc.event.Branch = f.repo.branch
			}
			plan := func(change func(*config.GitOpsBinding)) {
				repo, webhook := *f.b.Forgejo, *f.b.Webhook
				b := f.b
				b.Forgejo, b.Webhook = &repo, &webhook
				if change != nil {
					change(&b)
				}
				f.RegisterBinding(b)
			}
			plan(tc.before)
			f.within(t, func() { waitTried(t, f.Schedule("b", &tc.event)) }, func() { plan(tc.after) })
			f.wantApplied(t, name, tc.want...)
			if name == "filters that let it in" && f.status(t).FollowedRef != "refs/tags/v2" {
				t.Fatalf("status %+v", f.status(t))
			}
		})
	}
}

// The log ends with the process: a choice that is lost at the stop is on its error
// output too.
func TestFollow_AChoiceLostAtTheStop(t *testing.T) {
	f := newFollower(t)
	var out strings.Builder
	f.SetErrorOutput(&out)
	f.debounce = time.Hour
	f.store.failSave.Store(true)
	waitTried(t, f.Schedule("b", &WebhookEvent{Event: "push", Tag: "v2"}))
	f.Close()
	const want = "[WARN] gitops binding b: The tag or branch of the last push was not written into the status: the next start does not run it unless its webhook is sent again: the store does not answer\n"
	if out.String() != want {
		t.Fatalf("printed %q", out.String())
	}
}

// The answer of a webhook waits for the first try to write what the push chose, but
// not for servers that do not answer.
func TestReconciler_AwaitRecords(t *testing.T) {
	r := NewReconciler(nil, nil, time.Hour)
	t.Cleanup(r.Close)
	never, done := make(chan struct{}), make(chan struct{})
	close(done)
	r.recordWait = time.Hour
	r.AwaitRecords(t.Context(), done, done)
	r.recordWait = time.Millisecond
	r.AwaitRecords(t.Context(), done, never)
}

// The status of an earlier version names no repository of the push: it is the one
// of now, and is written down before it changes. The same tag in another repository
// is another version.
func TestFollow_TheSameTagInAnotherRepository(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")
	first := f.status(t).FollowedRepo
	if _, err := f.store.Change(t.Context(), &f.b, func(st *BindingStatus) { st.FollowedRepo = "" }); err != nil {
		t.Fatal(err)
	}
	f.poll(t)
	if st := f.status(t); first == "" || st.FollowedRepo != first || st.FollowedRef != "refs/tags/v1" {
		t.Fatalf("status %+v, want the repository %q", st, first)
	}

	f.replan(t, func(b *config.GitOpsBinding) { b.Forgejo.URL = f.repo.copy(t) })
	f.poll(t)
	if st := f.status(t); !strings.HasPrefix(st.LastPollError, waitsPrefix) || st.FollowedRepo != first {
		t.Fatalf("status %+v", st)
	}
	f.push(t, "v1")
	f.poll(t)
	f.wantApplied(t, "a push of the same tag", "v1", "v1")
	if st := f.status(t); st.FollowedRepo != SanitizeURL(f.b.Forgejo.URL) || st.LastPollError != "" {
		t.Fatalf("status %+v", st)
	}
}

// slowStore answers a write late.
type slowStore struct {
	*MemoryStore
	written atomic.Bool
}

func (s *slowStore) Change(ctx context.Context, b *config.GitOpsBinding, change func(*BindingStatus)) (*BindingStatus, error) {
	time.Sleep(100 * time.Millisecond)
	defer s.written.Store(true)
	return s.MemoryStore.Change(ctx, b, change)
}

// The Git host gets its answer after the status has the tag of its push.
func TestDaemon_AWebhookIsAnsweredWhenItsTagIsWritten(t *testing.T) {
	f := newDaemonFixture(t, DaemonConfig{Debounce: time.Hour}, config.GitOpsBinding{Name: "b", Namespace: "production", Policy: planOnly(),
		Forgejo: &config.RepoConfig{URL: "/o/r.git", Branch: "main"},
		Webhook: &config.WebhookConfig{SecretKey: "secret", Events: []string{"push"}, FilterTags: []string{"v*"}}})
	store := &slowStore{MemoryStore: &MemoryStore{}}
	f.daemon.reconciler.SetStore(store)
	if n := f.matched(t, "push", "secret", strings.Replace(push(sha), "refs/heads/main", "refs/tags/v1", 1)); n != 1 || !store.written.Load() {
		t.Fatalf("%d bindings, written %v", n, store.written.Load())
	}
	if st, err := f.daemon.reconciler.Status(t.Context(), "b"); err != nil || st.FollowedRef != "refs/tags/v1" {
		t.Fatalf("status %+v, %v", st, err)
	}
}

// The opening of the change window does not submit a rejected version again, nor one
// that failed for good. The next version runs.
func TestFollow_AWindowAfterARejection(t *testing.T) {
	for name, set := range map[string]func(*BindingStatus, string){
		"rejected": func(st *BindingStatus, commit string) { rejects(st, commit, reasonRejected) },
		"failed":   func(st *BindingStatus, commit string) { st.Failed(commit, errors.New("refused"), 5, time.Now()) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFollower(t)
			f.push(t, "v1")
			if _, err := f.store.Change(t.Context(), &f.b, func(st *BindingStatus) { set(st, f.repo.v1) }); err != nil {
				t.Fatal(err)
			}
			f.ScheduleTrigger("b", triggerWindow, nil)
			f.settle(t)
			f.wantApplied(t, "the window opens", "v1")
			f.push(t, "v2")
			f.ScheduleTrigger("b", triggerWindow, nil)
			f.settle(t)
			if got := f.applied(); got[1] != "v2" {
				t.Fatalf("applied %q", got)
			}
		})
	}
}

// While a sync runs, the status keeps the tag of the push that waits for it: a daemon
// that is killed then has not lost the push.
func TestFollow_ASyncKeepsThePushThatWaits(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")
	var mu sync.Mutex
	var refs []string
	f.within(t,
		func() { f.ScheduleTrigger("b", TriggerManual, nil) },
		func() { waitTried(t, f.Schedule("b", &WebhookEvent{Event: "push", Tag: "v2"})) },
		func() { f.store.followed = func(ref string) { mu.Lock(); defer mu.Unlock(); refs = append(refs, ref) } })
	mu.Lock()
	defer mu.Unlock()
	if len(refs) == 0 || slices.ContainsFunc(refs, func(ref string) bool { return ref != "refs/tags/v2" }) {
		t.Fatalf("the writes follow %q", refs)
	}
	f.wantApplied(t, "both", "v1", "the head of the branch", "v2")
}

// After a failed run the cluster may be left in between. A person resumes the binding,
// and its branch or plan goes back to the version before: that one runs again.
func TestFollow_TheVersionBeforeRunsAfterAResume(t *testing.T) {
	f := newFollower(t)
	f.push(t, "v1")
	if _, err := f.store.Change(t.Context(), &f.b, func(st *BindingStatus) {
		st.Failed(f.repo.v2, errors.New("refused"), 5, time.Now())
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.SetPaused(t.Context(), "b", false, ""); err != nil {
		t.Fatal(err)
	}
	f.poll(t)
	f.wantApplied(t, "the poll after the resume", "v1", "v1")
	if st := f.status(t); st.Phase != PhaseInSync || st.LastError != "" {
		t.Fatalf("the status is %s with the error %q", st.Phase, st.LastError)
	}
}

// A run that started before the plan changed writes its status after it. The filters
// that count are the present ones: the tag that a push chose by them stays.
func TestFollow_TheRunOfAnEarlierPlanKeepsTheTag(t *testing.T) {
	f := newFollower(t)
	f.debounce = time.Hour
	before := f.b
	before.Webhook = &config.WebhookConfig{SecretKey: "s"}
	waitTried(t, f.Schedule("b", &WebhookEvent{Event: "push", Tag: "v2"}))
	if _, err := f.updateStatus(t.Context(), &before, func(st *BindingStatus) { st.LastError = "" }); err != nil {
		t.Fatal(err)
	}
	if st := f.status(t); st.FollowedRef != "refs/tags/v2" {
		t.Fatalf("the status follows %q", st.FollowedRef)
	}
}
