// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// followModel is what a person expects of a binding: which version may run by itself
// after all that happened. It knows nothing of the status.
type followModel struct {
	plan     string
	chosen   string // the tag of the last push that counts, "" for the branch of the plan
	chosenIn int    // the repository of that push
	paused   bool
	closed   bool   // the change window
	rejected string // the version whose deployment a person rejected
	of       deploys
	refused  deploys // what the binding deployed when it was rejected
	due      starter // a run that somebody started and that did not get to its apply
	request  bool    // a sync request is recorded and no run has served it
	since    bool    // a push chose something after that request
}

// deploys is what a binding deploys beside its version.
type deploys struct{ repo, value int }

// starter is what starts a run.
type starter int

const (
	itself        starter = iota
	changedSpec           // runs outside the change window, but no rejected version
	askedByPerson         // runs that one too
)

const branchHead = "the head of the branch"

// modelPlans are the plans of the binding, and the tags that each one lets in.
var modelPlans = map[string]struct {
	change func(*config.GitOpsBinding)
	letsIn []string
}{
	"each tag":      {func(b *config.GitOpsBinding) { b.Webhook.FilterTags = []string{"v*"} }, []string{"v1", "v2"}},
	"only v1":       {func(b *config.GitOpsBinding) { b.Webhook.FilterTags = []string{"v1"} }, []string{"v1"}},
	"only branches": {func(b *config.GitOpsBinding) { b.Webhook.FilterBranches = []string{"release-*"} }, nil},
	"no filters":    {func(*config.GitOpsBinding) {}, nil},
	"a pin":         {func(b *config.GitOpsBinding) { b.Forgejo.Ref, b.Forgejo.Branch = "v2", "" }, []string{"v2"}},
}

// chooses tells whether a push chooses what the binding follows.
func (m *followModel) chooses() bool { return m.plan == "each tag" || m.plan == "only v1" }

// version is the version that may run, "" for none: nobody knows which one is
// released.
func (m *followModel) version() string {
	switch {
	case m.plan == "a pin":
		return "v2"
	case !m.chooses() || m.chosen == "":
		return branchHead
	case m.chosenIn != m.of.repo:
		return ""
	case m.plan == "only v1" && m.chosen != "v1":
		return ""
	}
	return m.chosen
}

// synced is the version that a sync runs.
func (m *followModel) synced() string {
	if m.plan == "a pin" {
		return "v2"
	}
	return branchHead
}

func (m *followModel) isRejected(version string) bool {
	return version == m.rejected && m.of == m.refused
}

// may tells whether a version may be applied now, by a run that by started.
func (m *followModel) may(version string, by starter) bool {
	by = max(by, m.due)
	switch {
	case m.paused:
		return false
	case m.request && version == m.synced():
		return true
	case version != m.version():
		return false
	}
	return by == askedByPerson || (!m.isRejected(version) && (by == changedSpec || !m.closed))
}

// A binding runs by itself only what the present plan and its filters let in, or what
// a person asked for. Random sequences of pushes, polls, syncs, pauses, rejections,
// failures, windows and changes of the plan, its repository and its values, in two
// daemons that are stopped and killed, that write late and that do not reach the Git
// host, never apply anything else. At the end the right version runs, with the values of
// the last change, and no sync request is left.
func TestFollow_RandomSequences(t *testing.T) {
	repo := newReleaseRepo(t)
	urls := [2]string{"file://" + filepath.ToSlash(repo.dir), repo.copy(t)}
	for seed := range uint64(40) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			followSequence(t, repo, urls, rand.New(rand.NewPCG(seed, 7)))
		})
	}
}

func followSequence(t *testing.T, repo *releaseRepo, urls [2]string, rnd *rand.Rand) {
	t.Helper()
	first := newFollowerOf(t, repo)
	first.b.Policy.Window = "Mon-Fri 07:00-19:00 UTC"
	first.RegisterBinding(first.b)
	second := &follower{repo: repo, b: first.b, norca: first.norca, store: first.store, clock: first.now()}
	second.start(t)
	both := []*follower{first, second}
	store := first.store

	// The Git host: it answers, it does not say its head, or it does not answer at all.
	var host atomic.Int32
	errAway := errors.New("the Git host does not answer")
	reach := func(f *follower) {
		head := f.head
		f.head = func(ctx context.Context, opts *FetchOptions) (string, error) {
			if host.Load() > 0 {
				return "", errAway
			}
			return head(ctx, opts)
		}
		f.SetPreparer(func(_ context.Context, b config.GitOpsBinding) (*RunSetup, error) {
			if host.Load() > 1 {
				return nil, errAway
			}
			return &RunSetup{Binding: b, Client: f.norca}, nil
		})
	}
	for _, f := range both {
		reach(f)
	}

	m := &followModel{plan: "each tag"}
	var log []string
	seen := 0
	check := func(by starter, op string, args ...any) {
		t.Helper()
		log = append(log, fmt.Sprintf(op, args...))
		applied := first.applied()
		for _, got := range applied[seen:] {
			if !m.may(got, by) {
				t.Fatalf("%q applied %s\n%q\nthe model %+v\nthe status %+v", log[len(log)-1], got, log, *m, first.status(t))
			}
		}
		// The rejection ends with a run that a person asked for, and with the run of
		// another version, also one that only plans.
		if (len(applied) > seen || m.version() != m.rejected) && first.status(t).RejectedCommit == "" {
			m.rejected = ""
		}
		m.due = max(m.due, by)
		if len(applied) > seen || m.paused {
			m.due = itself
		}
		if m.request && first.status(t).SyncRequestPending == "" {
			// It is served, or a pause ended it. A sync goes to the branch of the plan
			// once it has started, which only the status tells of one that a pause ended.
			if m.request = false; !m.since && (!m.paused || first.status(t).FollowedRef == "") {
				m.chosen = ""
			}
		}
		seen = len(applied)
	}
	end := func(f *follower, killed bool) {
		if killed {
			f.kill()
		} else {
			f.Close()
		}
		f.start(t)
		reach(f)
		f.armStoredWindows(t.Context(), []string{"b"})
		f.settle(t)
	}
	at := func(clock time.Time) {
		for _, f := range both {
			f.at(clock)
		}
	}
	// The window opens at noon of a later working day.
	open := func(days int) {
		day := first.now().Truncate(24*time.Hour).AddDate(0, 0, days)
		for day.Weekday() == time.Saturday || day.Weekday() == time.Sunday {
			day = day.AddDate(0, 0, 1)
		}
		at(day.Add(12 * time.Hour))
	}
	// A tag that the plan lets in, "" when it lets in none.
	tag := func() string {
		tags := modelPlans[m.plan].letsIn
		if len(tags) == 0 {
			return ""
		}
		return tags[rnd.IntN(len(tags))]
	}
	choose := func(tag string) {
		if m.chooses() {
			m.chosen, m.chosenIn, m.since = tag, m.of.repo, true
			m.due = min(m.due, changedSpec) // it takes the place of a sync
		}
	}
	// A push that waits for its debounce time while something else happens, or none.
	held := func(f *follower) (v string, turn func(), what string) {
		if v = tag(); v == "" || rnd.IntN(2) == 0 {
			return "", func() {}, ""
		}
		choose(v)
		f.hold()
		waitTried(t, f.Schedule("b", &WebhookEvent{Event: "push", Tag: v}))
		return v, func() { f.turn(t) }, " in the debounce time of a push of " + v
	}
	reject := func(v string) {
		commit := map[string]string{"v1": repo.v1, "v2": repo.v2, branchHead: repo.head}[v]
		m.rejected, m.refused = v, m.of
		if _, err := store.Change(t.Context(), &first.b, func(st *BindingStatus) {
			st.ApprovalSpec = deployPrint(&first.b)
			rejects(st, commit, reasonRejected)
		}); err != nil {
			t.Fatal(err)
		}
	}
	register := func(b config.GitOpsBinding) {
		for _, d := range both {
			d.b = b
			d.RegisterBinding(b)
		}
	}

	for n := range 30 {
		i := rnd.IntN(2)
		f := both[i]
		at(first.now().Add(time.Second))
		switch op := rnd.IntN(20); op {
		case 0, 1, 2:
			if v := tag(); v != "" {
				choose(v)
				f.push(t, v)
				check(itself, "daemon %d: push %s", i, v)
			}
		case 3, 4:
			f.poll(t)
			check(itself, "daemon %d: poll", i)
		case 5:
			if !m.paused {
				m.chosen, m.since = "", false
			}
			f.sync(t)
			check(askedByPerson, "daemon %d: sync", i)
		case 6:
			m.paused = true
			if _, err := f.SetPaused(t.Context(), "b", true, "x"); err != nil {
				t.Fatal(err)
			}
			check(itself, "daemon %d: pause", i)
		case 7:
			m.paused = false
			if _, err := f.SetPaused(t.Context(), "b", false, ""); err != nil {
				t.Fatal(err)
			}
			check(itself, "daemon %d: resume", i)
		case 8:
			killed := rnd.IntN(2) == 0
			end(f, killed)
			check(itself, "daemon %d: new process, killed %t", i, killed)
		case 9:
			// Killed after the push was accepted, and before its run.
			if v := tag(); v != "" {
				choose(v)
				f.debounce = time.Hour
				waitTried(t, f.Schedule("b", &WebhookEvent{Event: "push", Tag: v}))
				end(f, true)
				check(itself, "daemon %d: push %s, killed before its run", i, v)
			}
		case 10:
			// The servers never heard of this push.
			if v := tag(); v != "" {
				f.debounce = time.Hour
				store.failSave.Store(true)
				waitTried(t, f.Schedule("b", &WebhookEvent{Event: "push", Tag: v}))
				end(f, true)
				check(itself, "daemon %d: push %s without servers, killed", i, v)
			}
		case 11:
			_, turn, what := held(f)
			m.of.value++
			b := first.b
			b.Values = map[string]any{"count": m.of.value}
			register(b)
			f.changed(t)
			turn()
			f.settle(t)
			check(changedSpec, "daemon %d: changed spec%s", i, what)
		case 12:
			first.norca.mu.Lock()
			first.norca.applies = append(first.norca.applies, []fakeAnswer{{status: http.StatusBadRequest, body: "refused"},
				{status: http.StatusServiceUnavailable, body: "no leader"}}[rnd.IntN(2)])
			first.norca.mu.Unlock()
			check(itself, "the next apply fails")
		case 13:
			m.closed = !m.closed
			if m.closed {
				at(first.now().Add(11 * time.Hour))
				check(itself, "the window closes")
				break
			}
			what := ""
			if v := m.version(); v != "" && rnd.IntN(3) == 0 {
				reject(v)
				what = ", " + v + " is rejected"
			}
			open(1 + rnd.IntN(3))
			host.Store(int32(rnd.IntN(3)))
			f.mu.Lock()
			run := f.opened
			f.mu.Unlock()
			if run != nil {
				run()
			}
			f.settle(t)
			check(itself, "daemon %d: the window opens, the Git host is in the state %d%s", i, host.Load(), what)
		case 14:
			if v := m.version(); v != "" {
				reject(v)
				check(itself, "%s is rejected", v)
			}
		case 15:
			v, turn, what := held(f)
			in := m.of.repo
			names := []string{"each tag", "each tag", "only v1", "only branches", "no filters", "a pin"}
			m.plan = names[rnd.IntN(len(names))]
			b := first.b
			if rnd.IntN(3) == 0 {
				m.of.repo = 1 - m.of.repo
			}
			b.Forgejo = &config.RepoConfig{URL: urls[m.of.repo], Branch: repo.branch}
			b.Webhook = &config.WebhookConfig{SecretKey: "s"}
			modelPlans[m.plan].change(&b)
			register(b)
			if !m.chooses() {
				m.chosen = "" // the next write of the status takes it out
			} else if v != "" && in == m.of.repo && slices.Contains(modelPlans[m.plan].letsIn, v) {
				choose(v) // the filters that let it in may be the new ones
			}
			turn()
			f.poll(t)
			check(itself, "daemon %d: the plan has %s and the repository %d%s", i, m.plan, m.of.repo, what)
		case 16, 17:
			host.Store(int32(rnd.IntN(3)))
			f.poll(t)
			check(itself, "daemon %d: the Git host is in the state %d", i, host.Load())
		case 18:
			// A daemon without the servers writes its choice after the other one had a push.
			v, later := tag(), tag()
			if v == "" {
				break
			}
			choose(v)
			store.failLoad.Store(true)
			waitTried(t, f.Schedule("b", &WebhookEvent{Event: "push", Tag: v}))
			f.settle(t)
			store.failLoad.Store(false)
			at(first.now().Add(time.Minute))
			choose(later)
			both[1-i].push(t, later)
			f.poll(t)
			check(itself, "daemon %d: push %s without servers, then push %s of the other daemon", i, v, later)
		case 19:
			// A sync request of a process that is gone, and what comes before its run.
			if m.paused {
				break
			}
			m.request, m.since = true, false
			first.norca.mu.Lock()
			first.norca.applies = nil
			first.norca.mu.Unlock()
			f.hold()
			ask(t, f.Reconciler, &f.b, RunRequest{Sync: fmt.Sprint(n)})
			at(first.now().Add(time.Second))
			end(f, true)
			// After a failure that may pass, a request that a new process finds waits for
			// the time of the retry.
			waits := first.status(t).NextRetry.After(first.now())
			what := "a poll"
			if v := tag(); v != "" && rnd.IntN(2) == 0 {
				what = "a push of " + v
				choose(v)
				f.push(t, v)
			} else {
				f.poll(t)
			}
			if got := first.applied()[seen:]; host.Load() == 0 && !waits && !slices.Contains(got, m.synced()) {
				t.Fatalf("%s after a sync request applied %q\n%q\n%+v", what, got, log, first.status(t))
			}
			check(itself, "daemon %d: sync request, killed, then %s", i, what)
		}
	}

	// Nothing stands in the way any more, so the version that counts is there.
	first.norca.mu.Lock()
	first.norca.applies = nil
	first.norca.mu.Unlock()
	host.Store(0)
	open(7)
	resume := func() {
		m.paused = false
		if _, err := first.SetPaused(t.Context(), "b", false, ""); err != nil {
			t.Fatal(err)
		}
	}
	m.closed = false
	if m.paused {
		resume()
	}
	due := m.due
	ran := len(first.applied())
	first.poll(t)
	first.poll(t) // the first one may have run a sync request
	check(itself, "the end")
	st := first.status(t)
	if st.SyncRequestPending != "" {
		t.Fatalf("the sync request is not served\n%q\n%+v", log, st)
	}
	if want := m.version(); due != itself && want != "" && (due == askedByPerson || !m.isRejected(want)) && len(first.applied()) == ran {
		t.Fatalf("a run that somebody started is lost\n%q\n%+v", log, st)
	}

	// A version that the servers refused waits for this.
	resume()
	first.poll(t)
	check(itself, "the resume")
	st = first.status(t)
	switch want := m.version(); {
	case want == "" && !strings.HasPrefix(st.LastPollError, waitsPrefix):
		t.Fatalf("the status does not say what the binding waits for\n%q\n%+v", log, st)
	case want != "" && !m.isRejected(want) && (repo.name(st.LastGoodCommit) != want || st.Phase != PhaseInSync):
		t.Fatalf("ends at %s (%s), want %s\n%q\n%+v", repo.name(st.LastGoodCommit), st.Phase, want, log, st)
	case want != "" && !m.isRejected(want) && m.of.value > 0:
		asked := first.norca.asked()
		if got := string(asked[len(asked)-1].ValuesJSON); got != fmt.Sprintf(`{"count":%d}`, m.of.value) {
			t.Fatalf("the last run has the values %s, want %d\n%q\n%+v", got, m.of.value, log, st)
		}
	}
	for _, f := range both {
		f.Close()
	}
}
