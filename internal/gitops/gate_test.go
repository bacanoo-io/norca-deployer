// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// releaseAnswer is the release cache as GET /v1/release/<name> answers it,
// with its Ready condition, its job web and the job of a hook.
func releaseAnswer(status, reason, message string) fakeAnswer {
	body, err := json.Marshal(map[string]any{
		"Namespace": "production", "Name": "cache",
		"Status": map[string]any{
			"phase": "deployed", "revision": 1,
			"resources": []map[string]any{
				{"type": "job", "name": "web"},
				{"type": "job", "name": "web-smoke", "hook": "post-install"},
			},
			"conditions": []map[string]any{
				{"type": "Ready", "status": status, "reason": reason, "message": message},
				{"type": "Drifted", "status": "False", "reason": "InSync"},
			},
		},
	})
	if err != nil {
		panic(err)
	}

	return fakeAnswer{status: http.StatusOK, body: string(body)}
}

// deploymentAnswer is the latest deployment of a job.
func deploymentAnswer(id, status string) fakeAnswer {
	return fakeAnswer{status: http.StatusOK, body: `{"ID":"` + id + `","Status":"` + status + `"}`}
}

// The answers of a release at the gate, as the servers give them.
var (
	awaiting    = releaseAnswer("Unknown", reasonAwaitingApproval, "the deployment waits for approval")
	deployed    = releaseAnswer("True", "Deployed", "")
	rejected    = releaseAnswer("False", reasonRejected, "Deployment rejected")
	failedAfter = releaseAnswer("False", "DeploymentFailed", "Failed due to unhealthy allocations")
)

// waitingCache is the gated release of the fake cluster's operation.
var waitingCache = GatedRelease{Stack: "demo", Namespace: "production", Release: "cache", Revision: 1,
	Deployments: []WaitingDeployment{{Job: "web", ID: "d-1"}}}

// An apply whose release ends at the approval gate succeeds and names the
// release and the deployment that waits; a hook's job is not asked. A
// release that is ready, unknown, not waited for, or gone is not gated.
func TestSync_AnApplyEndsAtTheApprovalGate(t *testing.T) {
	f := &fakeNorca{}
	f.setRelease("cache", awaiting)
	f.setDeployment("web", deploymentAnswer("d-1", "pending"))
	f.setDeployment("web-smoke", deploymentAnswer("d-hook", "pending"))

	res, events, err := syncStack(t.Context(), f, stackRun())
	if err != nil || res.Outcome != OutcomeApplied {
		t.Fatalf("result %+v, %v", res, err)
	}
	if !reflect.DeepEqual(res.Gated, []GatedRelease{waitingCache}) {
		t.Fatalf("gated %+v", res.Gated)
	}
	if !res.Waits(ReleaseRef{Namespace: "production", Name: "cache"}) || res.Waits(ReleaseRef{Namespace: "production", Name: "db"}) {
		t.Fatal("Waits names the wrong releases")
	}
	if !hasLine(details(events, PhaseApply), "production/cache (deployment d-1 of the job web) waits for approval") {
		t.Fatalf("events %v", details(events, PhaseApply))
	}
	if n := f.count("GET /v1/job/web-smoke/"); n != 0 {
		t.Fatalf("the job of a hook was asked %d times", n)
	}
	if got := res.String(); !strings.Contains(got, "waiting for approval: production/cache (deployment d-1 of the job web)") {
		t.Fatalf("result text %q", got)
	}

	for name, answer := range map[string]*fakeAnswer{
		"deployed":    &deployed,
		"not waited":  new(releaseAnswer("Unknown", "NotWaited", "the operation did not wait for the deployments")),
		"not found":   nil,
		"no decision": new(releaseAnswer("", "", "")),
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeNorca{}
			if answer != nil {
				f.setRelease("cache", *answer)
			}
			res, events, err := syncStack(t.Context(), f, stackRun())
			if err != nil || res.Outcome != OutcomeApplied || len(res.Gated) != 0 {
				t.Fatalf("result %+v, %v", res, err)
			}
			if hasLine(details(events, PhaseApply), "warning:") {
				t.Fatalf("a warning: %v", details(events, PhaseApply))
			}
		})
	}
}

// flakyRelease answers the first reads of GET /v1/release/<name> with HTTP
// 500, the others as the fake cluster does.
type flakyRelease struct {
	*fakeNorca
	mu       sync.Mutex
	failures int
	reads    int
}

func (f *flakyRelease) API(ctx context.Context, method, path string, body []byte) (int, string, error) {
	if method == http.MethodGet && strings.HasPrefix(path, "/v1/release/") {
		f.mu.Lock()
		f.reads++
		fail := f.reads <= f.failures
		f.mu.Unlock()
		if fail {
			return http.StatusInternalServerError, "no leader", nil
		}
	}

	return f.fakeNorca.API(ctx, method, path, body)
}

// M15: a release that can't be read after a successful apply is read once
// more; when it still can't be read it is taken as waiting, without
// deployments, never as not gated: the approval check settles it.
func TestSync_AnUnreadReleaseIsReadAgainThenKeptWaiting(t *testing.T) {
	once := &flakyRelease{fakeNorca: &fakeNorca{}, failures: 1}
	once.setRelease("cache", awaiting)
	once.setDeployment("web", deploymentAnswer("d-1", "pending"))
	var events []Event
	res, err := (&Runner{Client: once, Report: func(e Event) { events = append(events, e) }}).Sync(t.Context(), stackRun())
	if err != nil || !reflect.DeepEqual(res.Gated, []GatedRelease{waitingCache}) || once.reads != 2 {
		t.Fatalf("read again: %+v, %v, %d reads", res, err, once.reads)
	}

	never := &flakyRelease{fakeNorca: &fakeNorca{}, failures: 100}
	events = nil
	res, err = (&Runner{Client: never, Report: func(e Event) { events = append(events, e) }}).Sync(t.Context(), stackRun())
	want := []GatedRelease{{Stack: "demo", Namespace: "production", Release: "cache", Revision: 1}}
	if err != nil || res.Outcome != OutcomeApplied || !reflect.DeepEqual(res.Gated, want) || never.reads != 2 {
		t.Fatalf("not read: %+v, %v, %d reads", res, err, never.reads)
	}
	if !hasLine(details(events, PhaseApply), "warning: whether the deployment of the release production/cache waits for approval was not read") {
		t.Fatalf("events %v", details(events, PhaseApply))
	}
}

// M15: a binding whose release could not be read after the apply waits, its
// commit not the good one; the approval check settles it when it can read
// the release: a release that was not gated after all (Ready Unknown for
// another reason) is no wait.
func TestReconciler_AnUnreadReleaseWaitsUntilItIsRead(t *testing.T) {
	g := newGateFixture(t)
	g.r.SetClient(&flakyRelease{fakeNorca: g.f, failures: 2})
	g.run(t, triggerPoll)

	st := g.status(t)
	if st.Phase != PhaseAwaitingApproval || st.LastGoodCommit != "" || len(st.AwaitingApproval) != 1 || st.AwaitingApproval[0].Deployments != nil {
		t.Fatalf("status %+v", st)
	}

	g.f.setRelease("cache", releaseAnswer("Unknown", "NotWaited", "the operation did not wait for the deployments"))
	g.r.PollOnce(t.Context(), g.b.Name)
	if st := g.status(t); st.Phase != PhaseInSync || st.LastGoodCommit != sha || st.AwaitingApproval != nil {
		t.Fatalf("after the read: %+v", st)
	}
	g.noRunScheduled(t)
}

// A deployment that a newer version of the job replaced (Ready False /
// Superseded, approved or not) is handled as a rejection: OutOfSync, not run
// again by itself, no heal; the texts say that it was replaced, not that it
// was not approved (re-review N4).
func TestReconciler_ASupersededDeploymentIsNotRetried(t *testing.T) {
	g := newGateFixture(t)
	g.run(t, triggerPoll)

	g.f.setRelease("cache", releaseAnswer("False", "Superseded", "cancelled by a newer version"))
	g.r.PollOnce(t.Context(), g.b.Name)
	st := g.status(t)
	if st.Phase != PhaseOutOfSync || st.RejectedCommit != sha || st.RejectedReason != reasonSuperseded || st.LastGoodCommit != "" || st.LastFailedCommit != "" {
		t.Fatalf("after the supersede: %+v", st)
	}
	if got := g.events(t); len(got) != 2 || got[1] != "rejected: the deployment of production/cache (Superseded: cancelled by a newer version) "+
		"was replaced by a newer version: the binding waits for a new commit or gitops sync, which runs the branch or ref of the binding" {
		t.Fatalf("notifications %q", got)
	}
	g.noRunScheduled(t)
	g.run(t, triggerWebhook)
	g.noRunScheduled(t)
	if why := healHeld(&g.b, st, time.Now()); !strings.HasSuffix(why, "was replaced by a newer version; the binding waits for a new commit or gitops sync, which runs the branch or ref of the binding") {
		t.Fatalf("heal held: %q", why)
	}
	if _, why := st.ShouldRun(sha, 3, time.Now()); !strings.HasSuffix(why, "was replaced by a newer version: the binding waits for a new commit or gitops sync, which runs the branch or ref of the binding") {
		t.Fatalf("run refused: %q", why)
	}
}

// The test of a release whose deployment waits for approval is not run:
// its new version does not run yet. The other releases are tested.
func TestRunner_AGatedReleaseIsNotTested(t *testing.T) {
	api := &testingNorca{fakeNorca: &fakeNorca{}}
	api.setRelease("web", awaiting)
	b := &config.GitOpsBinding{Name: "b", Namespace: "production",
		Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply, Test: config.GitOpsTestAfterApply}}
	var events []Event
	runner := &Runner{Client: api, Report: func(e Event) { events = append(events, e) }}

	res, err := runner.syncAndTest(t.Context(), b, stackRun())
	if err != nil || len(res.Gated) != 1 || res.Gated[0].Release != "web" {
		t.Fatalf("result %+v, %v", res, err)
	}
	if got := strings.Join(api.tested, ","); got != "cache" {
		t.Fatalf("tested %q", got)
	}
	if !hasLine(details(events, PhaseApply), "production/web is not tested: its deployment waits for approval") {
		t.Fatalf("events %v", details(events, PhaseApply))
	}
}

// The status of a run that ended at the gate: AwaitingApproval, applied but
// not good, not failed, and no poll runs the commit again. Approved it is
// InSync at that commit; rejected it is OutOfSync and its commit runs again
// only by a new commit or by hand.
func TestBindingStatus_AwaitingApproval(t *testing.T) {
	now := time.Now()
	good, gated, newer := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	waiting := func() *BindingStatus {
		st := &BindingStatus{Phase: PhaseInSync, LastSeenCommit: good, LastAppliedCommit: good, LastGoodCommit: good}
		st.Succeeded(&Result{Outcome: OutcomeApplied, Commit: gated, Stack: "demo", Gated: []GatedRelease{waitingCache}}, now)
		return st
	}

	st := waiting()
	if st.Phase != PhaseAwaitingApproval || st.LastGoodCommit != good || st.LastAppliedCommit != gated || st.PreviousAppliedCommit != good ||
		st.ApprovalCommit != gated || !reflect.DeepEqual(st.AwaitingApproval, []GatedRelease{waitingCache}) ||
		st.LastFailedCommit != "" || st.ConsecutiveFailures != 0 || st.Retryable {
		t.Fatalf("status %+v", st)
	}
	if st.NeedsRun(gated, 3, now) {
		t.Fatal("a poll runs the commit that waits for approval")
	}
	if !st.NeedsRun(newer, 3, now) {
		t.Fatal("a new commit does not run while the deployments wait")
	}
	if ok, why := st.ShouldRun(gated, 3, now); !ok {
		t.Fatalf("a run of the commit is refused: %s", why)
	}
	st.Phase = PhaseApplying
	if got := st.restingPhase(); got != PhaseAwaitingApproval {
		t.Fatalf("resting phase %s", got)
	}

	// A run that had nothing to do, with the deployments still waiting,
	// keeps the binding waiting; a run that only planned keeps the releases
	// for the approval check.
	st = waiting()
	st.Succeeded(&Result{Outcome: OutcomeInSync, Commit: gated, Gated: st.AwaitingApproval}, now)
	if st.Phase != PhaseAwaitingApproval || st.LastGoodCommit != good {
		t.Fatalf("in sync while waiting: %+v", st)
	}
	st.Succeeded(&Result{Outcome: OutcomePlanned, Commit: newer}, now)
	if st.Phase != PhaseOutOfSync || len(st.AwaitingApproval) != 1 || st.ApprovalCommit != gated {
		t.Fatalf("planned while waiting: %+v", st)
	}

	st = waiting()
	st.Approved()
	if st.Phase != PhaseInSync || st.LastGoodCommit != gated || st.AwaitingApproval != nil || st.ApprovalCommit != "" || st.NeedsRun(gated, 3, now) {
		t.Fatalf("approved: %+v", st)
	}

	st = waiting()
	st.Rejected(reasonRejected)
	if st.Phase != PhaseOutOfSync || st.RejectedCommit != gated || st.RejectedReason != reasonRejected || st.LastGoodCommit != good || st.AwaitingApproval != nil {
		t.Fatalf("rejected: %+v", st)
	}
	if st.NeedsRun(gated, 3, now) {
		t.Fatal("a poll submits the rejected commit again")
	}
	if ok, why := st.ShouldRun(gated, 3, now); ok || !strings.Contains(why, "was rejected") {
		t.Fatalf("a run of the rejected commit: %v, %q", ok, why)
	}
	if ok, _ := st.ShouldRun(newer, 3, now); !ok {
		t.Fatal("a new commit does not run after a rejection")
	}
	// gitops sync submits it again.
	st.Succeeded(&Result{Outcome: OutcomeApplied, Commit: gated, Gated: []GatedRelease{waitingCache}}, now)
	if st.RejectedCommit != "" || st.RejectedReason != "" || st.Phase != PhaseAwaitingApproval {
		t.Fatalf("submitted again: %+v", st)
	}

	// A heal waits too: the releases that wait are as they should be, and
	// the job of a rejected one is on its previous version on purpose.
	b := &config.GitOpsBinding{Name: "b"}
	if why := healHeld(b, waiting(), now); !strings.Contains(why, "wait for approval") {
		t.Fatalf("heal while waiting: %q", why)
	}
	st = waiting()
	st.Rejected(reasonRejected)
	if why := healHeld(b, st, now); !strings.Contains(why, "was rejected") {
		t.Fatalf("heal after a rejection: %q", why)
	}

	if got := watchState(waiting(), false); got != WatchAwaitingApproval {
		t.Fatalf("watch state %s", got)
	}
}

// gateFixture is a reconciler of a stack binding that applies against the
// fake cluster, whose release cache waits for approval, and a receiver of
// its notifications.
type gateFixture struct {
	r     *Reconciler
	f     *fakeNorca
	store *MemoryStore
	b     config.GitOpsBinding
	rc    *receiver
}

func newGateFixture(t *testing.T) *gateFixture {
	t.Helper()

	f := &fakeNorca{}
	f.setRelease("cache", awaiting)
	f.setDeployment("web", deploymentAnswer("d-1", "pending"))

	rc := &receiver{}
	srv := httptest.NewServer(rc)
	t.Cleanup(srv.Close)

	// The debounce keeps a scheduled run from starting: active says
	// whether a poll scheduled one.
	r := NewReconciler(nil, f, time.Hour)
	t.Cleanup(r.Close)
	store := &MemoryStore{}
	r.SetStore(store)
	r.SetNotifier(newNotifier([]config.GitOpsNotification{{Name: "chat", URL: srv.URL}}, nil, nil))
	r.head = func(context.Context, *FetchOptions) (string, error) { return sha, nil }

	b := *unsignedBinding(t, config.GitOpsModeApply)
	b.Policy.Drift = config.GitOpsDriftHeal
	r.RegisterBinding(b)

	return &gateFixture{r: r, f: f, store: store, b: b, rc: rc}
}

// run runs the binding at the commit sha and waits for the deliveries of
// its notifications. The notifier sends each notification in its own
// goroutine, so two sent close together arrive in any order; in a cluster
// the poll that sees the deployment approved, rejected or failed comes long
// after the apply, and the waiting gives the tests that order.
func (g *gateFixture) run(t *testing.T, trigger string) {
	t.Helper()

	if err := g.r.ReconcileBinding(t.Context(), g.b.Name, trigger, &WebhookEvent{Branch: "main", CommitSHA: sha}); err != nil {
		t.Fatal(err)
	}
	g.r.notifier.Wait(t.Context())
}

func (g *gateFixture) status(t *testing.T) *BindingStatus {
	t.Helper()

	st, err := g.store.Load(t.Context(), &g.b)
	if err != nil {
		t.Fatal(err)
	}

	return st
}

// events are the events of the notifications sent so far.
func (g *gateFixture) events(t *testing.T) []string {
	t.Helper()

	g.r.notifier.Wait(t.Context())
	var out []string
	for _, body := range g.rc.received() {
		var note Notification
		if err := json.Unmarshal([]byte(body), &note); err != nil {
			t.Fatal(err)
		}
		out = append(out, note.Event+": "+note.Summary)
	}

	return out
}

// noRunScheduled fails when a poll scheduled a run of the binding.
func (g *gateFixture) noRunScheduled(t *testing.T) {
	t.Helper()

	if g.r.active(g.b.Name) {
		t.Fatal("a run was scheduled")
	}
	if n := g.f.count(planCall); n != 1 {
		t.Fatalf("%d plans", n)
	}
}

// A run whose apply ends at the gate leaves the binding AwaitingApproval:
// no failure, no retry, an awaiting-approval notification and no applied
// one. The poll keeps looking at the release and runs nothing; when the
// deployment succeeded the binding is InSync at the commit, which is its
// last good one, and the applied notification follows.
func TestReconciler_AwaitingApprovalUntilTheDeploymentSucceeds(t *testing.T) {
	g := newGateFixture(t)
	g.run(t, triggerPoll)

	st := g.status(t)
	if st.Phase != PhaseAwaitingApproval || st.LastGoodCommit != "" || st.LastAppliedCommit != sha || st.ApprovalCommit != sha ||
		!reflect.DeepEqual(st.AwaitingApproval, []GatedRelease{waitingCache}) || st.LastFailedCommit != "" || st.ConsecutiveFailures != 0 {
		t.Fatalf("status %+v", st)
	}
	if got := g.events(t); len(got) != 1 || !strings.HasPrefix(got[0], "awaiting-approval: the apply waits for approval: production/cache (deployment d-1") {
		t.Fatalf("notifications %q", got)
	}

	g.r.PollOnce(t.Context(), g.b.Name)
	g.noRunScheduled(t)
	if st := g.status(t); st.Phase != PhaseAwaitingApproval || len(st.AwaitingApproval) != 1 {
		t.Fatalf("after a poll: %+v", st)
	}

	// A sync while the deployment waits plans the release in sync: the
	// binding still waits.
	g.f.mu.Lock()
	g.f.plans = []fakeAnswer{planOf("", fakeRelease{name: "cache", action: "unchanged"})}
	g.f.mu.Unlock()
	g.run(t, TriggerManual)
	if st := g.status(t); st.Phase != PhaseAwaitingApproval || st.LastGoodCommit != "" {
		t.Fatalf("after a sync in sync: %+v", st)
	}

	g.f.setRelease("cache", deployed)
	g.r.PollOnce(t.Context(), g.b.Name)
	st = g.status(t)
	if st.Phase != PhaseInSync || st.LastGoodCommit != sha || st.AwaitingApproval != nil || st.ApprovalCommit != "" {
		t.Fatalf("after the approval: %+v", st)
	}
	if got := g.events(t); len(got) != 2 || got[1] != "applied: the approved deployments succeeded: production/cache" {
		t.Fatalf("notifications %q", got)
	}
	if g.r.active(g.b.Name) {
		t.Fatal("a run was scheduled after the approval")
	}
}

// A stack whose apply ended at the gate stays pending without a new send:
// the servers record such an apply as not done in full, so their check
// answers it failed, but a poll that finds the same head runs nothing,
// neither the check nor a plan nor an apply, and notifies nothing again,
// while the deployment waits and after it was approved.
func TestReconciler_APendingGatedStackIsNotSentAgain(t *testing.T) {
	g := newGateFixture(t)
	g.f.mu.Lock()
	g.f.checkAnswers = map[string]string{"demo": checkReasonFailed}
	g.f.mu.Unlock()
	g.run(t, triggerPoll)

	sent := func() [3]int {
		return [3]int{g.f.count(checkCall), g.f.count(planCall), g.f.count(applyCall)}
	}
	before, notes := sent(), len(g.events(t))
	if before[2] != 1 {
		t.Fatalf("the first run applied %d times", before[2])
	}

	for range 3 {
		g.r.PollOnce(t.Context(), g.b.Name)
	}
	if got := sent(); got != before || g.r.active(g.b.Name) {
		t.Fatalf("polls of a pending stack: check, plan, apply %v, before %v; run scheduled %t", got, before, g.r.active(g.b.Name))
	}
	if st := g.status(t); st.Phase != PhaseAwaitingApproval {
		t.Fatalf("after the polls: %+v", st)
	}
	if got := g.events(t); len(got) != notes {
		t.Fatalf("the polls notified again: %q", got)
	}

	g.f.setRelease("cache", deployed)
	for range 3 {
		g.r.PollOnce(t.Context(), g.b.Name)
	}
	if got := sent(); got != before || g.r.active(g.b.Name) {
		t.Fatalf("polls after the approval: check, plan, apply %v, before %v", got, before)
	}
	if got := g.events(t); len(got) != notes+1 {
		t.Fatalf("notifications after the approval %q, want one more", got)
	}
}

// A poll that finds the head while the first run of it is under way knows
// nothing of its end, so it asks for a run. The run that is under way answers
// it: no second run of the commit follows, while the deployment waits.
func TestReconciler_APollDuringTheRunStartsNoSecondOne(t *testing.T) {
	g := newGateFixture(t)
	g.r.debounce = time.Millisecond // the scheduled runs start
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	g.r.SetPreparer(func(_ context.Context, b config.GitOpsBinding) (*RunSetup, error) {
		first := false
		once.Do(func() { first = true })
		if first {
			close(started)
			<-release
		}
		return &RunSetup{Binding: b}, nil
	})

	g.r.ScheduleTrigger(g.b.Name, TriggerManual, &WebhookEvent{Branch: "main", CommitSHA: sha})
	<-started
	g.r.PollOnce(t.Context(), g.b.Name)
	if !g.r.active(g.b.Name) {
		t.Fatal("the run ended before the poll")
	}
	close(release)
	eventually(t, "the end of the runs", func() bool { return !g.r.active(g.b.Name) })

	if n := runsOf(g.r, g.b.Name); n != 1 {
		t.Fatalf("%d runs, want 1", n)
	}
	if st := g.status(t); st.Phase != PhaseAwaitingApproval || len(st.AwaitingApproval) != 1 {
		t.Fatalf("after the run: %+v", st)
	}
}

// A poll that finds a new head during a run still gets a run of it when the
// run ends: the first run was of the commit before.
func TestReconciler_APollOfANewHeadDuringTheRunIsRun(t *testing.T) {
	g := newGateFixture(t)
	g.r.debounce = time.Millisecond // the scheduled runs start
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	g.r.SetPreparer(func(_ context.Context, b config.GitOpsBinding) (*RunSetup, error) {
		first := false
		once.Do(func() { first = true })
		if first {
			close(started)
			<-release
		}
		return &RunSetup{Binding: b}, nil
	})
	newer := strings.Repeat("d", 40)
	g.r.head = func(context.Context, *FetchOptions) (string, error) { return newer, nil }

	g.r.ScheduleTrigger(g.b.Name, TriggerManual, &WebhookEvent{Branch: "main", CommitSHA: sha})
	<-started
	g.r.PollOnce(t.Context(), g.b.Name)
	close(release)

	eventually(t, "the run of the new head", func() bool { return runsOf(g.r, g.b.Name) == 2 && !g.r.active(g.b.Name) })
}

// A rejected deployment leaves the binding OutOfSync, and its commit is not
// run again: not by a poll, not by a webhook, not by a heal. gitops sync
// submits it again.
func TestReconciler_ARejectedDeploymentIsNotRetried(t *testing.T) {
	g := newGateFixture(t)
	g.run(t, triggerPoll)

	g.f.setRelease("cache", rejected)
	g.r.CheckApproval(t.Context(), g.b.Name)
	st := g.status(t)
	if st.Phase != PhaseOutOfSync || st.RejectedCommit != sha || st.RejectedReason != reasonRejected || st.LastGoodCommit != "" || st.AwaitingApproval != nil || st.LastFailedCommit != "" {
		t.Fatalf("after the rejection: %+v", st)
	}
	if got := g.events(t); len(got) != 2 || got[1] != "rejected: the deployment of production/cache (Rejected: Deployment rejected) was not approved: "+
		"the binding waits for a new commit or gitops sync, which runs the branch or ref of the binding" {
		t.Fatalf("notifications %q", got)
	}

	g.r.PollOnce(t.Context(), g.b.Name)
	g.noRunScheduled(t)
	g.run(t, triggerWebhook)
	g.noRunScheduled(t)

	g.f.setRelease("cache", awaiting)
	g.run(t, TriggerManual)
	if n := g.f.count(planCall); n != 2 {
		t.Fatalf("gitops sync made %d plans", n-1)
	}
	if st := g.status(t); st.Phase != PhaseAwaitingApproval || st.RejectedCommit != "" {
		t.Fatalf("submitted again: %+v", st)
	}
}

// A deployment that fails after the approval is a failed apply: Failed, not
// retried until a new commit, and notified as a failure.
func TestReconciler_ADeploymentThatFailsAfterTheApprovalFails(t *testing.T) {
	g := newGateFixture(t)
	g.run(t, triggerPoll)

	g.f.setRelease("cache", failedAfter)
	g.r.PollOnce(t.Context(), g.b.Name)
	st := g.status(t)
	if st.Phase != PhaseFailed || st.LastFailedCommit != sha || st.Retryable || st.ConsecutiveFailures != 1 || st.AwaitingApproval != nil ||
		!strings.Contains(st.LastError, "production/cache (DeploymentFailed: Failed due to unhealthy allocations) failed after the approval") {
		t.Fatalf("status %+v", st)
	}
	if got := g.events(t); len(got) != 2 || got[1] != "failed: the approved deployment failed" {
		t.Fatalf("notifications %q", got)
	}

	g.r.PollOnce(t.Context(), g.b.Name)
	g.noRunScheduled(t)

	// M16: the release's deployed revision is the version that failed; a
	// heal would submit it for approval again.
	if why := healHeld(&g.b, g.status(t), time.Now()); !strings.HasSuffix(why, "failed after the approval; the binding waits for a new commit or gitops resume") {
		t.Fatalf("heal held: %q", why)
	}
}

// A drift check while the deployments wait, after a rejection, or after a
// deployment that failed after its approval (M16) heals nothing: the heal
// waits as it waits for a change window. A binding in sync is healed, and
// so is one whose later commit failed.
func TestReconciler_NoHealWhileADeploymentWaitsOrWasRejected(t *testing.T) {
	good := strings.Repeat("a", 40)
	for name, tc := range map[string]struct {
		st   BindingStatus
		heal bool
	}{
		"awaiting approval": {st: BindingStatus{Phase: PhaseAwaitingApproval, LastGoodCommit: good, ApprovalCommit: sha, AwaitingApproval: []GatedRelease{waitingCache}}},
		"rejected":          {st: BindingStatus{Phase: PhaseOutOfSync, LastGoodCommit: good, RejectedCommit: sha}},
		"failed after the approval": {st: BindingStatus{Phase: PhaseFailed, LastGoodCommit: good, LastFailedCommit: sha,
			ConsecutiveFailures: 1, FailedApprovalCommit: sha}},
		"failed, another commit since": {st: BindingStatus{Phase: PhaseFailed, LastGoodCommit: good, LastFailedCommit: strings.Repeat("c", 40),
			ConsecutiveFailures: 1, FailedApprovalCommit: sha}, heal: true},
		"in sync": {st: BindingStatus{Phase: PhaseInSync, LastGoodCommit: good}, heal: true},
	} {
		t.Run(name, func(t *testing.T) {
			api := &driftAPI{fakeNorca: &fakeNorca{}, drift: map[string]string{
				"cache": `{"Drifted":true,"Resources":[{"type":"job","name":"web","reason":"modified"}]}`,
			}}
			// The deployment of a binding that may heal is no gate.
			api.setRelease("cache", awaiting)
			if tc.heal {
				api.setRelease("cache", deployed)
			}
			r := NewReconciler(nil, api, time.Hour)
			t.Cleanup(r.Close)
			store := &MemoryStore{}
			r.SetStore(store)
			b := config.GitOpsBinding{Name: "heal", Namespace: "production",
				Policy:  &config.GitOpsPolicy{Mode: config.GitOpsModeApply, Drift: config.GitOpsDriftHeal},
				Forgejo: &config.RepoConfig{URL: "https://git.example/o/r.git"}}
			r.RegisterBinding(b)
			st := tc.st
			st.Binding, st.Stack = b.Name, "demo"
			if err := store.Save(t.Context(), &b, &st); err != nil {
				t.Fatal(err)
			}

			r.CheckDrift(t.Context(), b.Name)
			if r.active(b.Name) != tc.heal || len(api.rolledBack()) != 0 {
				t.Fatalf("heal scheduled %v, rollbacks %v", r.active(b.Name), api.rolledBack())
			}
			got, _ := store.Load(t.Context(), &b)
			if len(got.Drifted) != 1 || got.HealPending == tc.heal || got.Phase != tc.st.Phase {
				t.Fatalf("status %+v", got)
			}
		})
	}
}

// driftGateFixture is a reconciler of an InSync stack binding that heals,
// whose stack demo owns the release cache, against a cluster whose list of
// releases answers list (nil: the release without conditions).
func driftGateFixture(t *testing.T, list string) (*Reconciler, *driftAPI, *MemoryStore, config.GitOpsBinding, *receiver) {
	t.Helper()

	api := &driftAPI{fakeNorca: &fakeNorca{}, releases: list, drift: map[string]string{}}
	api.setDeployment("web", deploymentAnswer("d-1", "pending"))
	rc := &receiver{}
	srv := httptest.NewServer(rc)
	t.Cleanup(srv.Close)

	r := NewReconciler(nil, api, time.Hour)
	t.Cleanup(r.Close)
	store := &MemoryStore{}
	r.SetStore(store)
	r.SetNotifier(newNotifier([]config.GitOpsNotification{{Name: "chat", URL: srv.URL}}, nil, nil))
	b := config.GitOpsBinding{Name: "heal", Namespace: "production",
		Policy:  &config.GitOpsPolicy{Mode: config.GitOpsModeApply, Drift: config.GitOpsDriftHeal},
		Forgejo: &config.RepoConfig{URL: "https://git.example/o/r.git"}}
	r.RegisterBinding(b)
	st := &BindingStatus{Binding: b.Name, Stack: "demo", Phase: PhaseInSync, LastSeenCommit: sha, LastAppliedCommit: sha, LastGoodCommit: sha}
	if err := store.Save(t.Context(), &b, st); err != nil {
		t.Fatal(err)
	}

	return r, api, store, b, rc
}

// cacheListed is the list of releases with cache of the stack demo and its
// Ready condition.
func cacheListed(status, reason string) string {
	return `[{"Namespace":"production","Name":"cache","Spec":{"owner":{"kind":"stack","namespace":"production","name":"demo"}},` +
		`"Status":{"revision":1,"conditions":[{"type":"Ready","status":"` + status + `","reason":"` + reason + `"}]}}]`
}

// R1 (re-review 2): a gated deployment can appear after the release was
// ready (a scale up of a version at count 0, an evaluation that failed
// before its deployment); the servers then read the release Unknown /
// AwaitingApproval again. The drift check of an InSync binding notices it:
// AwaitingApproval, no run, no heal, an awaiting-approval notification. A
// later rejection is held like any other: OutOfSync, the heal held.
func TestReconciler_TheDriftCheckNoticesALaterGate(t *testing.T) {
	r, api, store, b, rc := driftGateFixture(t, cacheListed("Unknown", reasonAwaitingApproval))
	api.setRelease("cache", awaiting)

	r.CheckDrift(t.Context(), b.Name)
	st, _ := store.Load(t.Context(), &b)
	if st.Phase != PhaseAwaitingApproval || st.ApprovalCommit != sha || st.LastGoodCommit != sha ||
		!reflect.DeepEqual(st.AwaitingApproval, []GatedRelease{waitingCache}) || r.active(b.Name) {
		t.Fatalf("status %+v, run scheduled %v", st, r.active(b.Name))
	}
	r.notifier.Wait(t.Context())
	if got := rc.received(); len(got) != 1 || !strings.Contains(got[0], `"event":"awaiting-approval"`) {
		t.Fatalf("notifications %q", got)
	}
	if st.NeedsRun(sha, 3, time.Now()) {
		t.Fatal("a poll runs the commit again")
	}

	// The operator rejects it: the job goes back, which is drift.
	api.setRelease("cache", rejected)
	api.mu.Lock()
	api.drift["cache"] = `{"Drifted":true,"Resources":[{"type":"job","name":"web","reason":"modified"}]}`
	api.releases = cacheListed("False", reasonRejected)
	api.mu.Unlock()
	r.CheckDrift(t.Context(), b.Name)
	st, _ = store.Load(t.Context(), &b)
	if st.Phase != PhaseOutOfSync || st.RejectedCommit != sha || !st.HealPending || r.active(b.Name) || len(api.rolledBack()) != 0 {
		t.Fatalf("after the rejection: %+v, heal scheduled %v, rollbacks %v", st, r.active(b.Name), api.rolledBack())
	}
}

// R1: a release that drifted because a gate the binding never saw was
// rejected (the list still reads it ready) is read again before a heal: it
// is taken as waiting, so nothing is healed, and the next check settles the
// rejection. A drifted release that is ready is healed.
func TestReconciler_NoHealOfARejectionTheBindingNeverSaw(t *testing.T) {
	r, api, store, b, _ := driftGateFixture(t, cacheListed("True", "Deployed"))
	api.setRelease("cache", rejected)
	api.mu.Lock()
	api.drift["cache"] = `{"Drifted":true,"Resources":[{"type":"job","name":"web","reason":"modified"}]}`
	api.mu.Unlock()

	r.CheckDrift(t.Context(), b.Name)
	st, _ := store.Load(t.Context(), &b)
	if r.active(b.Name) || len(st.AwaitingApproval) != 1 || st.Phase != PhaseAwaitingApproval {
		t.Fatalf("first check: %+v, heal scheduled %v", st, r.active(b.Name))
	}

	r.CheckDrift(t.Context(), b.Name)
	st, _ = store.Load(t.Context(), &b)
	if r.active(b.Name) || st.Phase != PhaseOutOfSync || st.RejectedCommit != sha {
		t.Fatalf("second check: %+v, heal scheduled %v", st, r.active(b.Name))
	}

	r, api, _, b, _ = driftGateFixture(t, cacheListed("True", "Deployed"))
	api.setRelease("cache", deployed)
	api.mu.Lock()
	api.drift["cache"] = `{"Drifted":true,"Resources":[{"type":"job","name":"web","reason":"modified"}]}`
	api.mu.Unlock()
	r.CheckDrift(t.Context(), b.Name)
	if !r.active(b.Name) {
		t.Fatal("a ready drifted release is not healed")
	}
}

// unreadableStore is a MemoryStore whose reads fail while fail is set.
type unreadableStore struct {
	MemoryStore
	fail bool
}

func (s *unreadableStore) Load(ctx context.Context, b *config.GitOpsBinding) (*BindingStatus, error) {
	if s.fail {
		return nil, errors.New("the Variable of the status: connection refused")
	}
	return s.MemoryStore.Load(ctx, b)
}

func (s *unreadableStore) Change(ctx context.Context, b *config.GitOpsBinding, change func(*BindingStatus)) (*BindingStatus, error) {
	if _, err := s.Load(ctx, b); err != nil {
		return nil, err
	}
	return s.MemoryStore.Change(ctx, b, change)
}

// A run whose status cannot be read does not start: the status says
// whether it may (a paused binding, a failed commit before its retry), as
// the poll stops too (doc/errors.md 2.14).
func TestReconciler_UnreadableStatusStopsTheRun(t *testing.T) {
	f := &fakeNorca{}
	r := NewReconciler(nil, f, time.Hour)
	t.Cleanup(r.Close)
	store := &unreadableStore{}
	r.SetStore(store)
	r.head = func(context.Context, *FetchOptions) (string, error) { return sha, nil }
	b := *unsignedBinding(t, config.GitOpsModeApply)
	r.RegisterBinding(b)
	if err := store.MemoryStore.Save(t.Context(), &b, &BindingStatus{Binding: b.Name, Paused: true, PauseReason: "freeze"}); err != nil {
		t.Fatal(err)
	}

	store.fail = true
	err := r.ReconcileBinding(t.Context(), b.Name, triggerWebhook, &WebhookEvent{Branch: "main", CommitSHA: sha})
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("ReconcileBinding = %v, want the read error", err)
	}
	if n := f.count(planCall) + f.count(applyCall); n != 0 {
		t.Fatalf("the paused binding ran: %v", f.called())
	}
}

// What the approval decided reaches a notification without the secrets
// it may carry, as the run's own failure does (doc/errors.md 2.16).
func TestReconciler_ApprovalNotificationsAreRedacted(t *testing.T) {
	for name, answer := range map[string]fakeAnswer{
		"rejected": releaseAnswer("False", reasonRejected, "Deployment rejected: token=s3cr3t"),
		"failed":   releaseAnswer("False", "DeploymentFailed", "Failed: password=s3cr3t"),
	} {
		t.Run(name, func(t *testing.T) {
			g := newGateFixture(t)
			g.run(t, triggerPoll)
			g.f.setRelease("cache", answer)
			g.r.CheckApproval(t.Context(), g.b.Name)
			g.r.notifier.Wait(t.Context())
			bodies := g.rc.received()
			if len(bodies) != 2 {
				t.Fatalf("notifications %q", bodies)
			}
			if strings.Contains(bodies[1], "s3cr3t") {
				t.Fatalf("the secret is in the notification: %s", bodies[1])
			}
		})
	}
}

// probeOnApply runs probe when the apply of a stack is sent, then answers
// as its client does.
type probeOnApply struct {
	APIClient
	probe func()
}

func (p *probeOnApply) API(ctx context.Context, method, path string, body []byte) (int, string, error) {
	if method+" "+path == applyCall || strings.HasPrefix(method+" "+path, applyCall+"?") {
		p.probe()
	}
	return p.APIClient.API(ctx, method, path, body)
}

// The status names the stack of a binding once the run knows it, before
// its first apply ends: gitops cancel and cancel_on_shutdown find the
// operation of the stack there (doc/errors.md 2.12).
func TestReconciler_TheStackIsInTheStatusDuringTheFirstApply(t *testing.T) {
	f := &fakeNorca{}
	store := &MemoryStore{}
	var during string
	r := NewReconciler(nil, &probeOnApply{APIClient: f, probe: func() {
		b := *unsignedBinding(t, config.GitOpsModeApply)
		if st, err := store.Load(context.Background(), &b); err == nil {
			during = st.Stack
		}
	}}, time.Hour)
	t.Cleanup(r.Close)
	r.SetStore(store)
	r.head = func(context.Context, *FetchOptions) (string, error) { return sha, nil }
	b := *unsignedBinding(t, config.GitOpsModeApply)
	r.RegisterBinding(b)

	if err := r.ReconcileBinding(t.Context(), b.Name, TriggerManual, &WebhookEvent{Branch: "main", CommitSHA: sha}); err != nil {
		t.Fatal(err)
	}
	if f.count(applyCall) == 0 {
		t.Fatalf("no apply: %v", f.called())
	}
	if during != "demo" {
		t.Fatalf("the status named the stack %q during the apply", during)
	}
}

// The writes of the reconciler that another writer came before are made again, and
// what the check says and sends follows the status of the write that counts.
func TestReconciler_ApprovalsAfterAnotherWriter(t *testing.T) {
	const reads = "GET /v1/rigger/releases/cache"
	t.Run("the other writer brought the deployments", func(t *testing.T) {
		g := newGateFixture(t)
		g.run(t, triggerPoll)
		waits := g.status(t)
		if _, err := g.store.Change(t.Context(), &g.b, func(st *BindingStatus) { st.ApprovalCommit = "older" }); err != nil {
			t.Fatal(err)
		}
		g.r.SetStore(&racingStore{MemoryStore: g.store, other: func(st *BindingStatus) { st.ApprovalCommit = sha }})
		g.f.setRelease("cache", deployed)
		g.r.checkApproval(t.Context(), g.r.prepare(t.Context(), g.b), waits, triggerApproval)
		if got := g.events(t); len(got) != 2 || !strings.HasPrefix(got[1], "applied: ") || g.status(t).Phase != PhaseInSync {
			t.Fatalf("notifications %q, status %+v", got, g.status(t))
		}
	})
	t.Run("the other writer decided before the poll", func(t *testing.T) {
		g := newGateFixture(t)
		g.run(t, triggerPoll)
		g.r.SetStore(&racingStore{MemoryStore: g.store, other: (*BindingStatus).Approved})
		before := g.f.count(reads)
		g.r.PollOnce(t.Context(), g.b.Name)
		if n := g.f.count(reads) - before; n != 0 || g.status(t).Phase != PhaseInSync {
			t.Fatalf("%d reads of a release that waits no more, status %+v", n, g.status(t))
		}
	})
	t.Run("the other writer started a run before the drift check", func(t *testing.T) {
		r, api, store, b, rc := driftGateFixture(t, cacheListed("Unknown", reasonAwaitingApproval))
		api.setRelease("cache", awaiting)
		r.SetStore(&racingStore{MemoryStore: store, other: func(st *BindingStatus) { st.Phase = PhaseApplying }})
		r.CheckDrift(t.Context(), b.Name)
		r.notifier.Wait(t.Context())
		if got := rc.received(); len(got) != 0 {
			t.Fatalf("notifications %q", got)
		}
	})
}
