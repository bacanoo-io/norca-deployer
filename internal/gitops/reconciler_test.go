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

// served waits until the status in store names the prune-guarded request
// served and the binding is idle.
func served(t *testing.T, r *Reconciler, store StatusStore, b *config.GitOpsBinding, request string) {
	t.Helper()

	waitFor(t, func() bool {
		st, err := store.Load(t.Context(), b)
		return err == nil && st.PruneGuardedRequestServed == request
	})
	waitIdle(t, r, b.Name)
}

// A prune-guarded request a run took is not taken again, also before the
// status shows it served (norca-gitops may see the spec again first):
// ScheduleRequest drops it and schedules nothing when nothing else is asked,
// a sync asked with it runs without PruneGuarded, and a new request is taken.
func TestReconciler_ScheduleRequestTakesAPruneGuardedRequestOnce(t *testing.T) {
	key := newFedKey(t)
	api := fedNorca(signedPackage(t, key, 1, 1, fedStackFiles("a"), ""))
	b := federationBinding(false, key.publicPEM)
	store := &MemoryStore{}
	r := fedReconciler(t, api, b, store, nil)

	p1 := RunRequest{PruneGuarded: true, PruneGuardedRequest: "p1"}
	if !r.ScheduleRequest(b.Name, p1) {
		t.Fatal("p1 was not scheduled")
	}
	served(t, r, store, b, "p1")

	if r.ScheduleRequest(b.Name, p1) || r.active(b.Name) {
		t.Fatal("p1 was taken twice")
	}

	if !r.ScheduleRequest(b.Name, RunRequest{Apply: true, PruneGuarded: true, PruneGuardedRequest: "p1"}) {
		t.Fatal("the sync was not scheduled")
	}
	waitFor(t, func() bool { return len(fedApplies(api)) == 2 })
	waitIdle(t, r, b.Name)

	if !r.ScheduleRequest(b.Name, RunRequest{PruneGuarded: true, PruneGuardedRequest: "p2"}) {
		t.Fatal("p2 was not scheduled")
	}
	served(t, r, store, b, "p2")

	if got := fedApplies(api); !slices.Equal(got, []bool{true, false, true}) {
		t.Fatalf("PruneGuarded of the applies %v; want p1's, the sync's without it, p2's", got)
	}
}

// refusingStore is a status store whose writes of a served prune-guarded
// request fail while refuse is set.
type refusingStore struct {
	StatusStore
	refuse atomic.Bool
}

func (s *refusingStore) Save(ctx context.Context, b *config.GitOpsBinding, st *BindingStatus) error {
	if s.refuse.Load() && st.PruneGuardedRequestServed != "" {
		return errors.New("the status store is unavailable")
	}

	return s.StatusStore.Save(ctx, b, st)
}

// A run that cannot record its prune-guarded request as served does not
// prune: it runs without PruneGuarded (the sync asked with it still
// applies), says so in the log, leaves the request unserved and lets
// ScheduleRequest take it again, so that a later run serves it.
func TestReconciler_PruneGuardedServedWriteFails(t *testing.T) {
	key := newFedKey(t)
	pkg := signedPackage(t, key, 1, 1, fedStackFiles("a"), "")
	api := fedNorca(pkg)
	b := federationBinding(false, key.publicPEM)
	store := &refusingStore{StatusStore: &MemoryStore{}}
	store.refuse.Store(true)
	logger := NewRingLogger(100)
	r := fedReconciler(t, api, b, store, logger)

	p1 := RunRequest{Apply: true, PruneGuarded: true, PruneGuardedRequest: "p1"}
	if !r.ScheduleRequest(b.Name, p1) {
		t.Fatal("p1 was not scheduled")
	}
	waitFor(t, func() bool {
		st, err := store.Load(t.Context(), b)
		return err == nil && st.LastAppliedCommit == revisionOf(pkg)
	})
	waitIdle(t, r, b.Name)

	st, err := store.Load(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	if st.PruneGuardedRequestServed != "" || st.Phase != PhaseInSync {
		t.Fatalf("status %+v; want p1 unserved, InSync", st)
	}
	if got := fedApplies(api); !slices.Equal(got, []bool{false}) {
		t.Fatalf("PruneGuarded of the applies %v; want one apply without it", got)
	}
	if !slices.ContainsFunc(logger.All(), func(e LogEntry) bool {
		return e.Phase == "WARN" && strings.Contains(e.Details, "prune-guarded") && strings.Contains(e.Error, "p1")
	}) {
		t.Fatalf("no warning of the unrecorded request in %+v", logger.All())
	}

	store.refuse.Store(false)
	if !r.ScheduleRequest(b.Name, p1) {
		t.Fatal("p1 was not taken again")
	}
	served(t, r, store, b, "p1")

	if got := fedApplies(api); !slices.Equal(got, []bool{false, true}) {
		t.Fatalf("PruneGuarded of the applies %v; want the second with it", got)
	}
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
