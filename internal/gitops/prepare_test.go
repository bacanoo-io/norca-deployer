// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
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
	// Only the image-update Variables stay with the client of the reconciler.
	for _, call := range rec.apiClient().(*fakeNorca).called() {
		if !strings.Contains(call, "/v1/var/") {
			t.Fatalf("the run sent %q to the client of the reconciler", call)
		}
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
	if st.Phase != PhaseFailed || st.LastError != "no token for stack x" || st.Retryable {
		t.Fatalf("status %+v", st)
	}

	// A poll records the error and schedules nothing.
	rec.PollOnce(ctx, "b")
	st, _ = rec.Status(ctx, "b")
	if st.LastPollError != "no token for stack x" {
		t.Fatalf("poll error %q", st.LastPollError)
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
