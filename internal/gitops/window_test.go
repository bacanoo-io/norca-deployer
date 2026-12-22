// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/object"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// signedTreeRepo is a repository of files in one commit signed with a
// key; it returns its URL, branch, the armored key and the commit.
func signedTreeRepo(t *testing.T, files map[string]string) (url, branch, key, commit string) {
	t.Helper()
	signer, armored := newKey(t, "release")
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := wt.Add(name); err != nil {
			t.Fatal(err)
		}
	}
	h, err := wt.Commit("workbook", &git.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()},
		Signer: pgpSigner{signer},
	})
	if err != nil {
		t.Fatal(err)
	}
	return "file://" + filepath.ToSlash(dir), branchOf(t, dir), armored, h.String()
}

// treeCalls records what the tree applier was given.
type treeCalls struct {
	mu       sync.Mutex
	planOnly []bool
	files    []map[string][]byte
}

func (c *treeCalls) applier() TreeApplier {
	return treeApplierFunc(func(_ context.Context, b *config.GitOpsBinding, res *FetchResult, _ *Origin, _ APIClient, _ func(Event), _ *IsolationCheck) (*Result, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.planOnly = append(c.planOnly, b.PlanOnly())
		c.files = append(c.files, res.Files)
		outcome := OutcomeApplied
		if b.PlanOnly() {
			outcome = OutcomePlanned
		}
		return &Result{Outcome: outcome, Stack: "t", Commit: res.CommitSHA, Stacks: []StackOutcome{{Stack: "workbook-shared", Outcome: outcome}}}, nil
	})
}

func (c *treeCalls) modes() []bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]bool(nil), c.planOnly...)
}

func treeBinding(url, branch, key, window string) config.GitOpsBinding {
	return config.GitOpsBinding{Name: "t", Tree: &config.GitOpsTree{},
		Forgejo: &config.RepoConfig{URL: url, Branch: branch},
		Verify:  &config.VerifyConfig{PublicKeys: []string{key}},
		Policy:  &config.GitOpsPolicy{Mode: config.GitOpsModeApply, Window: window}}
}

// A freeze file at the root of the tree: the run only plans, says why, and
// the status records it; the file is not handed on.
func TestRunner_Freeze(t *testing.T) {
	url, branch, key, commit := signedTreeRepo(t, map[string]string{
		"workbook.hcl": "workbook {}",
		"freeze":       "\n  incident 4711: database failover  \nmore text\n",
	})
	calls := &treeCalls{}
	b := treeBinding(url, branch, key, "")
	var events []string
	runner := Runner{Client: &fakeNorca{}, Tree: calls.applier(), Report: func(e Event) { events = append(events, e.Details) }}

	res, err := runner.Run(t.Context(), &b, FetchOptionsFor(&b), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := calls.modes(); len(got) != 1 || !got[0] {
		t.Fatalf("plan-only %v", got)
	}
	if res.Frozen != "incident 4711: database failover" || res.Outcome != OutcomePlanned || b.PlanOnly() {
		t.Fatalf("result %+v, binding changed %v", res, b.PlanOnly())
	}
	if _, has := calls.files[0][FreezeFile]; has {
		t.Fatal("the freeze file was handed on")
	}
	if !strings.Contains(strings.Join(events, "\n"), "the workbook is frozen (freeze): incident 4711") {
		t.Fatalf("events %v", events)
	}

	st := &BindingStatus{}
	st.Succeeded(res, time.Now())
	if st.Frozen != res.Frozen || st.LastGoodCommit != commit || watchState(st, false) != WatchFrozen {
		t.Fatalf("status %+v", st)
	}
	if got := FreezeReason([]byte("  \n")); got != "no reason given" {
		t.Fatalf("empty reason %q", got)
	}
}

// Outside the change window a run only plans and a timer runs it when the
// window opens, then it applies; gitops sync applies at once; a restarted
// reconciler sets the timer again from the status.
func TestReconciler_ChangeWindow(t *testing.T) {
	url, branch, key, commit := signedTreeRepo(t, map[string]string{"workbook.hcl": "workbook {}"})
	calls := &treeCalls{}
	store := &MemoryStore{}

	// Wednesday 2026-12-02 03:00 UTC; the window opens at 07:00.
	now := time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	var armed []time.Duration
	var fire func()
	newRec := func() *Reconciler {
		r := NewReconciler(nil, &fakeNorca{}, time.Millisecond)
		r.SetStore(store)
		r.SetTreeApplier(calls.applier())
		r.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
		r.afterFunc = func(d time.Duration, f func()) *time.Timer {
			mu.Lock()
			defer mu.Unlock()
			armed, fire = append(armed, d), f
			return time.NewTimer(time.Hour)
		}
		r.RegisterBinding(treeBinding(url, branch, key, "Mon-Fri 07:00-19:00 UTC"))
		return r
	}
	r := newRec()
	t.Cleanup(r.Close)

	if err := r.ReconcileBinding(t.Context(), "t", triggerPoll, &WebhookEvent{Branch: branch, CommitSHA: commit}); err != nil {
		t.Fatal(err)
	}
	st, _ := r.Status(t.Context(), "t")
	opens := time.Date(2026, 12, 2, 7, 0, 0, 0, time.UTC)
	if got := calls.modes(); len(got) != 1 || !got[0] || !st.WindowWait.Equal(opens) || st.LastAppliedCommit != "" || watchState(st, false) != WatchWaiting {
		t.Fatalf("outside the window: modes %v, status %+v", got, st)
	}
	mu.Lock()
	if len(armed) != 1 || armed[0] != 4*time.Hour {
		t.Fatalf("timers %v", armed)
	}
	now = opens.Add(time.Minute)
	f := fire
	mu.Unlock()

	// The window opens: the timer's run applies.
	f()
	waitFor(t, func() bool { return len(calls.modes()) == 2 })
	waitFor(t, func() bool {
		st, _ := r.Status(t.Context(), "t")
		return st.LastAppliedCommit == commit
	})
	if got := calls.modes(); got[1] {
		t.Fatalf("the run at the opening planned only: %v", got)
	}
	if st, _ := r.Status(t.Context(), "t"); !st.WindowWait.IsZero() {
		t.Fatalf("still waiting %+v", st)
	}

	// Outside it again, gitops sync applies.
	mu.Lock()
	now = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC) // Saturday
	mu.Unlock()
	if err := r.ReconcileBinding(t.Context(), "t", TriggerManual, nil); err != nil {
		t.Fatal(err)
	}
	if got := calls.modes(); len(got) != 3 || got[2] {
		t.Fatalf("gitops sync planned only: %v", got)
	}

	// A waiting status arms the timer of a new reconciler.
	_ = store.Save(t.Context(), &config.GitOpsBinding{Name: "t"}, &BindingStatus{Binding: "t", WindowWait: time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)})
	r2 := newRec()
	t.Cleanup(r2.Close)
	r2.StartPolling()
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(armed) == 2 })
	mu.Lock()
	defer mu.Unlock()
	if armed[1] != 43*time.Hour {
		t.Fatalf("restored timer %v", armed[1])
	}
}

// A drift is not healed while the commit is frozen or the window is
// closed; the next drift check heals it when it may.
func TestReconciler_HealHeld(t *testing.T) {
	api := &driftAPI{fakeNorca: &fakeNorca{}, drift: map[string]string{
		"cache": `{"Drifted":true,"Resources":[{"type":"job","name":"cache","reason":"modified"}]}`,
	}}
	store := &MemoryStore{}
	r := NewReconciler(nil, api, time.Millisecond)
	r.SetStore(store)
	t.Cleanup(r.Close)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC) // Saturday
	var mu sync.Mutex
	r.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }

	gitSrv := newTarballServer(t)
	b := config.GitOpsBinding{Name: "h", Namespace: "production",
		Policy:  &config.GitOpsPolicy{Mode: config.GitOpsModeApply, Drift: config.GitOpsDriftHeal, Window: "Mon-Fri 07:00-19:00 UTC"},
		Verify:  &config.VerifyConfig{PublicKeys: []string{"key"}},
		Forgejo: &config.RepoConfig{URL: gitSrv + "/o/r.git"}}
	r.RegisterBinding(b)
	good := strings.Repeat("a", 40)
	_ = store.Save(t.Context(), &b, &BindingStatus{Binding: "h", Stack: "demo", LastGoodCommit: good, Frozen: "incident"})

	heals := func() int {
		n := 0
		for _, e := range r.logger.Tail(100, "h") {
			if e.Trigger == triggerHeal && e.Phase == "TRIGGER" {
				n++
			}
		}
		return n
	}

	// Frozen and outside the window: held.
	r.CheckDrift(t.Context(), "h")
	if st, _ := store.Load(t.Context(), &b); !st.HealPending || !st.LastHeal.IsZero() {
		t.Fatalf("frozen: %+v", st)
	}
	// The freeze ends; still outside the window: held, logged once.
	_ = store.Save(t.Context(), &b, func() *BindingStatus { st, _ := store.Load(t.Context(), &b); st.Frozen = ""; return st }())
	r.CheckDrift(t.Context(), "h")
	r.CheckDrift(t.Context(), "h")
	held := 0
	for _, e := range r.logger.Tail(100, "h") {
		if strings.Contains(e.Details, "Not healed now") {
			held++
		}
	}
	if held != 1 || heals() != 0 {
		t.Fatalf("held %d times, %d heals", held, heals())
	}

	// The window opens: the same drift is healed by the next check.
	mu.Lock()
	now = time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC) // Monday
	mu.Unlock()
	r.CheckDrift(t.Context(), "h")
	// The heal saves its status after the rollback, so the run has to end.
	waitFor(t, func() bool { return len(api.rolledBack()) == 1 && !r.active("h") })
	if st, _ := store.Load(t.Context(), &b); st.HealPending || st.LastHeal.IsZero() {
		t.Fatalf("after the heal: %+v", st)
	}
}
