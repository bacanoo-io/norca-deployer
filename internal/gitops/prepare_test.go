// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// signedFixture is a reconciler over a repository whose commits are verified:
// r.signed applies, r.unsigned fails the run at the fetch.
func signedFixture(t *testing.T, debounce time.Duration) (*Reconciler, *signedRepo, config.GitOpsBinding, string) {
	t.Helper()
	release, key := newKey(t, "release")
	stranger, _ := newKey(t, "stranger")
	repo := newSignedRepo(t, release, stranger)
	branch := branchOf(t, repo.dir)

	rec := NewReconciler(NewRingLogger(50), &fakeNorca{}, debounce)
	t.Cleanup(rec.Close)
	b := config.GitOpsBinding{Name: "b", Namespace: "production",
		Forgejo: &config.RepoConfig{URL: "file://" + filepath.ToSlash(repo.dir), Branch: branch},
		Verify:  &config.VerifyConfig{PublicKeys: []string{key}}}
	rec.RegisterBinding(b)
	return rec, repo, b, branch
}

func TestPreparer_NotificationsPerRun(t *testing.T) {
	own, perRun := &receiver{}, &receiver{}
	ownSrv, runSrv := httptest.NewServer(own), httptest.NewServer(perRun)
	t.Cleanup(ownSrv.Close)
	t.Cleanup(runSrv.Close)

	rec, repo, _, branch := signedFixture(t, time.Millisecond)
	shared := newNotifier([]config.GitOpsNotification{{Name: "own", URL: ownSrv.URL}}, nil, nil)
	rec.SetNotifier(shared)
	rec.SetPreparer(func(_ context.Context, b config.GitOpsBinding) (*RunSetup, error) {
		return &RunSetup{Binding: b, Notifications: []config.GitOpsNotification{{Name: "run", URL: runSrv.URL}}}, nil
	})

	err := rec.ReconcileBinding(t.Context(), "b", TriggerManual, &WebhookEvent{Branch: branch, CommitSHA: repo.unsigned})
	if err == nil {
		t.Fatal("the unsigned commit did not fail the run")
	}
	shared.Wait(t.Context())

	if got := len(perRun.received()); got != 1 {
		t.Fatalf("the notification of the run got %d events, want 1", got)
	}
	if got := len(own.received()); got != 0 {
		t.Fatalf("the notifier of the reconciler got %d events, want 0", got)
	}
}

// Without Notifications in the setup the notifier of the reconciler gets the
// events.
func TestPreparer_NilNotificationsKeepTheNotifier(t *testing.T) {
	own := &receiver{}
	ownSrv := httptest.NewServer(own)
	t.Cleanup(ownSrv.Close)

	rec, repo, _, branch := signedFixture(t, time.Millisecond)
	shared := newNotifier([]config.GitOpsNotification{{Name: "own", URL: ownSrv.URL}}, nil, nil)
	rec.SetNotifier(shared)
	rec.SetPreparer(func(_ context.Context, b config.GitOpsBinding) (*RunSetup, error) {
		return &RunSetup{Binding: b}, nil
	})

	_ = rec.ReconcileBinding(t.Context(), "b", TriggerManual, &WebhookEvent{Branch: branch, CommitSHA: repo.unsigned})
	shared.Wait(t.Context())
	if got := len(own.received()); got != 1 {
		t.Fatalf("the notifier of the reconciler got %d events, want 1", got)
	}
}

func TestPreparer_UsedForRunAndPoll(t *testing.T) {
	rec, repo, _, branch := signedFixture(t, time.Hour)
	stacks := &fakeNorca{}
	var calls atomic.Int32
	rec.SetPreparer(func(_ context.Context, b config.GitOpsBinding) (*RunSetup, error) {
		calls.Add(1)
		return &RunSetup{Binding: b, Client: stacks}, nil
	})
	ctx := t.Context()

	if err := rec.ReconcileBinding(ctx, "b", TriggerManual, &WebhookEvent{Branch: branch, CommitSHA: repo.signed}); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("the preparer ran %d times after the run, want 1", calls.Load())
	}
	if len(stacks.called()) == 0 {
		t.Fatal("the run sent no request to the client of the setup")
	}
	// The image-update markers too go with the client of the setup: the
	// client of the reconciler gets nothing of the run.
	if calls := rec.apiClient().(*fakeNorca).called(); len(calls) != 0 {
		t.Fatalf("the run sent %q to the client of the reconciler", calls)
	}
	if !slices.ContainsFunc(stacks.called(), func(c string) bool { return strings.Contains(c, "/v1/var/") }) {
		t.Fatalf("the image updates were not read with the client of the setup: %q", stacks.called())
	}
	st, err := rec.Status(ctx, "b")
	if err != nil || st.LastGoodCommit != repo.signed {
		t.Fatalf("status %+v, %v", st, err)
	}

	rec.PollOnce(ctx, "b")
	if calls.Load() != 2 {
		t.Fatalf("the preparer ran %d times after the poll, want 2", calls.Load())
	}
	st, err = rec.Status(ctx, "b")
	if err != nil || st.LastPoll.IsZero() || st.LastPollError != "" {
		t.Fatalf("status after the poll %+v, %v", st, err)
	}
}

func TestPreparer_ErrorFailsRun(t *testing.T) {
	rec, repo, _, branch := signedFixture(t, time.Hour)
	rec.SetPreparer(func(context.Context, config.GitOpsBinding) (*RunSetup, error) {
		return nil, errors.New("no token for stack x")
	})
	ctx := t.Context()

	err := rec.ReconcileBinding(ctx, "b", TriggerManual, &WebhookEvent{Branch: branch, CommitSHA: repo.signed})
	if err == nil {
		t.Fatal("the run did not fail")
	}
	st, serr := rec.Status(ctx, "b")
	if serr != nil {
		t.Fatal(serr)
	}
	// The run did not come to its commit: it is tried again.
	if st.Phase != PhaseFailed || st.LastError != "no token for stack x" || !st.Retryable || st.LastFailedCommit != "" {
		t.Fatalf("status %+v", st)
	}

	// A poll records the error and schedules nothing.
	rec.PollOnce(ctx, "b")
	st, _ = rec.Status(ctx, "b")
	if st.LastPollError != "no token for stack x" {
		t.Fatalf("poll error %q", st.LastPollError)
	}
}

// A preparer error marked Degraded (norca-gitops: a stack binding without a
// token) makes the binding Degraded at the first failure, with the text of
// the error and no retry: neither a retry nor a new commit ends it, only a
// change of the binding.
func TestPreparer_DegradedError(t *testing.T) {
	rec, repo, _, branch := signedFixture(t, time.Hour)
	rc := &receiver{}
	srv := httptest.NewServer(rc)
	t.Cleanup(srv.Close)
	notifier := newNotifier([]config.GitOpsNotification{{Name: "chat", URL: srv.URL, Events: []string{config.NotifyDegraded}}}, nil, nil)
	rec.SetNotifier(notifier)
	rec.SetPreparer(func(context.Context, config.GitOpsBinding) (*RunSetup, error) {
		return nil, Degraded(errors.New("no token for stack x"))
	})
	ctx := t.Context()

	err := rec.ReconcileBinding(ctx, "b", TriggerManual, &WebhookEvent{Branch: branch, CommitSHA: repo.signed})
	if !errors.Is(err, ErrDegraded) {
		t.Fatalf("the run ended with %v, want ErrDegraded", err)
	}
	st, serr := rec.Status(ctx, "b")
	if serr != nil {
		t.Fatal(serr)
	}
	if st.Phase != PhaseDegraded || st.LastError != "no token for stack x" || st.Retryable || !st.NextRetry.IsZero() || st.ConsecutiveFailures != 1 {
		t.Fatalf("status %+v", st)
	}
	notifier.Wait(ctx)
	if got := rc.received(); len(got) != 1 || !strings.Contains(got[0], "the binding is Degraded: it does not run until it is changed") {
		t.Fatalf("notifications %q", got)
	}
}

func TestUnregisterBinding_CancelsPending(t *testing.T) {
	debounce := 30 * time.Millisecond
	rec, _, _, _ := signedFixture(t, debounce)
	var calls atomic.Int32
	rec.SetPreparer(func(_ context.Context, b config.GitOpsBinding) (*RunSetup, error) {
		calls.Add(1)
		return &RunSetup{Binding: b}, nil
	})

	rec.Schedule("b", &WebhookEvent{})
	rec.UnregisterBinding("b")
	rec.UnregisterBinding("never-registered")
	time.Sleep(5 * debounce)

	if calls.Load() != 0 {
		t.Fatalf("a run started after UnregisterBinding (%d preparer calls)", calls.Load())
	}
	if _, err := rec.Status(t.Context(), "b"); err == nil {
		t.Fatal("the binding is still registered")
	}
}

func TestUnregisterBinding_CancelsRunning(t *testing.T) {
	rec, _, _, _ := signedFixture(t, time.Millisecond)
	started, ended := make(chan struct{}), make(chan error, 1)
	rec.SetPreparer(func(ctx context.Context, b config.GitOpsBinding) (*RunSetup, error) {
		close(started)
		<-ctx.Done()
		ended <- ctx.Err()
		return nil, ctx.Err()
	})

	rec.Schedule("b", &WebhookEvent{})
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the run did not start")
	}
	if !rec.Running("b") {
		t.Fatal("the binding does not run")
	}
	rec.UnregisterBinding("b")

	select {
	case err := <-ended:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the run ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the running run was not cancelled")
	}
}

func TestPollAll(t *testing.T) {
	rec, _, b, _ := signedFixture(t, time.Hour)
	second := b
	second.Name = "b2"
	rec.RegisterBinding(second)
	var calls atomic.Int32
	rec.SetPreparer(func(_ context.Context, b config.GitOpsBinding) (*RunSetup, error) {
		calls.Add(1)
		return &RunSetup{Binding: b}, nil
	})

	rec.PollAll(t.Context())

	if calls.Load() != 2 {
		t.Fatalf("%d bindings polled, want 2", calls.Load())
	}
	for _, name := range []string{"b", "b2"} {
		st, err := rec.Status(t.Context(), name)
		if err != nil || st.LastPoll.IsZero() || st.LastPollError != "" {
			t.Fatalf("status of %s: %+v, %v", name, st, err)
		}
	}
}

// countingStore counts the writes of statuses.
type countingStore struct {
	StatusStore
	saves atomic.Int32
}

func (c *countingStore) Change(ctx context.Context, b *config.GitOpsBinding, change func(*BindingStatus)) (*BindingStatus, error) {
	c.saves.Add(1)
	return c.StatusStore.Change(ctx, b, change)
}

// The wait of UnregisterBinding ends after the cancelled run has ended, and
// that run writes no status and sends no notification: the binding is gone.
func TestUnregisterBinding_WaitsForTheCancelledRun(t *testing.T) {
	rc := &receiver{}
	srv := httptest.NewServer(rc)
	t.Cleanup(srv.Close)

	rec, _, _, _ := signedFixture(t, time.Millisecond)
	store := &countingStore{StatusStore: &MemoryStore{}}
	rec.SetStore(store)
	notifier := newNotifier([]config.GitOpsNotification{{Name: "all", URL: srv.URL}}, nil, nil)
	rec.SetNotifier(notifier)

	var finished atomic.Bool
	started := make(chan struct{})
	rec.SetPreparer(func(ctx context.Context, b config.GitOpsBinding) (*RunSetup, error) {
		close(started)
		<-ctx.Done()
		// A run that is slow to wind down.
		time.Sleep(100 * time.Millisecond)
		finished.Store(true)
		return nil, ctx.Err()
	})

	rec.Schedule("b", &WebhookEvent{})
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the run did not start")
	}

	done := rec.UnregisterBinding("b")
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the wait did not end")
	}
	if !finished.Load() {
		t.Fatal("the wait ended before the cancelled run")
	}
	notifier.Wait(t.Context())
	if n := store.saves.Load(); n != 0 {
		t.Fatalf("the cancelled run wrote %d statuses", n)
	}
	if got := rc.received(); len(got) != 0 {
		t.Fatalf("the cancelled run notified: %v", got)
	}
	// Nothing runs: the wait of a binding that is gone ends at once.
	select {
	case <-rec.UnregisterBinding("b"):
	case <-time.After(time.Second):
		t.Fatal("the wait of an unknown binding did not end")
	}
}

// pollCounts counts the calls of a preparer by binding.
type pollCounts struct {
	mu sync.Mutex
	n  map[string]int
}

func (p *pollCounts) prepare(_ context.Context, b config.GitOpsBinding) (*RunSetup, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.n == nil {
		p.n = map[string]int{}
	}
	p.n[b.Name]++
	return &RunSetup{Binding: b}, nil
}

func (p *pollCounts) of(name string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.n[name]
}

// With SetLoopsOnRegister, a binding registered after StartPolling is
// polled; a new registration with another interval replaces its loops;
// UnregisterBinding stops them and its wait ends after they did.
func TestRegisterBinding_AfterStartPolling(t *testing.T) {
	rec, _, b, _ := signedFixture(t, time.Hour)
	counts := &pollCounts{}
	rec.SetPreparer(counts.prepare)
	rec.SetLoopsOnRegister(true)
	rec.StartPolling()

	late := b
	late.Name = "late"
	late.Policy = &config.GitOpsPolicy{PollInterval: "20ms", DriftInterval: config.GitOpsPollOff}
	rec.RegisterBinding(late)

	eventually(t, "two polls of the late binding", func() bool { return counts.of("late") >= 2 })

	// Another interval replaces the loop: no poll any more.
	late.Policy = &config.GitOpsPolicy{PollInterval: config.GitOpsPollOff, DriftInterval: config.GitOpsPollOff}
	rec.RegisterBinding(late)
	time.Sleep(100 * time.Millisecond)
	settled := counts.of("late")
	time.Sleep(100 * time.Millisecond)
	if got := counts.of("late"); got != settled {
		t.Fatalf("the replaced loop polled %d more times", got-settled)
	}

	late.Policy = &config.GitOpsPolicy{PollInterval: "20ms", DriftInterval: config.GitOpsPollOff}
	rec.RegisterBinding(late)
	eventually(t, "polls after the interval is back", func() bool { return counts.of("late") > settled })

	select {
	case <-rec.UnregisterBinding("late"):
	case <-time.After(10 * time.Second):
		t.Fatal("the wait did not end")
	}
	stopped := counts.of("late")
	time.Sleep(100 * time.Millisecond)
	if got := counts.of("late"); got != stopped {
		t.Fatalf("the loop polled %d more times after the wait", got-stopped)
	}
}

// Without SetLoopsOnRegister (the daemon and the workbook watcher), a
// binding registered again after StartPolling with other intervals keeps
// the loops it runs: only a restart changes the intervals, as a reload says.
func TestRegisterBinding_KeepsTheLoopsByDefault(t *testing.T) {
	rec, _, b, _ := signedFixture(t, time.Hour)
	counts := &pollCounts{}
	rec.SetPreparer(counts.prepare)
	b.Policy = &config.GitOpsPolicy{PollInterval: "20ms", DriftInterval: config.GitOpsPollOff}
	rec.RegisterBinding(b)
	rec.StartPolling()
	eventually(t, "two polls", func() bool { return counts.of("b") >= 2 })

	// A reload with the polls off: the loop of 20ms runs on.
	b.Policy = &config.GitOpsPolicy{PollInterval: config.GitOpsPollOff, DriftInterval: config.GitOpsPollOff}
	rec.RegisterBinding(b)
	registered := counts.of("b")
	eventually(t, "polls after the registration", func() bool { return counts.of("b") >= registered+2 })
}

// eventually waits until cond holds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The drift check of a binding reads its tree applier and its notification
// targets from the preparer, not from the reconciler (which has none).
func TestCheckDrift_UsesThePreparer(t *testing.T) {
	good := strings.Repeat("a", 40)
	newFixture := func(t *testing.T, preparer RunPreparer) (*Reconciler, *driftAPI) {
		api := &driftAPI{fakeNorca: &fakeNorca{}, releases: "[" +
			`{"Namespace":"production","Name":"cache","Spec":{"owner":{"kind":"stack","namespace":"production","name":"demo"}},"Status":{"revision":3}}]`,
			drift: map[string]string{"cache": `{"Drifted":true,"Resources":[{"type":"job","name":"cache","reason":"modified"}]}`}}
		rec := NewReconciler(NewRingLogger(50), api, time.Hour)
		t.Cleanup(rec.Close)
		store := &MemoryStore{}
		rec.SetStore(store)
		b := config.GitOpsBinding{Name: "tree", Namespace: "production", Tree: &config.GitOpsTree{},
			Policy:  &config.GitOpsPolicy{Mode: config.GitOpsModeApply, Heal: []string{"all"}},
			Forgejo: &config.RepoConfig{URL: "file:///nowhere", Branch: "main"}}
		rec.RegisterBinding(b)
		if err := store.Save(t.Context(), &b, &BindingStatus{Binding: "tree", Stacks: []StackOutcome{{Stack: "demo", Namespace: "production"}},
			LastGoodCommit: good, Phase: PhaseInSync}); err != nil {
			t.Fatal(err)
		}
		rec.SetPreparer(preparer)
		return rec, api
	}
	logOf := func(rec *Reconciler) string {
		var lines []string
		for _, e := range rec.logger.Tail(100, "tree") {
			lines = append(lines, e.Phase+" "+e.Details+" "+e.Error)
		}
		return strings.Join(lines, "\n")
	}

	t.Run("tree and notifications of the setup", func(t *testing.T) {
		own, perRun := &receiver{}, &receiver{}
		ownSrv, runSrv := httptest.NewServer(own), httptest.NewServer(perRun)
		t.Cleanup(ownSrv.Close)
		t.Cleanup(runSrv.Close)

		rec, _ := newFixture(t, func(_ context.Context, b config.GitOpsBinding) (*RunSetup, error) {
			return &RunSetup{Binding: b, Tree: treeDecider{}, Notifications: []config.GitOpsNotification{{Name: "run", URL: runSrv.URL}}}, nil
		})
		shared := newNotifier([]config.GitOpsNotification{{Name: "own", URL: ownSrv.URL}}, nil, nil)
		rec.SetNotifier(shared)

		rec.CheckDrift(t.Context(), "tree")
		shared.Wait(t.Context())

		if log := logOf(rec); !strings.Contains(log, "DRIFT Healing") {
			t.Fatalf("no heal was scheduled:\n%s", log)
		}
		if got := perRun.received(); len(got) != 1 || !strings.Contains(got[0], `"event":"drifted"`) {
			t.Fatalf("the target of the run got %v", got)
		}
		if got := own.received(); len(got) != 0 {
			t.Fatalf("the notifier of the reconciler got %v", got)
		}
	})

	t.Run("unregistered while the binding is prepared", func(t *testing.T) {
		rc := &receiver{}
		srv := httptest.NewServer(rc)
		t.Cleanup(srv.Close)

		ctx, cancel := context.WithCancelCause(t.Context())
		entered := make(chan struct{})
		rec, _ := newFixture(t, func(ctx context.Context, b config.GitOpsBinding) (*RunSetup, error) {
			close(entered)
			<-ctx.Done()
			return &RunSetup{Binding: b, Tree: treeDecider{}, Notifications: []config.GitOpsNotification{{Name: "run", URL: srv.URL}}}, nil
		})
		shared := newNotifier(nil, nil, nil)
		rec.SetNotifier(shared)

		done := make(chan struct{})
		go func() {
			defer close(done)
			rec.CheckDrift(ctx, "tree")
		}()
		<-entered
		cancel(errUnregistered)
		<-done
		shared.Wait(t.Context())

		if got := rc.received(); len(got) != 0 {
			t.Fatalf("notified after the unregistration: %v", got)
		}
		if log := logOf(rec); strings.Contains(log, "Drifted") || strings.Contains(log, "Healing") {
			t.Fatalf("log after the unregistration:\n%s", log)
		}
	})

	t.Run("preparer error", func(t *testing.T) {
		rc := &receiver{}
		srv := httptest.NewServer(rc)
		t.Cleanup(srv.Close)

		rec, _ := newFixture(t, func(context.Context, config.GitOpsBinding) (*RunSetup, error) {
			return nil, errors.New("no token for stack demo")
		})
		shared := newNotifier([]config.GitOpsNotification{{Name: "own", URL: srv.URL}}, nil, nil)
		rec.SetNotifier(shared)

		rec.CheckDrift(t.Context(), "tree")
		shared.Wait(t.Context())

		log := logOf(rec)
		if !strings.Contains(log, "WARN") || !strings.Contains(log, "no token for stack demo") || strings.Contains(log, "Healing") {
			t.Fatalf("log:\n%s", log)
		}
		if got := rc.received(); len(got) != 0 {
			t.Fatalf("notified: %v", got)
		}
	})
}

// A run that cancel_on_shutdown stops at the shutdown is cancelled with the
// client the preparer returns, not with the client of the reconciler.
func TestCancelOnShutdown_UsesThePreparedClient(t *testing.T) {
	rec, _, b, _ := signedFixture(t, time.Millisecond)
	b.Policy = &config.GitOpsPolicy{CancelOnShutdown: true}
	rec.RegisterBinding(b)
	store := &MemoryStore{}
	rec.SetStore(store)
	if err := store.Save(t.Context(), &b, &BindingStatus{Binding: "b", Stack: "demo"}); err != nil {
		t.Fatal(err)
	}

	prepared := &fakeNorca{}
	var n atomic.Int32
	started := make(chan struct{})
	rec.SetPreparer(func(ctx context.Context, b config.GitOpsBinding) (*RunSetup, error) {
		if n.Add(1) == 1 {
			// The run under way.
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return &RunSetup{Binding: b, Client: prepared}, nil
	})

	rec.Schedule("b", &WebhookEvent{})
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the run did not start")
	}
	rec.Close()

	if len(prepared.called()) == 0 {
		t.Fatal("the prepared client was not asked for the operations to cancel")
	}
	if own := rec.apiClient().(*fakeNorca).called(); len(own) != 0 {
		t.Fatalf("the client of the reconciler was used: %v", own)
	}
}

// cancelsOnCall cancels the run of a binding the way UnregisterBinding does
// at its first request, and goes on without the cancellation.
type cancelsOnCall struct {
	APIClient
	once   sync.Once
	cancel context.CancelCauseFunc
}

func (c *cancelsOnCall) API(ctx context.Context, method, path string, body []byte) (int, string, error) {
	c.once.Do(func() { c.cancel(errUnregistered) })
	return c.APIClient.API(context.WithoutCancel(ctx), method, path, body)
}

// A run that ends well after its binding was unregistered says nothing: no
// applied event.
func TestReconcileBinding_UnregisteredRunDoesNotNotify(t *testing.T) {
	rc := &receiver{}
	srv := httptest.NewServer(rc)
	t.Cleanup(srv.Close)

	rec, repo, _, branch := signedFixture(t, time.Hour)
	shared := newNotifier([]config.GitOpsNotification{{Name: "all", URL: srv.URL}}, nil, nil)
	rec.SetNotifier(shared)
	ctx, cancel := context.WithCancelCause(t.Context())
	rec.SetClient(&cancelsOnCall{APIClient: &fakeNorca{}, cancel: cancel})

	err := rec.ReconcileBinding(ctx, "b", TriggerManual, &WebhookEvent{Branch: branch, CommitSHA: repo.signed})
	shared.Wait(t.Context())

	var log []string
	for _, e := range rec.logger.Tail(100, "b") {
		log = append(log, e.Phase+" "+e.Details+" "+e.Error)
	}
	if err != nil || !strings.Contains(strings.Join(log, "\n"), "SUCCESS") {
		t.Fatalf("the run did not end well: %v\n%s", err, strings.Join(log, "\n"))
	}
	if got := rc.received(); len(got) != 0 {
		t.Fatalf("notified: %v", got)
	}
}

// Loops replaced by another interval are waited for by UnregisterBinding,
// and they write no status when they are cancelled.
func TestRegisterBinding_ReplacedLoopsAreWaitedFor(t *testing.T) {
	rec, _, b, _ := signedFixture(t, time.Hour)
	<-rec.UnregisterBinding("b")
	store := &countingStore{StatusStore: &MemoryStore{}}
	rec.SetStore(store)
	var entered, left atomic.Int32
	rec.SetPreparer(func(ctx context.Context, _ config.GitOpsBinding) (*RunSetup, error) {
		entered.Add(1)
		<-ctx.Done()
		// A poll that is slow to wind down.
		time.Sleep(100 * time.Millisecond)
		left.Add(1)
		return nil, ctx.Err()
	})
	rec.SetLoopsOnRegister(true)
	rec.StartPolling()

	late := b
	late.Name = "late"
	late.Policy = &config.GitOpsPolicy{PollInterval: "20ms", DriftInterval: config.GitOpsPollOff}
	rec.RegisterBinding(late)
	eventually(t, "the first poll", func() bool { return entered.Load() >= 1 })

	late.Policy = &config.GitOpsPolicy{PollInterval: "30ms", DriftInterval: config.GitOpsPollOff}
	rec.RegisterBinding(late)
	select {
	case <-rec.UnregisterBinding("late"):
	case <-time.After(10 * time.Second):
		t.Fatal("the wait did not end")
	}

	if e, l := entered.Load(), left.Load(); e != l {
		t.Fatalf("the wait ended with %d of %d polls still running", e-l, e)
	}
	if n := store.saves.Load(); n != 0 {
		t.Fatalf("the cancelled loops wrote %d statuses", n)
	}
}

// errLeaseGone is the error of the fence of an instance that lost its lease, as
// norca-gitops returns it.
var errLeaseGone = fmt.Errorf("%w: the lease is gone", ErrNotLeader)

// fencedClient refuses every request that is not a GET with the error of a
// lost lease, as the fence of norca-gitops does after a failover.
type fencedClient struct{ APIClient }

func (c fencedClient) API(ctx context.Context, method, path string, body []byte) (int, string, error) {
	if method != http.MethodGet {
		return 0, "", errLeaseGone
	}

	return c.APIClient.API(ctx, method, path, body)
}

// notifiedFixture is signedFixture with a store that counts its writes and a
// notifier of every event.
func notifiedFixture(t *testing.T, debounce time.Duration) (*Reconciler, *signedRepo, string, *countingStore, *Notifier, *receiver) {
	t.Helper()

	rc := &receiver{}
	srv := httptest.NewServer(rc)
	t.Cleanup(srv.Close)

	rec, repo, _, branch := signedFixture(t, debounce)
	store := &countingStore{StatusStore: &MemoryStore{}}
	rec.SetStore(store)
	notifier := newNotifier([]config.GitOpsNotification{{Name: "all", URL: srv.URL}}, nil, nil)
	rec.SetNotifier(notifier)

	return rec, repo, branch, store, notifier, rc
}

// A run refused by the fence of an instance that no longer leads (the
// preparer's, or the client's on the first change) writes no failed status
// and sends no failed or degraded notification: the run is not a failure of
// the binding, the new leader runs it.
func TestReconcileBinding_NotLeaderIsNoFailure(t *testing.T) {
	t.Run("preparer", func(t *testing.T) {
		rec, repo, branch, store, notifier, rc := notifiedFixture(t, time.Hour)
		rec.SetPreparer(func(context.Context, config.GitOpsBinding) (*RunSetup, error) { return nil, errLeaseGone })

		err := rec.ReconcileBinding(t.Context(), "b", TriggerManual, &WebhookEvent{Branch: branch, CommitSHA: repo.signed})
		notifier.Wait(t.Context())

		if !errors.Is(err, ErrNotLeader) {
			t.Fatalf("the run ended with %v, want ErrNotLeader", err)
		}
		if n := store.saves.Load(); n != 0 {
			t.Fatalf("the refused run wrote %d statuses", n)
		}
		if got := rc.received(); len(got) != 0 {
			t.Fatalf("the refused run notified: %v", got)
		}
	})

	t.Run("client", func(t *testing.T) {
		rec, repo, branch, store, notifier, rc := notifiedFixture(t, time.Hour)
		rec.SetPreparer(func(_ context.Context, b config.GitOpsBinding) (*RunSetup, error) {
			return &RunSetup{Binding: b, Client: fencedClient{&fakeNorca{}}}, nil
		})

		err := rec.ReconcileBinding(t.Context(), "b", TriggerManual, &WebhookEvent{Branch: branch, CommitSHA: repo.signed})
		notifier.Wait(t.Context())

		if !errors.Is(err, ErrNotLeader) {
			t.Fatalf("the run ended with %v, want ErrNotLeader", err)
		}
		st, serr := rec.Status(t.Context(), "b")
		if serr != nil {
			t.Fatal(serr)
		}
		if st.Phase == PhaseFailed || st.Phase == PhaseDegraded || st.ConsecutiveFailures != 0 || st.LastError != "" {
			t.Fatalf("the refused run recorded a failure: %+v (%d writes)", st, store.saves.Load())
		}
		if got := rc.received(); len(got) != 0 {
			t.Fatalf("the refused run notified: %v", got)
		}
	})

	t.Run("heal", func(t *testing.T) {
		rec, repo, branch, store, notifier, rc := notifiedFixture(t, time.Hour)
		rec.SetPreparer(func(context.Context, config.GitOpsBinding) (*RunSetup, error) { return nil, errLeaseGone })

		err := rec.ReconcileBinding(t.Context(), "b", triggerHeal, &WebhookEvent{Branch: branch, CommitSHA: repo.signed})
		notifier.Wait(t.Context())

		if !errors.Is(err, ErrNotLeader) {
			t.Fatalf("the heal ended with %v, want ErrNotLeader", err)
		}
		st, serr := rec.Status(t.Context(), "b")
		if serr != nil {
			t.Fatal(serr)
		}
		if st.LastError != "" {
			t.Fatalf("the refused heal recorded a failure: %+v (%d writes)", st, store.saves.Load())
		}
		if got := rc.received(); len(got) != 0 {
			t.Fatalf("the refused heal notified: %v", got)
		}
	})
}

// A run that Close cancels (the shutdown of the daemon or the watcher, the
// end of a term of norca-gitops) writes no failed status and sends no
// notification: the shutdown is no failure of the binding.
func TestClose_CancelledRunIsNoFailure(t *testing.T) {
	rec, _, _, store, notifier, rc := notifiedFixture(t, time.Millisecond)
	started := make(chan struct{})
	rec.SetPreparer(func(ctx context.Context, b config.GitOpsBinding) (*RunSetup, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})

	rec.Schedule("b", &WebhookEvent{})
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the run did not start")
	}
	rec.Close()
	notifier.Wait(t.Context())

	if n := store.saves.Load(); n != 0 {
		t.Fatalf("the cancelled run wrote %d statuses", n)
	}
	if got := rc.received(); len(got) != 0 {
		t.Fatalf("the cancelled run notified: %v", got)
	}
}

// A heal that Close stops leaves the phase Applying it wrote at its start
// (a stopped heal writes nothing more). The next process takes it for an
// interrupted run: its poll at the same head, the good commit, runs the
// binding again, and the phase is no longer Applying.
func TestPollOnce_RerunsAnInterruptedRun(t *testing.T) {
	rec, repo, b, _ := signedFixture(t, time.Millisecond)
	// The head of the branch is the good commit; the servers evaluate stacks
	// in a process of their own, so it runs without a signature.
	b.Verify = nil
	rec.RegisterBinding(b)
	store := &MemoryStore{}
	rec.SetStore(store)
	if err := store.Save(t.Context(), &b, &BindingStatus{Binding: "b", Phase: PhaseInSync,
		LastSeenCommit: repo.other, LastGoodCommit: repo.other, LastAppliedCommit: repo.other}); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	rec.SetPreparer(func(ctx context.Context, b config.GitOpsBinding) (*RunSetup, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	rec.ScheduleTrigger("b", triggerHeal, &WebhookEvent{CommitSHA: repo.other})
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the heal did not start")
	}
	rec.Close()

	st, err := store.Load(t.Context(), &b)
	if err != nil || st.Phase != PhaseApplying {
		t.Fatalf("after the stopped heal: %+v, %v; want the phase Applying of its start", st, err)
	}

	// The next process, with the same status.
	next := NewReconciler(NewRingLogger(50), &fakeNorca{}, time.Millisecond)
	t.Cleanup(next.Close)
	next.SetStore(store)
	next.RegisterBinding(b)
	polled := time.Now()
	next.PollOnce(t.Context(), "b")

	eventually(t, "the interrupted run run again", func() bool {
		st, err := store.Load(t.Context(), &b)
		return err == nil && st.LastRun.After(polled) && !next.Running("b")
	})
	if st, _ := store.Load(t.Context(), &b); st.Phase != PhaseInSync || st.LastGoodCommit != repo.other || st.LastError != "" {
		t.Fatalf("after the rerun: %+v", st)
	}
}

// runsOf counts the runs the log of a reconciler has of the binding.
func runsOf(r *Reconciler, binding string) int {
	n := 0
	for _, e := range r.logger.Tail(1000, binding) {
		if e.Phase == "TRIGGER" && strings.HasPrefix(e.Details, "Reconciliation triggered") {
			n++
		}
	}
	return n
}

// A poll does not take the phase Applying of a run this process is running
// for an interrupted one.
func TestPollOnce_LeavesARunningRun(t *testing.T) {
	rec, repo, b, _ := signedFixture(t, time.Millisecond)
	b.Verify = nil
	rec.RegisterBinding(b)
	store := &MemoryStore{}
	rec.SetStore(store)
	if err := store.Save(t.Context(), &b, &BindingStatus{Binding: "b", Phase: PhaseInSync,
		LastSeenCommit: repo.other, LastGoodCommit: repo.other}); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	release := make(chan struct{})
	rec.SetPreparer(func(ctx context.Context, b config.GitOpsBinding) (*RunSetup, error) {
		if calls.Add(1) == 1 {
			<-release
		}
		return &RunSetup{Binding: b}, nil
	})
	rec.ScheduleTrigger("b", TriggerManual, &WebhookEvent{})
	eventually(t, "the run", func() bool { return calls.Load() == 1 })
	if err := store.Save(t.Context(), &b, &BindingStatus{Binding: "b", Phase: PhaseApplying,
		LastSeenCommit: repo.other, LastGoodCommit: repo.other}); err != nil {
		t.Fatal(err)
	}

	rec.PollOnce(t.Context(), "b")
	close(release)
	eventually(t, "the end of the run", func() bool { return !rec.Running("b") })
	time.Sleep(100 * time.Millisecond) // a second run would start meanwhile

	if n := runsOf(rec, "b"); n != 1 {
		t.Fatalf("%d runs, want 1: the poll took the running run for an interrupted one", n)
	}
}

// A binding whose webhook filters deployed a tag is polled on that tag, not
// on its branch: the poll catches up a lost push of what the binding
// deployed last, and never puts the head of the branch in place of the tag
// one poll interval after the tag's run (doc/errors.md 2.15).
func TestPoll_FollowsTheRefTheFiltersDeployed(t *testing.T) {
	rec, repo, b, _ := signedFixture(t, time.Hour)
	b.Webhook = &config.WebhookConfig{SecretKey: "s", Events: []string{"push"}, FilterTags: []string{"plain-*"}}
	rec.RegisterBinding(b)
	ctx := t.Context()

	if err := rec.ReconcileBinding(ctx, "b", triggerWebhook, &WebhookEvent{Event: "push", Tag: "plain-tag", CommitSHA: repo.signed}); err != nil {
		t.Fatal(err)
	}
	st, err := rec.Status(ctx, "b")
	if err != nil || st.LastGoodCommit != repo.signed {
		t.Fatalf("status %+v, %v", st, err)
	}

	// The branch is at another commit; the tag has not moved.
	rec.PollOnce(ctx, "b")
	st, _ = rec.Status(ctx, "b")
	if st.LastSeenCommit != repo.signed || st.LastPollError != "" {
		t.Fatalf("the poll read %s (the branch is at %s, the tag at %s), error %q", st.LastSeenCommit, repo.other, repo.signed, st.LastPollError)
	}
}
