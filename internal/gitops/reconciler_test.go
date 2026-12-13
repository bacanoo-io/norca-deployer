// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/fedverify"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

func TestReconcilerRegisterAndLock(t *testing.T) {
	rec := NewReconciler(NewRingLogger(10), &fakeNorca{}, 0)
	defer rec.Close()

	rec.RegisterBinding(config.GitOpsBinding{
		Name:      "test-app",
		Namespace: "apps",
		Forgejo: &config.RepoConfig{
			URL:    "https://forgejo.internal/org/test-env.git",
			Branch: "main",
		},
	})

	if len(rec.bindings) != 1 {
		t.Fatalf("expected 1 binding, got %d", len(rec.bindings))
	}
	if rec.debounce != DefaultDebounce {
		t.Fatalf("debounce %s", rec.debounce)
	}
}

// Two bindings of one stack directory in one namespace and region run one
// after the other; another directory, namespace or region is another stack.
func TestStackKey(t *testing.T) {
	binding := func(url, subpath, namespace, region string) *config.GitOpsBinding {
		return &config.GitOpsBinding{Namespace: namespace, Region: region, Forgejo: &config.RepoConfig{URL: url, Subpath: subpath}}
	}
	base := stackKey(binding("https://git.example/o/r.git", "stacks/a", "ns", "eu"))
	for name, tc := range map[string]struct {
		b    *config.GitOpsBinding
		same bool
	}{
		"the same":           {binding("https://git.example/o/r.git", "stacks/a", "ns", "eu"), true},
		"other credentials":  {binding("https://token@git.example/O/R", "/stacks/a/", "ns", "eu"), true},
		"another directory":  {binding("https://git.example/o/r.git", "stacks/b", "ns", "eu"), false},
		"another namespace":  {binding("https://git.example/o/r.git", "stacks/a", "other", "eu"), false},
		"another region":     {binding("https://git.example/o/r.git", "stacks/a", "ns", "us"), false},
		"another repository": {binding("https://git.example/o/s.git", "stacks/a", "ns", "eu"), false},
		"another host":       {binding("https://other.example/o/r.git", "stacks/a", "ns", "eu"), false},
	} {
		if got := stackKey(tc.b) == base; got != tc.same {
			t.Errorf("%s: the same stack %t, want %t", name, got, tc.same)
		}
	}
}

// secretDriftAPI is a cluster whose stack demo owns three drifted
// releases: cache (a job), vol (the secrets of a CSI volume) and sso (the
// client secret of an auth method).
func secretDriftAPI() *driftAPI {
	owned := func(name string) string {
		return `{"Namespace":"production","Name":"` + name + `","Spec":{"owner":{"kind":"stack","namespace":"production","name":"demo"}},"Status":{"revision":3}}`
	}

	return &driftAPI{fakeNorca: &fakeNorca{}, releases: "[" + owned("cache") + "," + owned("vol") + "," + owned("sso") + "]", drift: map[string]string{
		"cache": `{"Drifted":true,"Resources":[{"type":"job","name":"cache","reason":"modified"}]}`,
		"vol":   `{"Drifted":true,"Resources":[{"type":"volume","name":"data","reason":"modified"},{"type":"job","name":"db","reason":"modified"}]}`,
		"sso":   `{"Drifted":true,"Resources":[{"type":"acl-auth-method","name":"sso-oidc","reason":"modified"}]}`,
	}}
}

// healLog is the entries of the heals of a binding's log, one per line.
func healLog(r *Reconciler, binding string) string {
	var lines []string
	for _, e := range r.logger.Tail(100, binding) {
		if e.Trigger == triggerHeal {
			lines = append(lines, e.Phase+" "+e.Details+" "+e.Error)
		}
	}

	return strings.Join(lines, "\n")
}

// fakeHealer is a tree applier that heals every drift and records the
// heals it is asked for.
type fakeHealer struct {
	mu    sync.Mutex
	heals []fakeHeal
	err   error
}

// fakeHeal is a call of HealTree: the commit fetched, its files and the
// drifted releases.
type fakeHeal struct {
	commit   string
	files    []string
	releases []string
}

func (f *fakeHealer) ApplyTree(context.Context, *config.GitOpsBinding, *FetchResult, *Origin, APIClient, func(Event), *IsolationCheck) (*Result, error) {
	return nil, errors.New("not a run")
}

func (f *fakeHealer) HealAllowed(*config.GitOpsBinding, []DriftedRelease) (bool, error) {
	return true, nil
}

func (f *fakeHealer) HealTree(_ context.Context, _ *config.GitOpsBinding, fetched *FetchResult, _ *Origin, _ APIClient, _ func(Event),
	_ *IsolationCheck, drifted []DriftedRelease,
) (*Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	h := fakeHeal{commit: fetched.CommitSHA, files: slices.Sorted(maps.Keys(fetched.Files))}
	for _, d := range drifted {
		h.releases = append(h.releases, d.Namespace+"/"+d.Release)
	}
	f.heals = append(f.heals, h)
	if f.err != nil {
		return nil, f.err
	}

	return &Result{Outcome: OutcomeApplied, Commit: fetched.CommitSHA, Operation: "op-heal"}, nil
}

func (f *fakeHealer) calls() []fakeHeal {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.heals)
}

// treeDecider is a tree applier that heals every drift but can't apply a
// tree again to heal it.
type treeDecider struct{ treeApplierFunc }

func (treeDecider) HealAllowed(*config.GitOpsBinding, []DriftedRelease) (bool, error) {
	return true, nil
}

// fedReconciler is a reconciler of norca-gitops on api with the federation
// binding b registered, its status in store.
func fedReconciler(t *testing.T, api APIClient, b *config.GitOpsBinding, store StatusStore, logger *RingLogger) *Reconciler {
	t.Helper()

	r := NewReconciler(logger, api, time.Millisecond)
	r.SetStore(store)
	r.SetFederationVerifier(fedverify.Verify)
	t.Cleanup(r.Close)
	r.RegisterBinding(*b)

	return r
}

// fedApplies are the PruneGuarded switches of the applies api got, in their
// order.
func fedApplies(api *fakeNorca) []bool {
	var out []bool
	for _, req := range api.asked() {
		if strings.HasPrefix(req.Path, "/v1/rigger/stack/apply") {
			out = append(out, req.PruneGuarded)
		}
	}

	return out
}

// served waits until the status in store names the requests of req served,
// none of them pending, and the binding is idle.
func served(t *testing.T, r *Reconciler, store StatusStore, b *config.GitOpsBinding, req RunRequest) *BindingStatus {
	t.Helper()

	var st *BindingStatus

	waitFor(t, func() bool {
		var err error
		st, err = store.Load(t.Context(), b)

		return err == nil && (req.Sync == "" || st.SyncRequestServed == req.Sync) &&
			(req.PruneGuarded == "" || st.PruneGuardedRequestServed == req.PruneGuarded) && !st.pendingRequest().asks()
	})
	waitIdle(t, r, b.Name)

	return st
}

// ask has r take the request, and fails the test when no run is scheduled
// for it.
func ask(t *testing.T, r *Reconciler, b *config.GitOpsBinding, req RunRequest) {
	t.Helper()

	if ok, err := r.ScheduleRequest(t.Context(), b.Name, req); err != nil || !ok {
		t.Fatalf("%s was not scheduled: %v", req, err)
	}
}

// settledAt waits until the binding is idle in the phase, and returns its
// status.
func settledAt(t *testing.T, r *Reconciler, store StatusStore, b *config.GitOpsBinding, phase string) *BindingStatus {
	t.Helper()

	var st *BindingStatus

	waitFor(t, func() bool {
		var err error
		st, err = store.Load(t.Context(), b)

		return err == nil && st.Phase == phase && !r.active(b.Name)
	})

	return st
}

// testClock is the clock of a reconciler that a test moves ahead.
type testClock struct{ ahead atomic.Int64 }

func (c *testClock) now() time.Time { return time.Now().Add(time.Duration(c.ahead.Load())) }

// arrive has the servers hold the package from now on.
func (f *fakeNorca) arrive(p fedPackage) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.packages[p.pointer.Object] = p.envelope
}

// setLineage sets the lineage GET /v1/federation/current answers.
func (f *fakeNorca) setLineage(lineage string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.lineage = lineage
}

// A request of a person is pending in the status until a run ended it: a run
// that fails at the fetch because the pointer came before the package is
// retried, and the retry, which a poll starts, still applies the first
// package (sync) and still prunes what is held (prune-guarded).
func TestReconciler_RequestCarriedByTheRetry(t *testing.T) {
	for name, req := range map[string]RunRequest{
		"sync":          {Sync: "s1"},
		"prune-guarded": {PruneGuarded: "p1"},
	} {
		t.Run(name, func(t *testing.T) {
			key := newFedKey(t)
			pkg := signedPackage(t, key, 1, 1, fedStackFiles("a"), "")
			api := fedNorca(pkg)
			api.packages = map[string][]byte{} // the pointer came first
			b := federationBinding(false, key.publicPEM)
			store := &MemoryStore{}
			if req.PruneGuarded != "" {
				// A prune is asked of a package whose plan the status shows;
				// the servers do not hold it now.
				if err := store.Save(t.Context(), b, plannedStatus(b, pkg)); err != nil {
					t.Fatal(err)
				}
			}
			r := fedReconciler(t, api, b, store, nil)
			clock := &testClock{}
			r.now = clock.now

			ask(t, r, b, req)

			st := settledAt(t, r, store, b, PhaseFailed)
			if !st.Retryable || st.pendingRequest() != req || st.SyncRequestServed != "" || st.PruneGuardedRequestServed != "" {
				t.Fatalf("status %+v; want a failure that is retried, with %s pending", st, req)
			}

			// The reconcile of the Binding sees the request unserved again:
			// the retry has its time, no run is started for it.
			if ok, err := r.ScheduleRequest(t.Context(), b.Name, req); err != nil || ok {
				t.Fatalf("scheduled %v, err %v before the retry; want no run", ok, err)
			}

			api.arrive(pkg)
			clock.ahead.Store(int64(time.Hour))
			r.PollOnce(t.Context(), b.Name)

			st = served(t, r, store, b, req)
			if st.LastAppliedCommit != revisionOf(pkg) || st.Phase != PhaseInSync {
				t.Fatalf("status %+v; want %s applied by the retry", st, revisionOf(pkg))
			}
			if got := fedApplies(api); !slices.Equal(got, []bool{req.PruneGuarded != ""}) {
				t.Fatalf("PruneGuarded of the applies %v", got)
			}

			if ok, err := r.ScheduleRequest(t.Context(), b.Name, req); err != nil || ok {
				t.Fatalf("scheduled %v, err %v for a served request", ok, err)
			}
		})
	}
}

// A run that fails and is not retried ends the requests it carried: the
// refusal is their answer, and the next run of the binding is not a
// person's.
func TestReconciler_RequestEndsWithARefusal(t *testing.T) {
	key, other := newFedKey(t), newFedKey(t)
	pkg := signedPackage(t, other, 1, 1, fedStackFiles("a"), "")
	api := fedNorca(pkg)
	b := federationBinding(false, key.publicPEM)
	store := &MemoryStore{}
	r := fedReconciler(t, api, b, store, nil)

	req := RunRequest{Sync: "s1", PruneGuarded: "p1"}
	ask(t, r, b, req)

	st := served(t, r, store, b, req)
	if st.Phase != PhaseFailed || st.Retryable {
		t.Fatalf("status %+v; want a failure that is not retried", st)
	}

	// The package signed by the trusted key: the binding applied nothing
	// yet, and nobody asks any more, so its run only plans.
	next := signedPackage(t, key, 1, 2, fedStackFiles("b"), "")
	api.arrive(next)
	api.mu.Lock()
	api.pointer = &next.pointer
	api.mu.Unlock()

	r.PollOnce(t.Context(), b.Name)
	st = settledAt(t, r, store, b, PhaseOutOfSync)
	if st.LastGoodCommit != revisionOf(next) || len(fedApplies(api)) != 0 {
		t.Fatalf("status %+v, applies %v; want the package planned only", st, fedApplies(api))
	}
}

// A request outlives the reconciler that took it: a run that never started
// (the operator stopped in the debounce window, or lost its lease) leaves it
// pending, and the run of the next reconciler carries it, whether its poll or
// the reconcile of the Binding starts it.
func TestReconciler_RequestSurvivesARestart(t *testing.T) {
	for _, by := range []string{"poll", "reconcile"} {
		t.Run(by, func(t *testing.T) {
			key := newFedKey(t)
			pkg := signedPackage(t, key, 1, 1, fedStackFiles("a"), "")
			api := fedNorca(pkg)
			b := federationBinding(false, key.publicPEM)
			store := &MemoryStore{}
			// The package is planned, and its last run failed: a poll runs
			// it again.
			was := plannedStatus(b, pkg)
			was.Phase, was.LastFailedCommit, was.Retryable = PhaseFailed, revisionOf(pkg), true
			if err := store.Save(t.Context(), b, was); err != nil {
				t.Fatal(err)
			}

			first := NewReconciler(nil, api, time.Hour)
			first.SetStore(store)
			first.SetFederationVerifier(fedverify.Verify)
			first.RegisterBinding(*b)

			req := RunRequest{Sync: "s1", PruneGuarded: "p1"}
			ask(t, first, b, req)
			first.Close()

			st, err := store.Load(t.Context(), b)
			if err != nil || st.pendingRequest() != req || !st.LastRun.IsZero() {
				t.Fatalf("status %+v, err %v; want %s pending and no run", st, err, req)
			}

			r := fedReconciler(t, api, b, store, nil)
			if by == "poll" {
				r.PollOnce(t.Context(), b.Name)
			} else {
				ask(t, r, b, req)
			}

			st = served(t, r, store, b, req)
			if st.LastAppliedCommit != revisionOf(pkg) {
				t.Fatalf("status %+v; want %s applied", st, revisionOf(pkg))
			}
			if got := fedApplies(api); !slices.Equal(got, []bool{true}) {
				t.Fatalf("PruneGuarded of the applies %v; want one apply with it", got)
			}
		})
	}
}

// A request that has a run is not run twice, and a served one not again: the
// reconciles of a Binding see it unserved until its run ended. A sync asked
// with a served prune-guarded request runs without PruneGuarded, and a new
// request is taken.
func TestReconciler_ScheduleRequestRunsARequestOnce(t *testing.T) {
	key := newFedKey(t)
	pkg := signedPackage(t, key, 1, 1, fedStackFiles("a"), "")
	api := fedNorca(pkg)
	b := federationBinding(false, key.publicPEM)
	store := &MemoryStore{}
	if err := store.Save(t.Context(), b, plannedStatus(b, pkg)); err != nil {
		t.Fatal(err)
	}
	r := NewReconciler(nil, api, 50*time.Millisecond)
	r.SetStore(store)
	r.SetFederationVerifier(fedverify.Verify)
	t.Cleanup(r.Close)
	r.RegisterBinding(*b)

	p1 := RunRequest{PruneGuarded: "p1"}
	ask(t, r, b, p1)

	// Its run waits in the debounce window.
	if ok, err := r.ScheduleRequest(t.Context(), b.Name, p1); err != nil || ok {
		t.Fatalf("scheduled %v, err %v; p1 has its run", ok, err)
	}
	served(t, r, store, b, p1)

	if ok, err := r.ScheduleRequest(t.Context(), b.Name, p1); err != nil || ok || r.active(b.Name) {
		t.Fatalf("scheduled %v, err %v; p1 is served", ok, err)
	}

	ask(t, r, b, RunRequest{Sync: "s1", PruneGuarded: "p1"})
	served(t, r, store, b, RunRequest{Sync: "s1"})

	ask(t, r, b, RunRequest{Sync: "s1", PruneGuarded: "p2"})
	served(t, r, store, b, RunRequest{PruneGuarded: "p2"})

	if got := fedApplies(api); !slices.Equal(got, []bool{true, false, true}) {
		t.Fatalf("PruneGuarded of the applies %v; want p1's, the sync's without it, p2's", got)
	}
}

// failingStore is a status store whose writes fail while fail says so of the
// status; with landed, the failed write is kept all the same (the answer of
// the servers was lost).
type failingStore struct {
	StatusStore
	fail   func(st *BindingStatus) bool
	landed bool
	on     atomic.Bool
}

func (s *failingStore) Save(ctx context.Context, b *config.GitOpsBinding, st *BindingStatus) error {
	if !s.on.Load() || !s.fail(st) {
		return s.StatusStore.Save(ctx, b, st)
	}

	if s.landed {
		if err := s.StatusStore.Save(ctx, b, st); err != nil {
			return err
		}
	}

	return errors.New("the status store is unavailable")
}

// A request that is not recorded as pending runs nothing: ScheduleRequest
// fails, and nothing prunes for a request the status does not hold. When the
// write was kept though its answer was lost, the request is pending, and the
// next reconcile of the Binding runs it.
func TestReconciler_RequestNotRecorded(t *testing.T) {
	for name, landed := range map[string]bool{"the write is lost": false, "the answer of the write is lost": true} {
		t.Run(name, func(t *testing.T) {
			key := newFedKey(t)
			pkg := signedPackage(t, key, 1, 1, fedStackFiles("a"), "")
			api := fedNorca(pkg)
			b := federationBinding(false, key.publicPEM)
			store := &failingStore{StatusStore: &MemoryStore{}, landed: landed,
				fail: func(st *BindingStatus) bool { return st.pendingRequest().asks() }}
			if err := store.Save(t.Context(), b, plannedStatus(b, pkg)); err != nil {
				t.Fatal(err)
			}
			store.on.Store(true)
			r := fedReconciler(t, api, b, store, nil)

			req := RunRequest{Sync: "s1", PruneGuarded: "p1"}
			if ok, err := r.ScheduleRequest(t.Context(), b.Name, req); err == nil || ok || r.active(b.Name) {
				t.Fatalf("scheduled %v, err %v; want an error and no run", ok, err)
			}

			st, err := store.Load(t.Context(), b)
			if err != nil || st.pendingRequest().asks() != landed || len(api.called()) != 0 {
				t.Fatalf("status %+v, err %v, calls %v", st, err, api.called())
			}

			// The reconcile of the Binding is made again.
			store.on.Store(false)
			ask(t, r, b, req)
			served(t, r, store, b, req)

			if got := fedApplies(api); !slices.Equal(got, []bool{true}) {
				t.Fatalf("PruneGuarded of the applies %v; want one apply with it", got)
			}
		})
	}
}

// A run whose end is not written leaves its requests pending, with the rest
// of what it did: the next reconcile of the Binding runs them again, and the
// status then names them served. When only the answer of the write was lost,
// the requests are served and nothing runs again.
func TestReconciler_RequestServedWriteFails(t *testing.T) {
	for name, landed := range map[string]bool{"the write is lost": false, "the answer of the write is lost": true} {
		t.Run(name, func(t *testing.T) {
			key := newFedKey(t)
			pkg := signedPackage(t, key, 1, 1, fedStackFiles("a"), "")
			api := fedNorca(pkg)
			b := federationBinding(false, key.publicPEM)
			store := &failingStore{StatusStore: &MemoryStore{}, landed: landed,
				fail: func(st *BindingStatus) bool { return st.PruneGuardedRequestServed != "" }}
			if err := store.Save(t.Context(), b, plannedStatus(b, pkg)); err != nil {
				t.Fatal(err)
			}
			store.on.Store(true)
			logger := NewRingLogger(100)
			r := fedReconciler(t, api, b, store, logger)

			req := RunRequest{PruneGuarded: "p1"}
			ask(t, r, b, req)
			waitFor(t, func() bool {
				return slices.ContainsFunc(logger.All(), func(e LogEntry) bool {
					return e.Phase == "WARN" && strings.Contains(e.Details, "status was not written")
				})
			})
			waitIdle(t, r, b.Name)
			store.on.Store(false)

			ok, err := r.ScheduleRequest(t.Context(), b.Name, req)
			if err != nil || ok == landed {
				t.Fatalf("scheduled %v, err %v; want a second run only when the write was lost", ok, err)
			}
			served(t, r, store, b, req)

			want := []bool{true, true}
			if landed {
				want = []bool{true}
			}
			if got := fedApplies(api); !slices.Equal(got, want) {
				t.Fatalf("PruneGuarded of the applies %v; want %v", got, want)
			}
		})
	}
}

// A paused binding does not run: a request asked of it is served without a
// run, and a pause ends the requests that were pending, so that no run after
// the pause carries what was asked before it.
func TestReconciler_RequestOfAPausedBinding(t *testing.T) {
	key := newFedKey(t)
	pkg := signedPackage(t, key, 1, 1, fedStackFiles("a"), "")
	api := fedNorca(pkg)
	api.packages = map[string][]byte{}
	b := federationBinding(false, key.publicPEM)
	store := &MemoryStore{}
	if err := store.Save(t.Context(), b, plannedStatus(b, pkg)); err != nil {
		t.Fatal(err)
	}
	r := fedReconciler(t, api, b, store, nil)

	// Pending, as its run failed and is retried; then the pause.
	p1 := RunRequest{PruneGuarded: "p1"}
	ask(t, r, b, p1)
	settledAt(t, r, store, b, PhaseFailed)

	st, err := r.SetPaused(t.Context(), b.Name, true, "maintenance")
	if err != nil || st.pendingRequest().asks() || st.PruneGuardedRequestServed != "p1" {
		t.Fatalf("status %+v, err %v; want p1 ended by the pause", st, err)
	}

	// Asked while paused.
	p2 := RunRequest{Sync: "s2", PruneGuarded: "p2"}
	ask(t, r, b, p2)
	served(t, r, store, b, p2)

	api.arrive(pkg)
	if _, err := r.SetPaused(t.Context(), b.Name, false, ""); err != nil {
		t.Fatal(err)
	}
	r.PollOnce(t.Context(), b.Name)

	// Nobody asks any more: whatever runs prunes nothing.
	waitIdle(t, r, b.Name)
	if st, err := store.Load(t.Context(), b); err != nil || st.pendingRequest().asks() {
		t.Fatalf("status %+v, err %v; want no request pending", st, err)
	}
	noPrune(t, api)
}

// A rollback can't restore the write-only secrets of a CSI volume or an
// auth method (a revision holds none), and would hide their drift: the
// servers record the changed secrets as the release's. A stack binding
// leaves such a release drifted and says so, and rolls back the others; a
// tree binding applies the stacks of such releases again from its last
// good commit, which resolves and sends the secrets.
func TestReconciler_HealWriteOnlySecrets(t *testing.T) {
	good := strings.Repeat("b", 40)
	treeSrv := newTarballServerOf(t, map[string]string{"r/cluster/workbook.hcl": "workbook {}", "r/cluster/global/x.namespace.hcl": `namespace "x" {}`})
	stackSrv := newTarballServer(t)

	stackBinding := config.GitOpsBinding{Name: "stack", Namespace: "production", Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply, Drift: config.GitOpsDriftHeal},
		Forgejo: &config.RepoConfig{URL: stackSrv + "/o/r.git"}}
	treeBinding := config.GitOpsBinding{Name: "tree", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply, Heal: []string{"all"}},
		Forgejo: &config.RepoConfig{URL: treeSrv + "/o/r.git", Branch: "main", Subpath: "cluster"}}
	treeStatus := func() *BindingStatus {
		return &BindingStatus{Stacks: []StackOutcome{{Stack: "demo", Namespace: "production"}}, Phase: PhaseInSync, HealPending: true}
	}

	// heal runs a heal of the binding, whose status is st with the good
	// commit.
	heal := func(t *testing.T, r *Reconciler, b config.GitOpsBinding, st *BindingStatus) error {
		t.Helper()

		store := &MemoryStore{}
		r.SetStore(store)
		r.RegisterBinding(b)
		st.Binding, st.LastGoodCommit = b.Name, good
		if err := store.Save(t.Context(), &b, st); err != nil {
			t.Fatal(err)
		}

		return r.ReconcileBinding(t.Context(), b.Name, triggerHeal, &WebhookEvent{Branch: "main", CommitSHA: good})
	}

	t.Run("stack binding", func(t *testing.T) {
		api := secretDriftAPI()
		r := NewReconciler(nil, api, time.Hour)
		t.Cleanup(r.Close)

		if err := heal(t, r, stackBinding, &BindingStatus{Stack: "demo"}); err != nil {
			t.Fatal(err)
		}

		log := healLog(r, "stack")
		if got := api.rolledBack(); !slices.Equal(got, []string{"production/cache@3"}) {
			t.Fatalf("rollbacks %v\n%s", got, log)
		}
		for _, want := range []string{
			"release production/sso not healed: the secrets of acl-auth-method sso-oidc changed; a revision holds no secrets, only an apply that sends them restores them",
			"release production/vol not healed: the secrets of volume data changed",
			"SUCCESS the drift is healed: production/cache,",
		} {
			if !strings.Contains(log, want) {
				t.Errorf("the log has no %q:\n%s", want, log)
			}
		}
		if n := api.count(planCall); n != 0 {
			t.Errorf("%d plans", n)
		}
	})

	t.Run("stack binding with secret drift only", func(t *testing.T) {
		api := secretDriftAPI()
		delete(api.drift, "cache")
		r := NewReconciler(nil, api, time.Hour)
		t.Cleanup(r.Close)

		if err := heal(t, r, stackBinding, &BindingStatus{Stack: "demo", HealPending: true, Phase: PhaseInSync}); err != nil {
			t.Fatal(err)
		}

		log := healLog(r, "stack")
		if got := api.rolledBack(); len(got) != 0 || !strings.Contains(log, "SKIPPED Nothing healed") || !strings.Contains(log, "production/vol not healed") {
			t.Fatalf("rollbacks %v\n%s", got, log)
		}
		if st, _ := r.Status(t.Context(), "stack"); st.HealPending || st.Phase != PhaseInSync {
			t.Fatalf("status %+v", st)
		}
	})

	t.Run("tree binding", func(t *testing.T) {
		api := secretDriftAPI()
		healer := &fakeHealer{}
		r := NewReconciler(nil, api, time.Hour)
		r.SetTreeApplier(healer)
		t.Cleanup(r.Close)

		if err := heal(t, r, treeBinding, treeStatus()); err != nil {
			t.Fatal(err)
		}

		log := healLog(r, "tree")
		if got := api.rolledBack(); !slices.Equal(got, []string{"production/cache@3"}) {
			t.Fatalf("rollbacks %v\n%s", got, log)
		}
		calls := healer.calls()
		if len(calls) != 1 || calls[0].commit != good || !slices.Equal(calls[0].releases, []string{"production/sso", "production/vol"}) ||
			!slices.Contains(calls[0].files, "workbook.hcl") {
			t.Fatalf("heals %+v\n%s", calls, log)
		}
		for _, want := range []string{
			"release production/vol applied again from commit " + good[:12] + " with the secrets of the workbook",
			"SUCCESS the drift is healed: production/cache, production/sso, production/vol",
		} {
			if !strings.Contains(log, want) {
				t.Errorf("the log has no %q:\n%s", want, log)
			}
		}
		if strings.Contains(log, "not healed") {
			t.Errorf("a release is not healed:\n%s", log)
		}
		if st, _ := r.Status(t.Context(), "tree"); st.HealPending || st.Phase != PhaseInSync || st.LastError != "" {
			t.Fatalf("status %+v", st)
		}
	})

	t.Run("tree binding whose heal fails", func(t *testing.T) {
		api := secretDriftAPI()
		healer := &fakeHealer{err: errors.New("blocked: a heal applies only the drifted releases again")}
		r := NewReconciler(nil, api, time.Hour)
		r.SetTreeApplier(healer)
		t.Cleanup(r.Close)

		err := heal(t, r, treeBinding, treeStatus())
		if err == nil || !strings.Contains(err.Error(), "a heal applies only") {
			t.Fatalf("heal: %v", err)
		}
		if st, _ := r.Status(t.Context(), "tree"); !strings.Contains(st.LastError, "a heal applies only") || st.Phase != PhaseInSync {
			t.Fatalf("status %+v", st)
		}
	})

	t.Run("tree applier that can't heal", func(t *testing.T) {
		api := secretDriftAPI()
		r := NewReconciler(nil, api, time.Hour)
		r.SetTreeApplier(treeDecider{})
		t.Cleanup(r.Close)

		if err := heal(t, r, treeBinding, treeStatus()); err != nil {
			t.Fatal(err)
		}

		log := healLog(r, "tree")
		if got := api.rolledBack(); !slices.Equal(got, []string{"production/cache@3"}) || !strings.Contains(log, "release production/vol not healed") {
			t.Fatalf("rollbacks %v\n%s", got, log)
		}
	})
}

// stackTokens is a tree applier whose stacks have clients of their own, as
// tree.BindingApplier with TokenRequired gives them (norca-gitops): a stack it
// has no client for is refused, never sent with the client of the run.
type stackTokens struct {
	treeDecider
	stacks  map[string]APIClient
	binding APIClient
}

func (stackTokens) StackTokens() bool { return true }

func (s stackTokens) StackClient(_ *config.GitOpsBinding, _ APIClient, stack string) (APIClient, error) {
	if c, ok := s.stacks[stack]; ok {
		return c, nil
	}

	return nil, fmt.Errorf("blocked: no token for stack %s", stack)
}

func (s stackTokens) BindingClient(*config.GitOpsBinding, APIClient) (APIClient, error) {
	if s.binding == nil {
		return nil, errors.New("blocked: no token for the binding")
	}

	return s.binding, nil
}

// recorder records the requests it passes on.
type recorder struct {
	APIClient
	mu    sync.Mutex
	calls []string
}

func (r *recorder) API(ctx context.Context, method, path string, body []byte) (int, string, error) {
	r.mu.Lock()
	r.calls = append(r.calls, method+" "+path)
	r.mu.Unlock()

	return r.APIClient.API(ctx, method, path, body)
}

func (r *recorder) called() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.calls)
}

// twoStackDriftAPI is a cluster whose stacks demo and other own a drifted
// release each: cache and db, both a job modified by hand.
func twoStackDriftAPI() *driftAPI {
	owned := func(name, stack string) string {
		return `{"Namespace":"production","Name":"` + name + `","Spec":{"owner":{"kind":"stack","namespace":"production","name":"` + stack + `"}},"Status":{"revision":3}}`
	}

	return &driftAPI{fakeNorca: &fakeNorca{}, releases: "[" + owned("cache", "demo") + "," + owned("db", "other") + "]", drift: map[string]string{
		"cache": `{"Drifted":true,"Resources":[{"type":"job","name":"cache","reason":"modified"}]}`,
		"db":    `{"Drifted":true,"Resources":[{"type":"job","name":"db","reason":"modified"}]}`,
	}}
}

// A tree binding whose stacks have tokens of their own rolls each drifted
// release back with the client of its stack, never the run's; a stack
// without a token blocks the heal before anything is rolled back.
func TestReconciler_HealRollsBackWithTheStacksToken(t *testing.T) {
	good := strings.Repeat("d", 40)
	b := config.GitOpsBinding{Name: "tree", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply, Heal: []string{"all"}},
		Forgejo: &config.RepoConfig{URL: "file:///nowhere", Branch: "main"}}

	heal := func(t *testing.T, tokens stackTokens) (*driftAPI, error) {
		t.Helper()

		api := twoStackDriftAPI()
		r := NewReconciler(nil, api, time.Hour)
		t.Cleanup(r.Close)
		r.SetTreeApplier(tokens)

		store := &MemoryStore{}
		r.SetStore(store)
		r.RegisterBinding(b)
		st := &BindingStatus{Binding: b.Name, Stacks: []StackOutcome{{Stack: "demo", Namespace: "production"}, {Stack: "other", Namespace: "production"}},
			Phase: PhaseInSync, HealPending: true, LastGoodCommit: good}
		if err := store.Save(t.Context(), &b, st); err != nil {
			t.Fatal(err)
		}

		return api, r.ReconcileBinding(t.Context(), b.Name, triggerHeal, &WebhookEvent{Branch: "main", CommitSHA: good})
	}

	t.Run("every stack has a token", func(t *testing.T) {
		demo, other := twoStackDriftAPI(), twoStackDriftAPI()
		api, err := heal(t, stackTokens{stacks: map[string]APIClient{"demo": demo, "other": other}})
		if err != nil {
			t.Fatal(err)
		}

		if got := demo.rolledBack(); !slices.Equal(got, []string{"production/cache@3"}) {
			t.Errorf("the client of demo rolled back %v", got)
		}
		if got := other.rolledBack(); !slices.Equal(got, []string{"production/db@3"}) {
			t.Errorf("the client of other rolled back %v", got)
		}
		if got := api.rolledBack(); len(got) != 0 {
			t.Errorf("the client of the run rolled back %v", got)
		}
	})

	t.Run("a stack without a token", func(t *testing.T) {
		demo := twoStackDriftAPI()
		api, err := heal(t, stackTokens{stacks: map[string]APIClient{"demo": demo}})
		if err == nil || !strings.Contains(err.Error(), "no token for stack other") {
			t.Fatalf("heal: %v", err)
		}

		if got := slices.Concat(demo.rolledBack(), api.rolledBack()); len(got) != 0 {
			t.Errorf("rolled back %v although the heal is blocked", got)
		}
	})
}

// A heal keeps the phase the binding had before it, but never Applying, which
// a stopped run or heal left behind: in sync at the good commit, else out of
// sync.
func TestReconciler_HealNeverRestoresApplying(t *testing.T) {
	good, newer := strings.Repeat("e", 40), strings.Repeat("f", 40)
	b := config.GitOpsBinding{Name: "tree", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply, Heal: []string{"all"}},
		Forgejo: &config.RepoConfig{URL: "file:///nowhere", Branch: "main"}}

	for name, tc := range map[string]struct{ seen, want string }{
		"at the good commit":  {good, PhaseInSync},
		"a newer commit seen": {newer, PhaseOutOfSync},
	} {
		t.Run(name, func(t *testing.T) {
			demo, other := twoStackDriftAPI(), twoStackDriftAPI()
			r := NewReconciler(nil, twoStackDriftAPI(), time.Hour)
			t.Cleanup(r.Close)
			r.SetTreeApplier(stackTokens{stacks: map[string]APIClient{"demo": demo, "other": other}})

			store := &MemoryStore{}
			r.SetStore(store)
			r.RegisterBinding(b)
			st := &BindingStatus{Binding: b.Name, Stacks: []StackOutcome{{Stack: "demo", Namespace: "production"}, {Stack: "other", Namespace: "production"}},
				Phase: PhaseApplying, HealPending: true, LastGoodCommit: good, LastSeenCommit: tc.seen}
			if err := store.Save(t.Context(), &b, st); err != nil {
				t.Fatal(err)
			}

			if err := r.ReconcileBinding(t.Context(), b.Name, triggerHeal, &WebhookEvent{Branch: "main", CommitSHA: good}); err != nil {
				t.Fatal(err)
			}

			got, err := store.Load(t.Context(), &b)
			if err != nil || got.Phase != tc.want {
				t.Fatalf("the phase after the heal: %+v, %v; want %s", got, err, tc.want)
			}
		})
	}
}

// operationsAPI answers the list of the operations of a namespace with one
// running operation of the stack demo, and their cancel.
type operationsAPI struct{}

func (operationsAPI) API(_ context.Context, method, path string, _ []byte) (int, string, error) {
	switch {
	case method == http.MethodGet && strings.HasPrefix(path, "/v1/objects/rigger.norca.io/Operation?"):
		return http.StatusOK, `[{"Name":"demo-1","Spec":{"stack":"demo"},"Status":{"phase":"Running"}},` +
			`{"Name":"other-1","Spec":{"stack":"other"},"Status":{"phase":"Running"}}]`, nil
	case method == http.MethodPut && strings.HasSuffix(strings.Split(path, "?")[0], "/cancel"):
		return http.StatusOK, "{}", nil
	}

	return http.StatusNotFound, "unknown path", nil
}

// A run that cancel_on_shutdown stops is cancelled stack by stack with the
// client of each stack; a stack without a token is left, never cancelled with
// the client of the run.
func TestCancelOnShutdown_UsesTheStacksClient(t *testing.T) {
	rec, _, b, _ := signedFixture(t, time.Millisecond)
	b.Tree = &config.GitOpsTree{}
	b.Policy = &config.GitOpsPolicy{CancelOnShutdown: true}
	rec.RegisterBinding(b)
	store := &MemoryStore{}
	rec.SetStore(store)
	if err := store.Save(t.Context(), &b, &BindingStatus{Binding: "b", Stacks: []StackOutcome{{Stack: "demo", Namespace: "production"}, {Stack: "other", Namespace: "production"}}}); err != nil {
		t.Fatal(err)
	}

	base, demo := &recorder{APIClient: operationsAPI{}}, &recorder{APIClient: operationsAPI{}}
	var n atomic.Int32
	started := make(chan struct{})
	rec.SetPreparer(func(ctx context.Context, b config.GitOpsBinding) (*RunSetup, error) {
		if n.Add(1) == 1 {
			// The run under way.
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return &RunSetup{Binding: b, Client: base, Tree: stackTokens{stacks: map[string]APIClient{"demo": demo}}}, nil
	})

	rec.Schedule("b", &WebhookEvent{})
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the run did not start")
	}
	rec.Close()

	if got := base.called(); len(got) != 0 {
		t.Fatalf("the client of the run was used: %v", got)
	}
	if got := demo.called(); !slices.ContainsFunc(got, func(c string) bool { return strings.HasPrefix(c, "PUT /v1/rigger/operation/demo-1/cancel") }) ||
		slices.ContainsFunc(got, func(c string) bool { return strings.Contains(c, "other-1") }) {
		t.Fatalf("the client of demo sent %v", got)
	}

	var log []string
	for _, e := range rec.logger.Tail(100, "b") {
		log = append(log, e.Phase+" "+e.Details+" "+e.Error)
	}
	if !strings.Contains(strings.Join(log, "\n"), "no token for stack other") {
		t.Fatalf("the stack without a token is not reported:\n%s", strings.Join(log, "\n"))
	}
}

// The image updates of a tree binding whose stacks have tokens of their own
// are settled with the client of each stack (the releases, jobs and
// deployments it reads) and the binding's own client (the marker), never the
// client of the run; a stack without a token is left out and reported.
func TestSettleImages_UsesTheStacksClient(t *testing.T) {
	imageHealthWait = 300 * time.Millisecond
	t.Cleanup(func() { imageHealthWait = 5 * time.Minute })

	b := &config.GitOpsBinding{Name: "shop", Namespace: "production", Tree: &config.GitOpsTree{}}
	st := &BindingStatus{Binding: "shop", Stacks: []StackOutcome{{Stack: "demo", Namespace: "production"}, {Stack: "other", Namespace: "production"}}}
	applying := ImageUpdate{Image: "acme/api", From: "1.4.2", To: "1.4.3", State: ImageApplying}

	marker := &recorder{APIClient: &imageNorca{variable: pending(applying)}}
	demo := &recorder{APIClient: &imageNorca{image: "registry.example/acme/api:1.4.3", deployment: "successful"}}
	base := &recorder{APIClient: &imageNorca{}}

	r := NewReconciler(nil, base, time.Hour)
	t.Cleanup(r.Close)
	store := &MemoryStore{}
	r.SetStore(store)
	r.RegisterBinding(*b)
	if err := store.Save(t.Context(), b, st); err != nil {
		t.Fatal(err)
	}

	var log []string
	env := &runEnv{binding: *b, client: base, tree: stackTokens{stacks: map[string]APIClient{"demo": demo}, binding: marker}}
	r.settleImages(t.Context(), env, b, "c1", nil, func(phase, details string, err error) {
		line := phase + " " + details
		if err != nil {
			line += ": " + err.Error()
		}
		log = append(log, line)
	})

	if got := base.called(); len(got) != 0 {
		t.Fatalf("the client of the run was used: %v", got)
	}
	if got := marker.APIClient.(*imageNorca); !got.deleted {
		t.Fatalf("the marker was not cleared with the binding's client; log:\n%s", strings.Join(log, "\n"))
	}
	if got := demo.called(); !slices.ContainsFunc(got, func(c string) bool { return strings.HasPrefix(c, "GET /v1/job/web/deployment") }) {
		t.Fatalf("the deployment was not read with the client of demo: %v", got)
	}
	if !strings.Contains(strings.Join(log, "\n"), "no token for stack other") {
		t.Fatalf("the stack without a token is not reported:\n%s", strings.Join(log, "\n"))
	}
}

// The heal of a tree fetches the commit it is given and hands it to the
// tree healer; a commit with a freeze file heals nothing, and a tree
// applier that can't heal is refused.
func TestRunner_HealTree(t *testing.T) {
	good := strings.Repeat("c", 40)
	b := &config.GitOpsBinding{Name: "tree", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply}}
	opts := func(srv string) *FetchOptions {
		b.Forgejo = &config.RepoConfig{URL: srv + "/o/r.git", Branch: "main", Subpath: "cluster"}
		o := FetchOptionsFor(b)
		o.CommitSHA = good

		return o
	}
	drifted := []DriftedRelease{{Stack: "demo", Namespace: "production", Release: "vol"}}

	srv := newTarballServerOf(t, map[string]string{"r/cluster/workbook.hcl": "workbook {}"})
	healer := &fakeHealer{}
	res, err := (&Runner{Client: &fakeNorca{}, Tree: healer}).HealTree(t.Context(), b, opts(srv), drifted)
	if err != nil || res.Operation != "op-heal" || len(healer.calls()) != 1 || healer.calls()[0].commit != good {
		t.Fatalf("heal: %+v, %v, %+v", res, err, healer.calls())
	}

	frozen := newTarballServerOf(t, map[string]string{"r/cluster/workbook.hcl": "workbook {}", "r/cluster/freeze": "incident 42\n"})
	if _, err := (&Runner{Client: &fakeNorca{}, Tree: healer}).HealTree(t.Context(), b, opts(frozen), drifted); err == nil ||
		!strings.Contains(err.Error(), "is frozen (incident 42)") || len(healer.calls()) != 1 {
		t.Fatalf("frozen: %v", err)
	}

	if _, err := (&Runner{Client: &fakeNorca{}, Tree: treeDecider{}}).HealTree(t.Context(), b, opts(srv), drifted); err == nil ||
		!strings.Contains(err.Error(), "only the workbook commands") {
		t.Fatalf("no healer: %v", err)
	}

	noCommit := opts(srv)
	noCommit.CommitSHA = ""
	if _, err := (&Runner{Client: &fakeNorca{}, Tree: healer}).HealTree(t.Context(), b, noCommit, drifted); err == nil ||
		!strings.Contains(err.Error(), "names no commit") {
		t.Fatalf("no commit: %v", err)
	}
}

// point has the pointer of the region name the package from now on.
func (f *fakeNorca) point(p fedPackage) {
	f.mu.Lock()
	defer f.mu.Unlock()

	ptr := p.pointer
	f.pointer = &ptr
}

// A request is a person's answer to what the status showed: the package of
// the pointer of that time. A request that is still pending when the pointer
// names another package (its run waited for a package that was not mirrored
// yet) is not carried over to it: the run of the new package applies as the
// policy says, prunes nothing that is held, and ends the request, and the
// status says that it has to be asked again.
func TestReconciler_RequestBoundToItsPackage(t *testing.T) {
	for name, tc := range map[string]struct {
		req  RunRequest
		mode string
	}{
		// A prune-guarded request is for the package of a plan the status
		// shows (TestReconciler_PruneGuardedOnlyForThePlannedPackage).
		"sync of a plan-only": {RunRequest{Sync: "s1"}, config.GitOpsModePlanOnly},
		"sync, applied":       {RunRequest{Sync: "s1"}, config.GitOpsModeApply},
	} {
		t.Run(name, func(t *testing.T) {
			key := newFedKey(t)
			first := signedPackage(t, key, 1, 1, fedStackFiles("a"), "")
			second := signedPackage(t, key, 1, 2, fedStackFiles("b"), "")
			third := signedPackage(t, key, 1, 3, fedStackFiles("c"), "")
			api := fedNorca(first, third, second) // the pointer names 1.2
			delete(api.packages, second.pointer.Object)

			b := federationBinding(false, key.publicPEM).WithMode(tc.mode)
			store := &MemoryStore{}
			if err := store.Save(t.Context(), b, appliedStatus(b, first)); err != nil {
				t.Fatal(err)
			}
			r := fedReconciler(t, api, b, store, nil)
			clock := &testClock{}
			r.now = clock.now

			// The status shows 1.2, whose package the region waits for.
			r.PollOnce(t.Context(), b.Name)
			if st := settledAt(t, r, store, b, PhaseFailed); st.LastSeenCommit != revisionOf(second) || st.Waits != 1 {
				t.Fatalf("status %+v; want a wait for %s", st, revisionOf(second))
			}

			ask(t, r, b, tc.req)
			waitFor(t, func() bool {
				st, err := store.Load(t.Context(), b)

				return err == nil && st.Waits == 2 && !r.active(b.Name)
			})
			if st := settledAt(t, r, store, b, PhaseFailed); st.pendingRequest() != tc.req || st.SyncRequestCommit != revisionOf(second) {
				t.Fatalf("status %+v; want %s pending for %s", st, tc.req, revisionOf(second))
			}

			// The pointer moves on before 1.2 ever arrived.
			api.point(third)
			clock.ahead.Store(int64(time.Hour))
			r.PollOnce(t.Context(), b.Name)

			st := served(t, r, store, b, tc.req)
			for _, want := range []string{"ask again", revisionOf(second), revisionOf(third)} {
				if !strings.Contains(st.RequestEnded, want) {
					t.Fatalf("requestEnded %q; want %q in it", st.RequestEnded, want)
				}
			}

			wantApplies := []bool{false} // the policy applies 1.3, without a prune of what is held
			wantApplied := revisionOf(third)
			if tc.mode == config.GitOpsModePlanOnly {
				wantApplies, wantApplied = nil, revisionOf(first)
			}
			if got := fedApplies(api); !slices.Equal(got, wantApplies) || st.LastAppliedCommit != wantApplied {
				t.Fatalf("PruneGuarded of the applies %v, applied %s; want %v and %s", got, st.LastAppliedCommit, wantApplies, wantApplied)
			}
			for _, p := range api.asked() {
				if p.PruneGuarded {
					t.Fatalf("%s was asked with PruneGuarded for a package nobody asked it for", p.Path)
				}
			}

			// A new request, for the package the status shows now, counts.
			again := RunRequest{Sync: tc.req.Sync + "b", PruneGuarded: tc.req.PruneGuarded}
			if again.PruneGuarded != "" {
				again.PruneGuarded += "b"
			}
			if tc.req.Sync == "" {
				again.Sync = ""
			}
			ask(t, r, b, again)
			if st := served(t, r, store, b, again); st.RequestEnded != "" || st.LastGoodCommit != revisionOf(third) {
				t.Fatalf("status %+v; want the new request served for %s", st, revisionOf(third))
			}
		})
	}
}

// A request taken before the status showed any pointer is bound by the first
// run that reads one, and to no later one.
func TestReconciler_RequestBoundByItsFirstRun(t *testing.T) {
	key := newFedKey(t)
	first := signedPackage(t, key, 1, 1, fedStackFiles("a"), "")
	second := signedPackage(t, key, 1, 2, fedStackFiles("b"), "")
	api := fedNorca(second, first) // the pointer names 1.1
	delete(api.packages, first.pointer.Object)

	b := federationBinding(false, key.publicPEM)
	store := &MemoryStore{}
	r := fedReconciler(t, api, b, store, nil)
	clock := &testClock{}
	r.now = clock.now

	req := RunRequest{Sync: "s1"}
	ask(t, r, b, req)

	st := settledAt(t, r, store, b, PhaseFailed)
	if st.pendingRequest() != req || st.SyncRequestCommit != revisionOf(first) {
		t.Fatalf("status %+v; want the requests bound to %s by the run that read it", st, revisionOf(first))
	}

	api.point(second)
	clock.ahead.Store(int64(time.Hour))
	r.PollOnce(t.Context(), b.Name)

	st = served(t, r, store, b, req)
	if st.LastAppliedCommit != "" || st.Phase != PhaseOutOfSync || len(fedApplies(api)) != 0 || !strings.Contains(st.RequestEnded, "ask again") {
		t.Fatalf("status %+v, applies %v; want the first package %s only planned", st, fedApplies(api), revisionOf(second))
	}
}

// A run that only records a promotion prunes nothing: a prune-guarded
// request stays pending for the next run of that revision, which the
// reconciler starts, and is served by the run that pruned.
func TestReconciler_PruneGuardedAfterAPromotion(t *testing.T) {
	key := newFedKey(t)
	pkg := signedPackage(t, key, 1, 2, fedStackFiles("a"), "")
	promoted := pkg
	promoted.pointer.Epoch = 2
	api := fedNorca(promoted)

	b := federationBinding(false, key.publicPEM)
	store := &MemoryStore{}
	st := plannedStatus(b, pkg)
	if err := store.Save(t.Context(), b, st); err != nil {
		t.Fatal(err)
	}
	r := fedReconciler(t, api, b, store, nil)

	req := RunRequest{PruneGuarded: "p1"}
	ask(t, r, b, req)

	got := served(t, r, store, b, req)
	if applies := fedApplies(api); !slices.Equal(applies, []bool{true}) || got.LastAppliedCommit != revisionOf(promoted) {
		t.Fatalf("PruneGuarded of the applies %v, applied %s; want one prune-guarded apply of %s", applies, got.LastAppliedCommit, revisionOf(promoted))
	}
}

// A request the person took back (its key removed from the spec, or set back
// to the served value) while it was pending is dropped: the retry of the run
// that carried it neither applies nor prunes for it, and it is not served.
func TestReconciler_RequestWithdrawn(t *testing.T) {
	for name, withdrawn := range map[string]RunRequest{
		"removed":                {},
		"back to the served one": {Sync: "s0", PruneGuarded: "p0"},
	} {
		t.Run(name, func(t *testing.T) {
			key := newFedKey(t)
			pkg := signedPackage(t, key, 1, 1, fedStackFiles("a"), "")
			api := fedNorca(pkg)
			api.packages = map[string][]byte{}
			b := federationBinding(false, key.publicPEM)
			store := &MemoryStore{}
			was := plannedStatus(b, pkg)
			was.SyncRequestServed, was.PruneGuardedRequestServed = "s0", "p0"
			if err := store.Save(t.Context(), b, was); err != nil {
				t.Fatal(err)
			}
			r := fedReconciler(t, api, b, store, nil)
			clock := &testClock{}
			r.now = clock.now

			req := RunRequest{Sync: "s1", PruneGuarded: "p1"}
			ask(t, r, b, req)
			if st := settledAt(t, r, store, b, PhaseFailed); st.pendingRequest() != req {
				t.Fatalf("status %+v; want %s pending", st, req)
			}

			if ok, err := r.ScheduleRequest(t.Context(), b.Name, withdrawn); err != nil || ok {
				t.Fatalf("scheduled %v, err %v for a withdrawn request", ok, err)
			}
			st, err := store.Load(t.Context(), b)
			if err != nil || st.pendingRequest().asks() || st.SyncRequestServed != "s0" || st.PruneGuardedRequestServed != "p0" ||
				st.SyncRequestCommit != "" || st.PruneGuardedRequestObject != "" {
				t.Fatalf("status %+v, err %v; want nothing pending and nothing new served", st, err)
			}

			api.arrive(pkg)
			clock.ahead.Store(int64(time.Hour))
			r.PollOnce(t.Context(), b.Name)

			// Nobody asks any more: nothing is pruned.
			st = settledAt(t, r, store, b, PhaseInSync)
			noPrune(t, api)
			for _, p := range api.asked() {
				if p.PruneGuarded {
					t.Fatalf("%s was asked with PruneGuarded after the request was withdrawn", p.Path)
				}
			}
		})
	}
}

// A request that is pending while a heal runs does not wait for the next
// reconcile of the Binding: a heal carries no request, so a run is scheduled
// after it.
func TestReconciler_RequestWhileAHealRuns(t *testing.T) {
	key := newFedKey(t)
	pkg := signedPackage(t, key, 1, 1, fedStackFiles("a"), "")
	api := fedNorca(pkg)
	b := federationBinding(false, key.publicPEM)
	store := &MemoryStore{}
	if err := store.Save(t.Context(), b, &BindingStatus{Binding: b.Name, SyncRequestPending: "s1"}); err != nil {
		t.Fatal(err)
	}
	r := fedReconciler(t, api, b, store, nil)

	r.mu.Lock()
	r.debouncers[b.Name] = &debouncer{running: true, healing: true}
	r.mu.Unlock()

	ok, err := r.ScheduleRequest(t.Context(), b.Name, RunRequest{Sync: "s1"})

	r.mu.Lock()
	d := r.debouncers[b.Name]
	queued := d.pending != nil && d.trigger == TriggerManual
	if d.timer != nil {
		d.timer.Stop()
	}
	delete(r.debouncers, b.Name)
	r.mu.Unlock()

	if err != nil || !ok || !queued {
		t.Fatalf("scheduled %v, queued %v, err %v; want a run after the heal", ok, queued, err)
	}
}

// A request no revision is bound to yet is bound where the status first
// shows a pointer, the poll here, and not only at the end of a run: a run
// that is stopped, or whose end is not written, leaves it bound.
func TestReconciler_RequestBoundWhereThePointerIsSeen(t *testing.T) {
	key := newFedKey(t)
	second := signedPackage(t, key, 1, 2, fedStackFiles("b"), "")
	api := fedNorca(second)

	b := federationBinding(false, key.publicPEM)
	store := &MemoryStore{}
	// Taken before any pointer was seen; the binding is paused, so the poll
	// starts no run.
	st := &BindingStatus{Binding: b.Name, Phase: PhasePaused, Paused: true, SyncRequestPending: "s1", PruneGuardedRequestPending: "p1"}
	if err := store.Save(t.Context(), b, st); err != nil {
		t.Fatal(err)
	}
	r := fedReconciler(t, api, b, store, nil)

	r.PollOnce(t.Context(), b.Name)

	got, err := store.Load(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastSeenCommit != revisionOf(second) || got.SyncRequestCommit != revisionOf(second) {
		t.Fatalf("status %+v; want the requests bound to %s by the poll that saw it", got, revisionOf(second))
	}
}

// A status of an older program holds a pending request without its revision
// next to the pointer it showed: the request is for that pointer, never for
// a later one.
func TestReconciler_LegacyRequestBoundToTheShownPointer(t *testing.T) {
	key := newFedKey(t)
	first := signedPackage(t, key, 1, 1, fedStackFiles("a"), "")
	second := signedPackage(t, key, 1, 2, fedStackFiles("b"), "")
	third := signedPackage(t, key, 1, 3, fedStackFiles("c"), "")
	api := fedNorca(first, second, third) // the pointer names 1.3

	b := federationBinding(false, key.publicPEM)
	store := &MemoryStore{}
	st := appliedStatus(b, first)
	st.LastSeenCommit = revisionOf(second)
	st.PruneGuardedRequestPending = "p1"
	if err := store.Save(t.Context(), b, st); err != nil {
		t.Fatal(err)
	}
	r := fedReconciler(t, api, b, store, nil)

	r.PollOnce(t.Context(), b.Name)

	req := RunRequest{PruneGuarded: "p1"}
	got := served(t, r, store, b, req)
	if applies := fedApplies(api); !slices.Equal(applies, []bool{false}) || got.LastAppliedCommit != revisionOf(third) {
		t.Fatalf("PruneGuarded of the applies %v, applied %s; want %s applied without a prune", applies, got.LastAppliedCommit, revisionOf(third))
	}
	for _, want := range []string{"ask again after the plan", "nothing says which package"} {
		if !strings.Contains(got.RequestEnded, want) {
			t.Fatalf("requestEnded %q; want %q in it", got.RequestEnded, want)
		}
	}
	if strings.Contains(got.RequestEnded, "without an apply") {
		t.Fatalf("requestEnded %q says nothing was applied, and %s was", got.RequestEnded, revisionOf(third))
	}

	// A later run without a request that ends InSync has nothing left to
	// say of the ended one.
	if err := r.ReconcileBinding(t.Context(), b.Name, triggerPoll, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Load(t.Context(), b); err != nil || got.Phase != PhaseInSync || got.RequestEnded != "" {
		t.Fatalf("status %+v (%v); want InSync and no ended request", got, err)
	}
}

// The start of a heal does not make the status of a federation binding show
// the good commit the heal restores in place of the pointer the poll saw: a
// request taken then is for the pointer.
func TestReconciler_HealKeepsThePointerTheStatusShows(t *testing.T) {
	key := newFedKey(t)
	first := signedPackage(t, key, 1, 1, fedStackFiles("a"), "")
	second := signedPackage(t, key, 1, 2, fedStackFiles("b"), "")
	api := fedNorca(first, second)

	b := federationBinding(false, key.publicPEM)
	store := &MemoryStore{}
	st := appliedStatus(b, first)
	st.LastSeenCommit = revisionOf(second)
	if err := store.Save(t.Context(), b, st); err != nil {
		t.Fatal(err)
	}
	r := fedReconciler(t, api, b, store, nil)

	// Whatever the heal does with these servers.
	_ = r.ReconcileBinding(t.Context(), b.Name, triggerHeal, &WebhookEvent{Event: "heal", CommitSHA: revisionOf(first)})

	got, err := store.Load(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastSeenCommit != revisionOf(second) {
		t.Fatalf("lastSeenCommit %s after a heal of %s; want the pointer %s", got.LastSeenCommit, revisionOf(first), revisionOf(second))
	}
}

// plannedStatus is the status of b after a run that applied p and recorded
// its plan (held) in the status.
func plannedStatus(b *config.GitOpsBinding, p fedPackage) *BindingStatus {
	st := appliedStatus(b, p)
	st.PlannedObject = p.pointer.Object

	return st
}

// noPrune fails the test when the servers were asked to apply with
// prune-guarded.
func noPrune(t *testing.T, api *fakeNorca) {
	t.Helper()

	if applies := fedApplies(api); slices.Contains(applies, true) {
		t.Fatalf("PruneGuarded of the applies %v; want no prune of what is held", applies)
	}
}

// endedWith fails the test unless the status names the prune-guarded request
// served, none pending, and requestEnded holds every one of wants.
func endedWith(t *testing.T, st *BindingStatus, value string, wants ...string) {
	t.Helper()

	if st.PruneGuardedRequestServed != value || st.PruneGuardedRequestPending != "" || st.PruneGuardedRequestObject != "" {
		t.Fatalf("status %+v; want prune_guarded_request %q ended", st, value)
	}
	for _, want := range wants {
		if !strings.Contains(st.RequestEnded, want) {
			t.Fatalf("requestEnded %q; want %q in it", st.RequestEnded, want)
		}
	}
}

// A binding that is InSync runs nothing by itself, so a status with held and
// no plannedObject (one a destroy wrote, or one of before plannedObject)
// gets no plan to wait for: the end of a prune-guarded request names the
// sync that makes one. That sync plans the package of the pointer and
// records whose plan the status shows, and the request asked after it
// prunes.
func TestReconciler_PruneGuardedNamesTheSyncThatPlans(t *testing.T) {
	key := newFedKey(t)
	pkg := signedPackage(t, key, 1, 2, fedStackFiles("b"), "")
	api := fedNorca(pkg)
	b := federationBinding(false, key.publicPEM)
	store := &MemoryStore{}

	st := appliedStatus(b, pkg)
	st.Held = []string{"node-pool/pool-old: node pool"}
	if err := store.Save(t.Context(), b, st); err != nil {
		t.Fatal(err)
	}
	r := fedReconciler(t, api, b, store, nil)

	if ok, err := r.ScheduleRequest(t.Context(), b.Name, RunRequest{PruneGuarded: "p1"}); err != nil || ok {
		t.Fatalf("scheduled %v (%v); want no run for a request without a plan", ok, err)
	}
	got, err := store.Load(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	endedWith(t, got, "p1", config.FederationSyncCommand+" plans it", "ask again")

	// No poll makes the plan: the pointer is the applied package.
	r.PollOnce(t.Context(), b.Name)
	waitIdle(t, r, b.Name)
	if got, _ = store.Load(t.Context(), b); got.PlannedObject != "" {
		t.Fatalf("a poll of an InSync binding planned %s", got.PlannedObject)
	}

	sync := RunRequest{Sync: "s1"}
	ask(t, r, b, sync)
	if got = served(t, r, store, b, sync); got.PlannedObject != pkg.pointer.Object {
		t.Fatalf("after the sync the status shows the plan of %q, want %s", got.PlannedObject, pkg.pointer.Object)
	}
	noPrune(t, api)

	prune := RunRequest{PruneGuarded: "p2"}
	ask(t, r, b, prune)
	got = served(t, r, store, b, prune)
	if applies := fedApplies(api); len(applies) == 0 || !applies[len(applies)-1] || got.RequestEnded != "" {
		t.Fatalf("PruneGuarded of the applies %v, requestEnded %q; want the request asked after the sync to prune", applies, got.RequestEnded)
	}
}

// A prune-guarded request counts only for a package whose plan the status
// shows: a run planned it and recorded what it holds. The request is bound
// to the object of that package, the pair it was published as and its
// digest.
func TestReconciler_PruneGuardedOnlyForThePlannedPackage(t *testing.T) {
	key := newFedKey(t)
	a := signedPackage(t, key, 1, 1, fedStackFiles("a"), "")
	bpkg := signedPackage(t, key, 1, 2, fedStackFiles("b"), "")
	c := signedPackage(t, key, 1, 3, fedStackFiles("c"), "")
	req := RunRequest{PruneGuarded: "p1"}

	t.Run("taken between the poll that saw a pointer and the run that plans it", func(t *testing.T) {
		api := fedNorca(a, bpkg) // the pointer names 1.2
		b := federationBinding(false, key.publicPEM)
		store := &MemoryStore{}
		st := plannedStatus(b, a)
		st.LastSeenCommit = revisionOf(bpkg) // the poll saw it; held is still that of 1.1
		if err := store.Save(t.Context(), b, st); err != nil {
			t.Fatal(err)
		}
		r := fedReconciler(t, api, b, store, nil)

		if ok, err := r.ScheduleRequest(t.Context(), b.Name, req); err != nil || ok {
			t.Fatalf("scheduled %v (%v); want no run for a request that ended", ok, err)
		}
		got, err := store.Load(t.Context(), b)
		if err != nil {
			t.Fatal(err)
		}
		endedWith(t, got, "p1", "ask again after the plan", revisionOf(bpkg), "1.1")

		// The run of 1.2 is an ordinary one, and a request after it counts.
		r.PollOnce(t.Context(), b.Name)
		waitFor(t, func() bool {
			got, err := store.Load(t.Context(), b)

			return err == nil && got.LastAppliedCommit == revisionOf(bpkg) && got.PlannedObject == bpkg.pointer.Object && !r.active(b.Name)
		})
		noPrune(t, api)

		again := RunRequest{PruneGuarded: "p2"}
		ask(t, r, b, again)
		if got := served(t, r, store, b, again); got.RequestEnded != "" || !slices.Equal(fedApplies(api), []bool{false, true}) {
			t.Fatalf("status %+v, applies %v; want %s pruned for the request asked after its plan", got, fedApplies(api), revisionOf(bpkg))
		}
	})

	t.Run("taken after the run planned the package", func(t *testing.T) {
		api := fedNorca(a, bpkg)
		b := federationBinding(false, key.publicPEM)
		store := &MemoryStore{}
		if err := store.Save(t.Context(), b, plannedStatus(b, bpkg)); err != nil {
			t.Fatal(err)
		}
		r := fedReconciler(t, api, b, store, nil)

		ask(t, r, b, req)
		if got := served(t, r, store, b, req); got.RequestEnded != "" || !slices.Equal(fedApplies(api), []bool{true}) {
			t.Fatalf("status %+v, applies %v; want one prune-guarded apply", got, fedApplies(api))
		}
	})

	t.Run("the pointer moves before the run", func(t *testing.T) {
		api := fedNorca(a, bpkg, c) // the pointer names 1.3
		b := federationBinding(false, key.publicPEM)
		store := &MemoryStore{}
		st := plannedStatus(b, bpkg)
		st.PruneGuardedRequestPending, st.PruneGuardedRequestObject = "p1", bpkg.pointer.Object
		if err := store.Save(t.Context(), b, st); err != nil {
			t.Fatal(err)
		}
		r := fedReconciler(t, api, b, store, nil)

		r.PollOnce(t.Context(), b.Name)
		got := served(t, r, store, b, req)
		endedWith(t, got, "p1", "the package changed", "ask again", "1.2", revisionOf(c))
		if !slices.Equal(fedApplies(api), []bool{false}) || got.LastAppliedCommit != revisionOf(c) {
			t.Fatalf("applies %v, applied %s; want %s applied without a prune", fedApplies(api), got.LastAppliedCommit, revisionOf(c))
		}
	})

	t.Run("a binding made with its request", func(t *testing.T) {
		api := fedNorca(a)
		b := federationBinding(false, key.publicPEM)
		store := &MemoryStore{}
		r := fedReconciler(t, api, b, store, nil)

		if ok, err := r.ScheduleRequest(t.Context(), b.Name, req); err != nil || ok {
			t.Fatalf("scheduled %v (%v); want no run for a request that ended", ok, err)
		}
		got, err := store.Load(t.Context(), b)
		if err != nil {
			t.Fatal(err)
		}
		endedWith(t, got, "p1", "ask again after the plan")

		r.PollOnce(t.Context(), b.Name)
		settledAt(t, r, store, b, PhaseOutOfSync) // the first package is only planned
		noPrune(t, api)
	})

	t.Run("a status that does not say whose plan it shows", func(t *testing.T) {
		api := fedNorca(a, bpkg)
		b := federationBinding(false, key.publicPEM)
		store := &MemoryStore{}
		st := appliedStatus(b, bpkg) // held without the package it is of
		st.PruneGuardedRequestPending = "p1"
		if err := store.Save(t.Context(), b, st); err != nil {
			t.Fatal(err)
		}
		r := fedReconciler(t, api, b, store, nil)

		if err := r.ReconcileBinding(t.Context(), b.Name, triggerPoll, nil); err != nil {
			t.Fatal(err)
		}
		got, err := store.Load(t.Context(), b)
		if err != nil {
			t.Fatal(err)
		}
		endedWith(t, got, "p1", "ask again after the plan")
		noPrune(t, api)

		// The same status, and a new request: nothing says the plan shown
		// is that of the pointer.
		st = appliedStatus(b, bpkg)
		if err := store.Save(t.Context(), b, st); err != nil {
			t.Fatal(err)
		}
		if ok, err := r.ScheduleRequest(t.Context(), b.Name, RunRequest{PruneGuarded: "p9"}); err != nil || ok {
			t.Fatalf("scheduled %v (%v); want no run", ok, err)
		}
		noPrune(t, api)
	})

	t.Run("the end of the run is not written, and the pointer moves", func(t *testing.T) {
		api := fedNorca(a, c, bpkg) // the pointer names 1.2
		b := federationBinding(false, key.publicPEM)
		store := &failingStore{StatusStore: &MemoryStore{}, fail: func(*BindingStatus) bool { return true }}
		st := plannedStatus(b, bpkg)
		st.PruneGuardedRequestPending, st.PruneGuardedRequestObject = "p1", bpkg.pointer.Object
		if err := store.Save(t.Context(), b, st); err != nil {
			t.Fatal(err)
		}
		r := fedReconciler(t, api, b, store, nil)

		store.on.Store(true)
		_ = r.ReconcileBinding(t.Context(), b.Name, TriggerManual, nil)
		before := len(fedApplies(api))
		store.on.Store(false)

		got, err := store.Load(t.Context(), b)
		if err != nil {
			t.Fatal(err)
		}
		if got.PruneGuardedRequestPending != "p1" || got.PruneGuardedRequestObject != bpkg.pointer.Object {
			t.Fatalf("status %+v; want the request pending for %s still", got, bpkg.pointer.Object)
		}

		api.point(c)
		if err := r.ReconcileBinding(t.Context(), b.Name, triggerPoll, nil); err != nil {
			t.Fatal(err)
		}
		got, err = store.Load(t.Context(), b)
		if err != nil {
			t.Fatal(err)
		}
		endedWith(t, got, "p1", "the package changed")
		if later := fedApplies(api)[before:]; !slices.Equal(later, []bool{false}) {
			t.Fatalf("applies of %s %v; want one without a prune", revisionOf(c), later)
		}
	})
}

// The plan the status shows is named with the package it is of, in the same
// write as held, and a run that plans nothing leaves both.
func TestBindingStatus_PlannedObjectGoesWithHeld(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	st := &BindingStatus{}

	st.Succeeded(&Result{Outcome: OutcomeApplied, Commit: "e1.v2-aaaaaaaaaaaa", Object: "1.2-sha256:aa", Held: []string{"job/x: held"}}, now)
	if st.PlannedObject != "1.2-sha256:aa" || len(st.Held) != 1 {
		t.Fatalf("status %+v; want the plan of 1.2", st)
	}

	// A promotion is recorded: the plan and its package stay.
	st.Succeeded(&Result{Outcome: OutcomeInSync, Commit: "e2.v2-aaaaaaaaaaaa", Object: "1.2-sha256:aa", Recorded: true}, now)
	if st.PlannedObject != "1.2-sha256:aa" || len(st.Held) != 1 {
		t.Fatalf("status %+v; want the plan of 1.2 kept", st)
	}

	// A failed run planned nothing the status shows.
	st.Failed("e2.v3-bbbbbbbbbbbb", errors.New("refused"), 3, now)
	if st.PlannedObject != "1.2-sha256:aa" || len(st.Held) != 1 {
		t.Fatalf("status %+v; want the plan of 1.2 kept by a failed run", st)
	}

	st.Succeeded(&Result{Outcome: OutcomePlanned, Commit: "e2.v3-bbbbbbbbbbbb", Object: "2.3-sha256:bb"}, now)
	if st.PlannedObject != "2.3-sha256:bb" || len(st.Held) != 0 {
		t.Fatalf("status %+v; want the plan of 2.3, which holds nothing", st)
	}
}
