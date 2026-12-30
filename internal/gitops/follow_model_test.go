// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// followModel is what a person expects of a binding: which version may run by itself
// after all that happened. It knows nothing of the status.
type followModel struct {
	plan     string
	chosen   string // the tag of the last push that counts, "" for the branch of the plan
	paused   bool
	closed   bool   // the change window
	rejected string // the version whose deployment a person rejected
}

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
	case m.plan == "only v1" && m.chosen != "v1":
		return ""
	}
	return m.chosen
}

// may tells whether a version may be applied now. byHand: a person asked for the run.
func (m *followModel) may(version string, byHand bool) bool {
	return version == m.version() && !m.paused && (byHand || (!m.closed && version != m.rejected))
}

// A binding runs by itself only what the present plan and its filters let in, or what
// a person asked for. Random sequences of pushes, polls, syncs, pauses, rejections,
// failures, windows and changes of the plan, in two daemons that are stopped and
// killed, never apply anything else. At the end the right version runs.
func TestFollow_RandomSequences(t *testing.T) {
	repo := newReleaseRepo(t)
	for seed := range uint64(40) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			followSequence(t, repo, rand.New(rand.NewPCG(seed, 7)))
		})
	}
}

func followSequence(t *testing.T, repo *releaseRepo, rnd *rand.Rand) {
	t.Helper()
	open := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC) // a Wednesday
	first := newFollowerOf(t, repo)
	first.b.Policy.Window = "Mon-Fri 07:00-19:00 UTC"
	first.RegisterBinding(first.b)
	second := &follower{repo: repo, b: first.b, norca: first.norca, store: first.store, clock: first.now()}
	second.start(t)
	both := []*follower{first, second}
	store := first.store

	m := &followModel{plan: "each tag"}
	var log []string
	seen := 0
	check := func(byHand bool, op string, args ...any) {
		t.Helper()
		log = append(log, fmt.Sprintf(op, args...))
		applied := first.applied()
		for _, got := range applied[seen:] {
			if !m.may(got, byHand) {
				t.Fatalf("%q applied %s\n%q\nthe model %+v\nthe status %+v", log[len(log)-1], got, log, *m, first.status(t))
			}
		}
		// The rejection ends with a run that a person asked for, and with the run of
		// another version, also one that only plans.
		if (len(applied) > seen || m.version() != m.rejected) && first.status(t).RejectedCommit == "" {
			m.rejected = ""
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
		f.armStoredWindows(t.Context(), []string{"b"})
		f.settle(t)
	}
	at := func(clock time.Time) {
		for _, f := range both {
			f.at(clock)
		}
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
			m.chosen = tag
		}
	}

	for range 30 {
		i := rnd.IntN(2)
		f := both[i]
		switch op := rnd.IntN(16); op {
		case 0, 1, 2:
			if v := tag(); v != "" {
				choose(v)
				f.push(t, v)
				check(false, "daemon %d: push %s", i, v)
			}
		case 3, 4:
			f.poll(t)
			check(false, "daemon %d: poll", i)
		case 5:
			if !m.paused {
				m.chosen = ""
			}
			f.sync(t)
			check(true, "daemon %d: sync", i)
		case 6:
			m.paused = true
			if _, err := f.SetPaused(t.Context(), "b", true, "x"); err != nil {
				t.Fatal(err)
			}
			check(false, "daemon %d: pause", i)
		case 7:
			m.paused = false
			if _, err := f.SetPaused(t.Context(), "b", false, ""); err != nil {
				t.Fatal(err)
			}
			check(false, "daemon %d: resume", i)
		case 8:
			killed := rnd.IntN(2) == 0
			end(f, killed)
			check(false, "daemon %d: new process, killed %t", i, killed)
		case 9:
			// Killed after the push was accepted, and before its run.
			if v := tag(); v != "" {
				choose(v)
				f.debounce = time.Hour
				waitTried(t, f.Schedule("b", &WebhookEvent{Event: "push", Tag: v}))
				end(f, true)
				check(false, "daemon %d: push %s, killed before its run", i, v)
			}
		case 10:
			// The servers never heard of this push.
			if v := tag(); v != "" {
				f.debounce = time.Hour
				store.failSave.Store(true)
				waitTried(t, f.Schedule("b", &WebhookEvent{Event: "push", Tag: v}))
				end(f, true)
				check(false, "daemon %d: push %s without servers, killed", i, v)
			}
		case 11:
			f.ScheduleFollowed("b")
			f.settle(t)
			check(true, "daemon %d: changed spec", i)
		case 12:
			first.norca.mu.Lock()
			first.norca.applies = append(first.norca.applies, []fakeAnswer{{status: http.StatusBadRequest, body: "refused"},
				{status: http.StatusServiceUnavailable, body: "no leader"}}[rnd.IntN(2)])
			first.norca.mu.Unlock()
			check(false, "the next apply fails")
		case 13:
			m.closed = !m.closed
			if m.closed {
				at(first.now().Add(11 * time.Hour))
				check(false, "the window closes")
				break
			}
			at(open.AddDate(0, 0, rnd.IntN(3)))
			f.mu.Lock()
			run := f.opened
			f.mu.Unlock()
			if run != nil {
				run()
			}
			f.settle(t)
			check(false, "daemon %d: the window opens", i)
		case 14:
			v := m.version()
			commit := map[string]string{"v1": repo.v1, "v2": repo.v2, branchHead: repo.head}[v]
			if v == "" {
				break
			}
			m.rejected = v
			if _, err := store.Change(t.Context(), &f.b, func(st *BindingStatus) { rejects(st, commit, reasonRejected) }); err != nil {
				t.Fatal(err)
			}
			check(false, "%s is rejected", v)
		case 15:
			names := []string{"each tag", "each tag", "only v1", "only branches", "no filters", "a pin"}
			m.plan = names[rnd.IntN(len(names))]
			b := first.b
			b.Forgejo = &config.RepoConfig{URL: b.Forgejo.URL, Branch: repo.branch}
			b.Webhook = &config.WebhookConfig{SecretKey: "s"}
			modelPlans[m.plan].change(&b)
			for _, d := range both {
				d.b = b
				d.RegisterBinding(b)
			}
			if !m.chooses() {
				m.chosen = "" // the next write of the status takes it out
			}
			f.poll(t)
			check(false, "daemon %d: the plan has %s", i, m.plan)
		}
	}

	// Nothing stands in the way any more, so the version that counts is there.
	first.norca.mu.Lock()
	first.norca.applies = nil
	first.norca.mu.Unlock()
	at(open.AddDate(0, 0, 7))
	m.closed, m.paused = false, false
	if _, err := first.SetPaused(t.Context(), "b", false, ""); err != nil {
		t.Fatal(err)
	}
	first.poll(t)
	check(false, "the end")
	st := first.status(t)
	switch want := m.version(); {
	case want == "" && !strings.HasPrefix(st.LastPollError, waitsPrefix):
		t.Fatalf("the status does not say what the binding waits for\n%q\n%+v", log, st)
	case want != "" && want != m.rejected && (repo.name(st.LastGoodCommit) != want || st.Phase != PhaseInSync):
		t.Fatalf("ends at %s (%s), want %s\n%q\n%+v", repo.name(st.LastGoodCommit), st.Phase, want, log, st)
	}
	for _, f := range both {
		f.Close()
	}
}
