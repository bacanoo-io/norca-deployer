// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The answers of GET /v1/rigger/info a check refuses or takes.
var (
	infoProcess  = infoOf(EvaluationProcess)
	infoInline   = infoOf("inline")
	infoNotFound = fakeAnswer{status: http.StatusNotFound, body: "404 page not found"}
	infoDenied   = fakeAnswer{status: http.StatusForbidden, body: "Permission denied"}
	infoNoAnswer = fakeAnswer{err: errors.New("dial tcp 10.0.0.1:4646: connection refused")}
)

// infoCall is the call of the check for the stacks of the tests.
const infoCall = "GET /v1/rigger/info"

// The servers are sent a stack no signature vouches for only when they
// report that they evaluate stacks in a process of their own; older servers
// (no such endpoint), another mode, and a failed question refuse it.
func TestIsolationCheck_Check(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		answer fakeAnswer
		want   []string
	}{
		"a process of their own": {answer: infoProcess},
		"older servers":          {answer: infoNotFound, want: []string{"region eu", "HTTP 404", "Norca before"}},
		"another mode":           {answer: infoInline, want: []string{"region eu", `mode "inline"`}},
		"no right to ask":        {answer: infoDenied, want: []string{"region eu", "HTTP 403", "Permission denied"}},
		"no answer":              {answer: infoNoAnswer, want: []string{"region eu", "connection refused"}},
		"an answer of nothing":   {answer: fakeAnswer{status: http.StatusOK, body: "{}"}, want: []string{"region eu", `mode ""`}},
		"an unreadable answer":   {answer: fakeAnswer{status: http.StatusOK, body: "<html>"}, want: []string{"region eu", "the answer"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := &fakeNorca{info: &tc.answer}
			err := (&IsolationCheck{}).Check(t.Context(), f, "production", "eu")

			if got := f.called(); len(got) != 1 || got[0] != infoCall+"?namespace=production&region=eu" {
				t.Fatalf("calls %v", got)
			}

			if tc.want == nil {
				if err != nil {
					t.Fatal(err)
				}

				return
			}

			if !errors.Is(err, ErrNeedsVerify) {
				t.Fatalf("got %v", err)
			}

			for _, want := range append(tc.want, "verify block", "process of their own") {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%q is not in: %v", want, err)
				}
			}
		})
	}
}

// A check asks the servers of a region once: every stack of a run, and
// every run of a runner, goes on the first answer.
func TestIsolationCheck_OncePerRegion(t *testing.T) {
	t.Parallel()

	f := &fakeNorca{}
	c := &IsolationCheck{}

	for _, at := range [][2]string{{"production", "eu"}, {"apps", "eu"}, {"production", "us"}, {"", ""}, {"apps", ""}} {
		if err := c.Check(t.Context(), f, at[0], at[1]); err != nil {
			t.Fatal(err)
		}
	}

	want := []string{infoCall + "?namespace=production&region=eu", infoCall + "?namespace=production&region=us", infoCall}
	if got := f.called(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls %v", got)
	}

	// A refusal holds for the region too.
	refused := &fakeNorca{info: &infoNotFound}
	c = &IsolationCheck{}

	for range 2 {
		if err := c.Check(t.Context(), refused, "production", "eu"); !errors.Is(err, ErrNeedsVerify) {
			t.Fatalf("got %v", err)
		}
	}

	if n := refused.count(infoCall); n != 1 {
		t.Fatalf("%d calls", n)
	}
}

// unsignedBinding is a binding of the stack of the fake cluster's tests in
// an archive, which has no signature, and no verify block.
func unsignedBinding(t *testing.T, mode string) *config.GitOpsBinding {
	t.Helper()

	return &config.GitOpsBinding{
		Name: "b", Namespace: "production", Region: "eu",
		Forgejo: &config.RepoConfig{URL: newTarballServer(t) + "/o/r.git", Branch: "main"},
		Policy:  &config.GitOpsPolicy{Mode: mode},
	}
}

// A run of a binding without verify keys sends its stack to apply, and
// sends it to plan when nobody started the run, only to servers that
// evaluate stacks in a process of their own (Rigger 4.6d-4); a plan run by
// hand needs no such servers.
func TestRun_UnverifiedStackGoesToIsolatedServersOnly(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		mode       string
		unattended bool
		answer     fakeAnswer
		// outcome is the outcome of the run; "" refuses it.
		outcome string
		asked   bool
	}{
		"apply, a process of their own":       {mode: config.GitOpsModeApply, answer: infoProcess, outcome: OutcomeApplied, asked: true},
		"apply, older servers":                {mode: config.GitOpsModeApply, answer: infoNotFound, asked: true},
		"apply, another mode":                 {mode: config.GitOpsModeApply, answer: infoInline, asked: true},
		"apply, no answer":                    {mode: config.GitOpsModeApply, answer: infoNoAnswer, asked: true},
		"apply unattended, older servers":     {mode: config.GitOpsModeApply, unattended: true, answer: infoNotFound, asked: true},
		"unattended plan, a process":          {mode: config.GitOpsModePlanOnly, unattended: true, answer: infoProcess, outcome: OutcomePlanned, asked: true},
		"unattended plan, older servers":      {mode: config.GitOpsModePlanOnly, unattended: true, answer: infoNotFound, asked: true},
		"unattended plan, another mode":       {mode: config.GitOpsModePlanOnly, unattended: true, answer: infoInline, asked: true},
		"unattended plan, no answer":          {mode: config.GitOpsModePlanOnly, unattended: true, answer: infoNoAnswer, asked: true},
		"a plan by hand, older servers":       {mode: config.GitOpsModePlanOnly, answer: infoNotFound, outcome: OutcomePlanned},
		"a plan by hand, another mode":        {mode: config.GitOpsModePlanOnly, answer: infoInline, outcome: OutcomePlanned},
		"the default mode, a process":         {answer: infoProcess, outcome: OutcomeApplied, asked: true},
		"the default mode, older servers":     {answer: infoNotFound, asked: true},
		"the default mode unattended, denied": {unattended: true, answer: infoDenied, asked: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := &fakeNorca{info: &tc.answer}
			b := unsignedBinding(t, tc.mode)
			r := &Runner{Client: f, Unattended: tc.unattended}

			res, err := r.Run(t.Context(), b, FetchOptionsFor(b), nil)

			if asked := f.count(infoCall); asked != map[bool]int{true: 1}[tc.asked] {
				t.Fatalf("asked %d times: %v", asked, f.called())
			}

			// The region of the binding is checked first; the stack is sent
			// after the servers were asked.
			if calls := f.called(); tc.asked && (calls[0] != regionsCall || calls[1] != infoCall+"?namespace=production&region=eu") {
				t.Fatalf("the servers were sent the stack before they were asked: %v", f.called())
			}

			if tc.outcome == "" {
				if !errors.Is(err, ErrNeedsVerify) || !strings.Contains(err.Error(), "gitops binding b") {
					t.Fatalf("got %v", err)
				}

				if n := f.count(planCall) + f.count(applyCall); n != 0 {
					t.Fatalf("the stack was sent: %v", f.called())
				}

				return
			}

			if err != nil || res.Outcome != tc.outcome {
				t.Fatalf("got %+v, %v", res, err)
			}
		})
	}
}

// A runner asks the servers once per region for all its runs: apply runs
// every binding of the plan with one runner. A binding that names no region
// is asked apart from one that names the servers' region.
func TestRun_AsksOncePerRegionForAllRuns(t *testing.T) {
	t.Parallel()

	f := &fakeNorca{}
	r := &Runner{Client: f}

	for _, region := range []string{"eu", "eu", ""} {
		b := unsignedBinding(t, config.GitOpsModeApply)
		b.Region = region

		if _, err := r.Run(t.Context(), b, FetchOptionsFor(b), nil); err != nil {
			t.Fatal(err)
		}
	}

	if n := f.count(infoCall); n != 2 {
		t.Fatalf("asked %d times: %v", n, f.called())
	}
}

// A tree binding without verify keys hands the check to the tree applier,
// which asks before it sends a stack; a plan by hand hands none on.
func TestRun_UnverifiedTreeHandsTheCheckOn(t *testing.T) {
	t.Parallel()

	srv := newTarballServerOf(t, map[string]string{"r/cluster/workbook.hcl": "workbook {}"})

	for name, tc := range map[string]struct {
		mode       string
		unattended bool
		checked    bool
	}{
		"apply":            {mode: config.GitOpsModeApply, checked: true},
		"unattended plan":  {mode: config.GitOpsModePlanOnly, unattended: true, checked: true},
		"a plan by hand":   {mode: config.GitOpsModePlanOnly},
		"unattended apply": {mode: config.GitOpsModeApply, unattended: true, checked: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: tc.mode},
				Forgejo: &config.RepoConfig{URL: srv + "/o/r.git", Branch: "main", Subpath: "cluster"}}

			var got *IsolationCheck

			applier := treeApplierFunc(func(_ context.Context, _ *config.GitOpsBinding, _ *FetchResult, _ *Origin, _ APIClient, _ func(Event), c *IsolationCheck) (*Result, error) {
				got = c
				return &Result{Outcome: OutcomeInSync}, nil
			})

			r := &Runner{Client: &fakeNorca{}, Tree: applier, Unattended: tc.unattended}
			if _, err := r.Run(t.Context(), b, FetchOptionsFor(b), nil); err != nil {
				t.Fatal(err)
			}

			if (got != nil) != tc.checked {
				t.Fatalf("check %v", got)
			}
		})
	}
}

// The daemon of workbook watch runs its tree binding as the gitops daemon
// does: a push or the poll hands the tree applier the check also to plan an
// unsigned tree; a workbook sync to plan it hands none on.
func TestReconciler_UnattendedTreeRunHandsTheCheckOn(t *testing.T) {
	t.Parallel()

	srv := newTarballServerOf(t, map[string]string{"r/cluster/workbook.hcl": "workbook {}"})

	for trigger, checked := range map[string]bool{triggerWebhook: true, triggerPoll: true, TriggerManual: false} {
		t.Run(trigger, func(t *testing.T) {
			t.Parallel()

			var got *IsolationCheck

			rec := NewReconciler(NewRingLogger(50), &fakeNorca{}, time.Millisecond)
			t.Cleanup(rec.Close)
			rec.head = func(context.Context, *FetchOptions) (string, error) { return sha, nil }
			rec.SetTreeApplier(treeApplierFunc(func(_ context.Context, _ *config.GitOpsBinding, _ *FetchResult, _ *Origin, _ APIClient, _ func(Event), c *IsolationCheck) (*Result, error) {
				got = c
				return &Result{Outcome: OutcomeInSync}, nil
			}))
			rec.RegisterBinding(config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: planOnly(),
				Forgejo: &config.RepoConfig{URL: srv + "/o/r.git", Branch: "main", Subpath: "cluster"}})

			if err := rec.ReconcileBinding(t.Context(), "cluster", trigger, nil); err != nil {
				t.Fatal(err)
			}

			if (got != nil) != checked {
				t.Fatalf("check %v", got)
			}
		})
	}
}

// A stack run with a check asks before every request that sends the stack:
// its plan, its apply, its status and its destroy.
func TestRunner_EveryStackRequestIsChecked(t *testing.T) {
	t.Parallel()

	for name, send := range map[string]func(context.Context, *Runner, *StackRun) error{
		"plan": func(ctx context.Context, r *Runner, run *StackRun) error {
			_, _, err := r.Plan(ctx, run)
			return err
		},
		"sync": func(ctx context.Context, r *Runner, run *StackRun) error {
			_, err := r.Sync(ctx, run)
			return err
		},
		"status": func(ctx context.Context, r *Runner, run *StackRun) error {
			_, err := r.Status(ctx, run)
			return err
		},
		"destroy": func(ctx context.Context, r *Runner, run *StackRun) error {
			_, err := r.Destroy(ctx, run)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := &fakeNorca{info: &infoNotFound}
			run := stackRun()
			run.Isolation = &IsolationCheck{}

			err := send(t.Context(), &Runner{Client: f}, run)
			if !errors.Is(err, ErrNeedsVerify) || !strings.Contains(err.Error(), "gitops binding b") {
				t.Fatalf("got %v", err)
			}

			if got := f.called(); len(got) != 1 {
				t.Fatalf("calls %v", got)
			}
		})
	}
}

// The daemon asks the servers before a run that a webhook, the poll or a
// change window started sends an unsigned stack, also to plan it; the
// refusal fails the run and is the last error of the binding's status. A
// gitops sync of a plan-only binding is a run by hand.
func TestReconciler_UnattendedRunsAskTheServers(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		mode    string
		trigger string
		answer  fakeAnswer
		refused bool
		asked   bool
	}{
		"a webhook plans, older servers":   {mode: config.GitOpsModePlanOnly, trigger: triggerWebhook, answer: infoNotFound, refused: true, asked: true},
		"the poll plans, another mode":     {mode: config.GitOpsModePlanOnly, trigger: triggerPoll, answer: infoInline, refused: true, asked: true},
		"a webhook plans, a process":       {mode: config.GitOpsModePlanOnly, trigger: triggerWebhook, answer: infoProcess, asked: true},
		"a window applies, no answer":      {mode: config.GitOpsModeApply, trigger: triggerWindow, answer: infoNoAnswer, refused: true, asked: true},
		"a webhook applies, a process":     {mode: config.GitOpsModeApply, trigger: triggerWebhook, answer: infoProcess, asked: true},
		"gitops sync plans, older servers": {mode: config.GitOpsModePlanOnly, trigger: TriggerManual, answer: infoNotFound},
		"gitops sync applies, older":       {mode: config.GitOpsModeApply, trigger: TriggerManual, answer: infoNotFound, refused: true, asked: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := &fakeNorca{info: &tc.answer}
			logger := NewRingLogger(50)
			rec := NewReconciler(logger, f, time.Millisecond)
			t.Cleanup(rec.Close)
			rec.head = func(context.Context, *FetchOptions) (string, error) { return sha, nil }

			b := *unsignedBinding(t, tc.mode)
			b.Webhook = &config.WebhookConfig{SecretKey: "secret", Events: []string{"push"}}
			rec.RegisterBinding(b)

			err := rec.ReconcileBinding(t.Context(), "b", tc.trigger, nil)

			if asked := f.count(infoCall); asked != map[bool]int{true: 1}[tc.asked] {
				t.Fatalf("asked %d times: %v", asked, f.called())
			}

			st, serr := rec.Status(t.Context(), "b")
			if serr != nil {
				t.Fatal(serr)
			}

			if !tc.refused {
				if err != nil || st.LastError != "" {
					t.Fatalf("got %v, status %+v", err, st)
				}

				return
			}

			if !errors.Is(err, ErrNeedsVerify) || f.count(planCall) != 0 {
				t.Fatalf("got %v, calls %v", err, f.called())
			}

			if !strings.Contains(st.LastError, "process of their own") || !strings.Contains(st.LastError, "GET /v1/rigger/info") {
				t.Fatalf("status %+v", st)
			}
		})
	}
}
