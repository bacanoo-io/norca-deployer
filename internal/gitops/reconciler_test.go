// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/object"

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

// A rollback can't restore the write-only secrets of a CSI volume or an
// auth method (a revision holds none), and would hide their drift: the
// servers record the changed secrets as the release's. A stack binding
// leaves such a release drifted and says so, and rolls back the others; a
// tree binding applies the stacks of such releases again from its last
// good commit, which resolves and sends the secrets.
func TestReconciler_HealWriteOnlySecrets(t *testing.T) {
	good := strings.Repeat("b", 40)
	treeSrv := newTarballServerOf(t, map[string]string{"r/cluster/workbook.hcl": "workbook {}", "r/cluster/shared/x.namespace.hcl": `namespace "x" {}`})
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

// The heal of a workbook applies the last good commit again. When only the tag
// that filter_tags let in is signed, that tag vouches for the commit, as it
// did when it was pushed; a tag that the filter does not let in does not.
func TestReconciler_HealTreeOfASignedTag(t *testing.T) {
	release, key := newKey(t, "release")
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	w, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "workbook.hcl"), []byte("workbook {}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Add("workbook.hcl"); err != nil {
		t.Fatal(err)
	}
	who := &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()}
	good, err := w.Commit("unsigned", &git.CommitOptions{Author: who})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateTag("v1", good, &git.CreateTagOptions{Tagger: who, Message: "v1", Signer: pgpSigner{release}}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, filter string
		ok           bool
	}{{"a tag of filter_tags", "v*", true}, {"another tag", "release-*", false}} {
		t.Run(tc.name, func(t *testing.T) {
			healer := &fakeHealer{}
			b := treeBinding("file://"+filepath.ToSlash(dir), branchOf(t, dir), key, "")
			b.Webhook = &config.WebhookConfig{FilterTags: []string{tc.filter}}
			r := NewReconciler(nil, &fakeNorca{}, time.Millisecond)
			t.Cleanup(r.Close)
			r.SetTreeApplier(healer)
			_, err := r.healTree(t.Context(), r.prepare(t.Context(), b), &b, good.String(),
				[]DriftedRelease{{Stack: "demo", Namespace: "production", Release: "vol"}}, func(string, string, error) {})
			if tc.ok && (err != nil || len(healer.calls()) != 1 || healer.calls()[0].commit != good.String()) {
				t.Fatalf("error %v, heals %+v", err, healer.calls())
			}
			if !tc.ok && (err == nil || !strings.Contains(err.Error(), "signature verification failed") || len(healer.calls()) != 0) {
				t.Fatalf("error %v, heals %+v", err, healer.calls())
			}
		})
	}
}

// requestReconciler is a reconciler of a stack binding that applies against
// the fake cluster f, its status in store, with the debounce wait.
func requestReconciler(t *testing.T, f *fakeNorca, store StatusStore, wait time.Duration) (*Reconciler, *config.GitOpsBinding) {
	t.Helper()

	r := NewReconciler(nil, f, wait)
	r.SetStore(store)
	r.head = func(context.Context, *FetchOptions) (string, error) { return sha, nil }
	t.Cleanup(r.Close)

	b := unsignedBinding(t, config.GitOpsModeApply)
	r.RegisterBinding(*b)

	return r, b
}

// served waits until the status in store names the sync of req served,
// none pending, and the binding is idle.
func served(t *testing.T, r *Reconciler, store StatusStore, b *config.GitOpsBinding, req RunRequest) *BindingStatus {
	t.Helper()

	var st *BindingStatus

	waitFor(t, func() bool {
		var err error
		st, err = store.Load(t.Context(), b)

		return err == nil && st.SyncRequestServed == req.Sync && !st.pendingRequest().asks()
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

// waitIdle waits until the binding has no run in progress or scheduled: a
// run a poll scheduled is over.
func waitIdle(t *testing.T, r *Reconciler, name string) {
	t.Helper()

	waitFor(t, func() bool { return !r.active(name) })
}

// setPlans sets the answers of the plans from now on.
func (f *fakeNorca) setPlans(answers ...fakeAnswer) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.plans = answers
}

// testClock is the clock of a reconciler that a test moves ahead.
type testClock struct{ ahead atomic.Int64 }

func (c *testClock) now() time.Time { return time.Now().Add(time.Duration(c.ahead.Load())) }

// unavailable is the answer of servers that are not there for a while: a
// run that gets it is retried.
var unavailable = fakeAnswer{status: http.StatusServiceUnavailable, body: "no leader"}

// A sync of a person is pending in the status until a run ended it: a run
// that fails and is retried keeps it, and the retry, which a poll starts,
// serves it.
func TestReconciler_RequestCarriedByTheRetry(t *testing.T) {
	f := &fakeNorca{plans: []fakeAnswer{unavailable}}
	store := &MemoryStore{}
	r, b := requestReconciler(t, f, store, time.Millisecond)
	clock := &testClock{}
	r.now = clock.now

	req := RunRequest{Sync: "s1"}
	ask(t, r, b, req)

	st := settledAt(t, r, store, b, PhaseFailed)
	if !st.Retryable || st.pendingRequest() != req || st.SyncRequestServed != "" {
		t.Fatalf("status %+v; want a failure that is retried, with %s pending", st, req)
	}

	// The reconcile of the Binding sees the request unserved again: the
	// retry has its time, no run is started for it.
	if ok, err := r.ScheduleRequest(t.Context(), b.Name, req); err != nil || ok {
		t.Fatalf("scheduled %v, err %v before the retry; want no run", ok, err)
	}

	f.setPlans(fakeAnswer{})
	clock.ahead.Store(int64(time.Hour))
	r.PollOnce(t.Context(), b.Name)

	st = served(t, r, store, b, req)
	if st.LastAppliedCommit != sha || st.Phase != PhaseInSync || f.count(applyCall) != 1 {
		t.Fatalf("status %+v, %d applies; want %s applied by the retry", st, f.count(applyCall), sha)
	}

	if ok, err := r.ScheduleRequest(t.Context(), b.Name, req); err != nil || ok {
		t.Fatalf("scheduled %v, err %v for a served request", ok, err)
	}
}

// A run that fails and is not retried ends the sync it carried: the refusal
// is its answer.
func TestReconciler_RequestEndsWithARefusal(t *testing.T) {
	f := &fakeNorca{plans: []fakeAnswer{{status: http.StatusBadRequest, body: "the stack does not parse"}}}
	store := &MemoryStore{}
	r, b := requestReconciler(t, f, store, time.Millisecond)

	req := RunRequest{Sync: "s1"}
	ask(t, r, b, req)

	st := served(t, r, store, b, req)
	if st.Phase != PhaseFailed || st.Retryable || f.count(applyCall) != 0 {
		t.Fatalf("status %+v; want a failure that is not retried", st)
	}
}

// A sync outlives the reconciler that took it: a run that never started
// (the operator stopped in the debounce window, or lost its lease) leaves it
// pending, and the run of the next reconciler carries it, whether its poll
// or the reconcile of the Binding starts it.
func TestReconciler_RequestSurvivesARestart(t *testing.T) {
	for _, by := range []string{"poll", "reconcile"} {
		t.Run(by, func(t *testing.T) {
			f := &fakeNorca{}
			store := &MemoryStore{}
			first, b := requestReconciler(t, f, store, time.Hour)

			req := RunRequest{Sync: "s1"}
			ask(t, first, b, req)
			first.Close()

			st, err := store.Load(t.Context(), b)
			if err != nil || st.pendingRequest() != req || !st.LastRun.IsZero() {
				t.Fatalf("status %+v, err %v; want %s pending and no run", st, err, req)
			}

			r := NewReconciler(nil, f, time.Millisecond)
			r.SetStore(store)
			r.head = first.head
			t.Cleanup(r.Close)
			r.RegisterBinding(*b)
			if by == "poll" {
				r.PollOnce(t.Context(), b.Name)
			} else {
				ask(t, r, b, req)
			}

			st = served(t, r, store, b, req)
			if st.Phase != PhaseInSync || f.count(applyCall) != 1 {
				t.Fatalf("status %+v, %d applies; want the stack applied once", st, f.count(applyCall))
			}
		})
	}
}

// A sync that has a run is not run twice, and a served one not again: the
// reconciles of a Binding see it unserved until its run ended. A new sync is
// taken.
func TestReconciler_ScheduleRequestRunsARequestOnce(t *testing.T) {
	f := &fakeNorca{}
	store := &MemoryStore{}
	r, b := requestReconciler(t, f, store, 50*time.Millisecond)

	s1 := RunRequest{Sync: "s1"}
	ask(t, r, b, s1)

	// Its run waits in the debounce window.
	if ok, err := r.ScheduleRequest(t.Context(), b.Name, s1); err != nil || ok {
		t.Fatalf("scheduled %v, err %v; s1 has its run", ok, err)
	}
	served(t, r, store, b, s1)

	if ok, err := r.ScheduleRequest(t.Context(), b.Name, s1); err != nil || ok || r.active(b.Name) {
		t.Fatalf("scheduled %v, err %v; s1 is served", ok, err)
	}

	ask(t, r, b, RunRequest{Sync: "s2"})
	served(t, r, store, b, RunRequest{Sync: "s2"})

	if n := f.count(planCall); n != 2 {
		t.Fatalf("%d plans; want s1's and s2's", n)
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

func (s *failingStore) Change(ctx context.Context, b *config.GitOpsBinding, change func(*BindingStatus)) (*BindingStatus, error) {
	st, err := s.Load(ctx, b)
	if err != nil {
		return nil, err
	}

	change(st)
	if !s.on.Load() || !s.fail(st) {
		return s.StatusStore.Change(ctx, b, change)
	}

	if s.landed {
		if _, err := s.StatusStore.Change(ctx, b, change); err != nil {
			return nil, err
		}
	}

	return st, errors.New("the status store is unavailable")
}

// A sync that is not recorded as pending runs nothing: ScheduleRequest
// fails. When the write was kept though its answer was lost, the sync is
// pending, and the next reconcile of the Binding runs it.
func TestReconciler_RequestNotRecorded(t *testing.T) {
	for name, landed := range map[string]bool{"the write is lost": false, "the answer of the write is lost": true} {
		t.Run(name, func(t *testing.T) {
			f := &fakeNorca{}
			store := &failingStore{StatusStore: &MemoryStore{}, landed: landed,
				fail: func(st *BindingStatus) bool { return st.pendingRequest().asks() }}
			store.on.Store(true)
			r, b := requestReconciler(t, f, store, time.Millisecond)

			req := RunRequest{Sync: "s1"}
			if ok, err := r.ScheduleRequest(t.Context(), b.Name, req); err == nil || ok || r.active(b.Name) {
				t.Fatalf("scheduled %v, err %v; want an error and no run", ok, err)
			}

			st, err := store.Load(t.Context(), b)
			if err != nil || st.pendingRequest().asks() != landed || len(f.called()) != 0 {
				t.Fatalf("status %+v, err %v, calls %v", st, err, f.called())
			}

			// The reconcile of the Binding is made again.
			store.on.Store(false)
			ask(t, r, b, req)
			served(t, r, store, b, req)

			if n := f.count(applyCall); n != 1 {
				t.Fatalf("%d applies; want one", n)
			}
		})
	}
}

// A run whose end is not written leaves its sync pending, with the rest of
// what it did: the next reconcile of the Binding runs it again, and the
// status then names it served. When only the answer of the write was lost,
// the sync is served and nothing runs again.
func TestReconciler_RequestServedWriteFails(t *testing.T) {
	for name, landed := range map[string]bool{"the write is lost": false, "the answer of the write is lost": true} {
		t.Run(name, func(t *testing.T) {
			f := &fakeNorca{}
			store := &failingStore{StatusStore: &MemoryStore{}, landed: landed,
				fail: func(st *BindingStatus) bool { return st.SyncRequestServed != "" }}
			store.on.Store(true)
			logger := NewRingLogger(100)
			r, b := requestReconciler(t, f, store, time.Millisecond)
			r.logger = logger

			req := RunRequest{Sync: "s1"}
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

			want := 2
			if landed {
				want = 1
			}
			if n := f.count(planCall); n != want {
				t.Fatalf("%d runs; want %d", n, want)
			}
		})
	}
}

// A paused binding does not run: a sync asked of it is served without a
// run, and a pause ends the sync that was pending, so that no run after the
// pause carries what was asked before it.
func TestReconciler_RequestOfAPausedBinding(t *testing.T) {
	f := &fakeNorca{plans: []fakeAnswer{unavailable}}
	store := &MemoryStore{}
	r, b := requestReconciler(t, f, store, time.Millisecond)

	// Pending, as its run failed and is retried; then the pause.
	s1 := RunRequest{Sync: "s1"}
	ask(t, r, b, s1)
	settledAt(t, r, store, b, PhaseFailed)

	st, err := r.SetPaused(t.Context(), b.Name, true, "maintenance")
	if err != nil || st.pendingRequest().asks() || st.SyncRequestServed != "s1" {
		t.Fatalf("status %+v, err %v; want s1 ended by the pause", st, err)
	}

	// Asked while paused.
	s2 := RunRequest{Sync: "s2"}
	ask(t, r, b, s2)
	served(t, r, store, b, s2)

	if n := f.count(planCall); n != 1 {
		t.Fatalf("%d plans; want only the run that failed", n)
	}
}

// A pending sync that the spec no longer names was taken back: it is
// dropped, not served, and the retry of the failed run carries nothing.
func TestReconciler_RequestWithdrawn(t *testing.T) {
	for name, withdrawn := range map[string]RunRequest{
		"removed":                {},
		"back to the served one": {Sync: "s0"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeNorca{plans: []fakeAnswer{unavailable}}
			store := &MemoryStore{}
			r, b := requestReconciler(t, f, store, time.Millisecond)
			if err := store.Save(t.Context(), b, &BindingStatus{Binding: b.Name, SyncRequestServed: "s0"}); err != nil {
				t.Fatal(err)
			}

			req := RunRequest{Sync: "s1"}
			ask(t, r, b, req)
			if st := settledAt(t, r, store, b, PhaseFailed); st.pendingRequest() != req {
				t.Fatalf("status %+v; want %s pending", st, req)
			}

			if ok, err := r.ScheduleRequest(t.Context(), b.Name, withdrawn); err != nil || ok {
				t.Fatalf("scheduled %v, err %v for a withdrawn request", ok, err)
			}
			st, err := store.Load(t.Context(), b)
			if err != nil || st.pendingRequest().asks() || !st.SyncRequestedAt.IsZero() || st.SyncRequestServed != "s0" {
				t.Fatalf("status %+v, err %v; want nothing pending and nothing new served", st, err)
			}
		})
	}
}

// A heal carries no request: a sync taken while a heal runs gets a run of
// its own after the heal.
func TestReconciler_RequestWhileAHealRuns(t *testing.T) {
	store := &MemoryStore{}
	r, b := requestReconciler(t, &fakeNorca{}, store, time.Hour)
	if err := store.Save(t.Context(), b, &BindingStatus{Binding: b.Name, SyncRequestPending: "s1"}); err != nil {
		t.Fatal(err)
	}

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
