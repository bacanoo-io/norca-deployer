// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

func TestValuesOf(t *testing.T) {
	files := map[string][]byte{
		"values/base.vars.hcl": []byte("replicas = 1\ncolor = \"red\"\n"),
		"values/prod.vars.hcl": []byte("replicas = 3\n"),
		"values/bad.vars.hcl":  []byte("replicas = var.x\n"),
	}
	b := &config.GitOpsBinding{ValuesFiles: []string{"values/base.vars.hcl", "./values/prod.vars.hcl"}}

	got, err := valuesOf(b, "eu", files, map[string]any{"color": "blue"})
	if err != nil {
		t.Fatal(err)
	}
	if got["replicas"] != float64(3) || got["color"] != "blue" {
		t.Fatalf("values %v", got)
	}

	for _, tc := range []struct{ file, want string }{
		{"values/none.vars.hcl", "is not in the stack directory"},
		{"values/bad.vars.hcl", "is not a plain value"},
		{"values/bad.vars.hcl?", "is not a plain value"},
	} {
		b.ValuesFiles = []string{tc.file}
		if _, err := valuesOf(b, "eu", files, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.file, err, tc.want)
		}
	}
}

// regionFiles are the files of a stack directory with values per region.
var regionFiles = map[string][]byte{
	"values/base.vars.hcl": []byte("replicas = 1\ncolor = \"red\"\n"),
	"regions/eu.vars.hcl":  []byte("replicas = 3\n"),
}

// ${region} names the file of the region of the run; an optional entry whose
// file is there is read as a required one is.
func TestValuesOf_RegionPlaceholder(t *testing.T) {
	t.Parallel()

	for _, entry := range []string{"regions/${region}.vars.hcl", "regions/${region}.vars.hcl?"} {
		b := &config.GitOpsBinding{ValuesFiles: []string{"values/base.vars.hcl", entry}}

		got, err := valuesOf(b, "eu", regionFiles, map[string]any{"color": "blue"})
		if err != nil {
			t.Fatalf("%s: %v", entry, err)
		}
		if !maps.Equal(got, map[string]any{"replicas": float64(3), "color": "blue"}) {
			t.Fatalf("%s: values %v", entry, got)
		}
	}
}

// An optional entry whose file is missing is skipped: the run has the
// inline values only.
func TestValuesOf_OptionalMissing(t *testing.T) {
	t.Parallel()

	b := &config.GitOpsBinding{ValuesFiles: []string{"regions/${region}.vars.hcl?"}}

	got, err := valuesOf(b, "us", regionFiles, map[string]any{"color": "blue"})
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, map[string]any{"color": "blue"}) {
		t.Fatalf("values %v", got)
	}
}

// Without ?, a missing file fails the run, named in the region of the run.
func TestValuesOf_RequiredMissing(t *testing.T) {
	t.Parallel()

	b := &config.GitOpsBinding{ValuesFiles: []string{"regions/${region}.vars.hcl"}}
	files := map[string][]byte{"regions/us.vars.hcl": []byte("replicas = 2\n")}

	_, err := valuesOf(b, "eu", files, nil)
	if err == nil || err.Error() != "the values file regions/eu.vars.hcl is not in the stack directory" {
		t.Fatalf("got %v", err)
	}
}

// A run resolves ${region} once: the binding's region, else the region of
// the servers, which it reads (GET /v1/regions, no token right needed) when
// the binding names a region or an entry names it. Servers whose region is
// not read fail the run before the plan.
func TestRun_ValuesFilesRegion(t *testing.T) {
	t.Parallel()

	srv := newTarballServerOf(t, map[string]string{
		"r/stack.hcl":           stackHCL,
		"r/regions/eu.vars.hcl": "replicas = 3\n",
		"r/regions/us.vars.hcl": "replicas = 5\n",
	})

	for name, tc := range map[string]struct {
		region, entry string
		fake          *fakeNorca
		inline        map[string]any
		values        string
		selfReads     int
		wantErr       string
	}{
		"the binding's region": {
			region: "eu", entry: "regions/${region}.vars.hcl", fake: &fakeNorca{region: "eu"},
			values: `{"replicas":3}`, selfReads: 1,
		},
		"the region of the servers": {
			entry: "regions/${region}.vars.hcl", fake: &fakeNorca{region: "us"},
			values: `{"replicas":5}`, selfReads: 1,
		},
		"no file of the region": {
			entry: "regions/${region}.vars.hcl?", fake: &fakeNorca{region: "ap"},
			inline: map[string]any{"color": "blue"}, values: `{"color":"blue"}`, selfReads: 1,
		},
		"no entry names the region": {
			entry: "regions/eu.vars.hcl", fake: &fakeNorca{region: "us"},
			values: `{"replicas":3}`,
		},
		"servers that do not answer": {
			entry: "regions/${region}.vars.hcl?", fake: &fakeNorca{regionsStatus: http.StatusBadGateway},
			selfReads: 1, wantErr: "the region of the servers was not read (",
		},
		"a servers' region that is no region name": {
			entry: "regions/${region}.vars.hcl?", fake: &fakeNorca{region: ".."},
			selfReads: 1, wantErr: `the region ".." is no region name`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := &config.GitOpsBinding{Name: "b", Namespace: "production", Region: tc.region,
				ValuesFiles: []string{tc.entry}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly},
				Forgejo: &config.RepoConfig{URL: srv + "/o/r.git", Branch: "main"}}

			_, err := (&Runner{Client: tc.fake}).Run(t.Context(), b, FetchOptionsFor(b), tc.inline)

			if n := tc.fake.count(regionsCall); n != tc.selfReads {
				t.Fatalf("read the region of the servers %d times: %v", n, tc.fake.called())
			}

			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), "gitops binding b") {
					t.Fatalf("got %v, want %q", err, tc.wantErr)
				}
				if n := tc.fake.count(planCall); n != 0 {
					t.Fatalf("planned %d times", n)
				}
				return
			}

			if err != nil {
				t.Fatal(err)
			}
			asked := tc.fake.asked()
			if len(asked) != 1 || string(asked[0].ValuesJSON) != tc.values {
				t.Fatalf("requests %+v, want values %s", asked, tc.values)
			}
		})
	}
}

// The region of the servers is read before the stack is fetched: a run
// that cannot read it fetches nothing.
func TestRun_ValuesRegionReadBeforeFetch(t *testing.T) {
	t.Parallel()

	var fetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetches.Add(1)
		_, _ = w.Write(tarball(t, "", map[string]string{"r/stack.hcl": stackHCL}))
	}))
	t.Cleanup(srv.Close)

	b := &config.GitOpsBinding{Name: "b", Namespace: "production", ValuesFiles: []string{"regions/${region}.vars.hcl?"},
		Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly}, Forgejo: &config.RepoConfig{URL: srv.URL + "/o/r.git", Branch: "main"}}
	fake := &fakeNorca{regionsStatus: http.StatusBadGateway}

	if _, err := (&Runner{Client: fake}).Run(t.Context(), b, FetchOptionsFor(b), nil); err == nil {
		t.Fatal("the run did not fail")
	}
	if n := fetches.Load(); n != 0 {
		t.Fatalf("fetched the stack %d times", n)
	}
}

// syncingNorca records the registry syncs of the fake cluster.
type syncingNorca struct {
	*fakeNorca
	mu     sync.Mutex
	synced []string
	refuse bool
}

func (s *syncingNorca) API(ctx context.Context, method, path string, body []byte) (int, string, error) {
	if strings.HasPrefix(path, "/v1/rigger/registry/") {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.refuse {
			return http.StatusInternalServerError, "registry unreachable", nil
		}
		s.synced = append(s.synced, strings.TrimSuffix(strings.TrimPrefix(path, "/v1/rigger/registry/"), "/sync"))
		return http.StatusOK, "{}", nil
	}
	return s.fakeNorca.API(ctx, method, path, body)
}

// A binding syncs its registries before the plan; a failed sync stops the
// run before anything is planned.
func TestRunner_SyncRegistries(t *testing.T) {
	srv := newTarballServer(t)
	b := &config.GitOpsBinding{Name: "b", Namespace: "production", SyncRegistries: []string{"global", "acme"},
		Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly}, Forgejo: &config.RepoConfig{URL: srv + "/o/r.git"}}

	api := &syncingNorca{fakeNorca: &fakeNorca{}}
	if _, err := (&Runner{Client: api}).Run(t.Context(), b, FetchOptionsFor(b), nil); err != nil {
		t.Fatal(err)
	}
	if strings.Join(api.synced, ",") != "global,acme" || api.count(planCall) != 1 {
		t.Fatalf("synced %v, plans %d", api.synced, api.count(planCall))
	}

	api = &syncingNorca{fakeNorca: &fakeNorca{}, refuse: true}
	if _, err := (&Runner{Client: api}).Run(t.Context(), b, FetchOptionsFor(b), nil); err == nil || !strings.Contains(err.Error(), "syncing the registry global") || api.count(planCall) != 0 {
		t.Fatalf("a failed sync: %v, plans %d", err, api.count(planCall))
	}
}

// --adopt sends Adopt and applies a plan that takes over a release; without
// it the run refuses that plan.
func TestSync_Adopt(t *testing.T) {
	takes := planOf("", fakeRelease{name: "cache", action: "upgrade", takesOver: "the stack production/other"})

	f := &fakeNorca{plans: []fakeAnswer{takes}}
	run := stackRun()
	run.Adopt = true
	if _, _, err := syncStack(t.Context(), f, run); err != nil {
		t.Fatal(err)
	}
	if f.count(applyCall) != 1 || !f.asked()[len(f.asked())-1].Adopt() {
		t.Fatalf("calls %v", f.called())
	}
}

// After an apply the outputs are logged, the sensitive ones left out, and
// next_steps is shown as text.
func TestSync_Outputs(t *testing.T) {
	plan := planOf(`{"Plan":{"outputs":[{"name":"url","value":"https://shop"},{"name":"password","sensitive":true},{"name":"next_steps","value":"open https://shop\nlog in\n"}]}}`,
		fakeRelease{name: "cache", action: "install"})
	f := &fakeNorca{plans: []fakeAnswer{plan}}

	res, events, err := syncStack(t.Context(), f, stackRun())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Outputs) != 2 || string(res.Outputs["url"]) != `"https://shop"` || res.Outputs["password"] != nil {
		t.Fatalf("outputs %v", res.Outputs)
	}
	text := strings.Join(details(events, PhaseApply), "\n")
	if !strings.Contains(text, `output url = "https://shop"`) || !strings.Contains(text, "next steps:\nopen https://shop\nlog in") || strings.Contains(text, "password") {
		t.Fatalf("events:\n%s", text)
	}

	st := &BindingStatus{}
	st.Succeeded(res, time.Now())
	if st.Outputs["url"] == nil {
		t.Fatalf("status %+v", st)
	}
}

// gitops cancel cancels the running operation of the stack the status
// names.
func TestCancelOperations(t *testing.T) {
	api := statusAPIFunc(func(method, path string) (int, string) {
		switch {
		case strings.HasPrefix(path, "/v1/objects/rigger.norca.io/Operation"):
			return http.StatusOK, `[{"Name":"op-1","Spec":{"stack":"demo"},"Status":{"phase":"Succeeded"}},{"Name":"op-2","Spec":{"stack":"demo"},"Status":{"phase":"Running"}}]`
		case method == http.MethodPut && strings.HasPrefix(path, "/v1/rigger/operation/op-2/cancel"):
			return http.StatusOK, "{}"
		}
		return http.StatusNotFound, path
	})
	b := &config.GitOpsBinding{Name: "b", Namespace: "production"}

	names, err := CancelOperations(t.Context(), api, b, &BindingStatus{Stack: "demo"})
	if err != nil || len(names) != 1 || names[0] != "op-2" {
		t.Fatalf("cancel %v, %v", names, err)
	}
}

// statusAPIFunc is an APIClient of a function.
type statusAPIFunc func(method, path string) (int, string)

func (f statusAPIFunc) API(_ context.Context, method, path string, _ []byte) (int, string, error) {
	status, body := f(method, path)
	return status, body, nil
}

// Adopt reports whether a recorded body asked to adopt.
func (r fakeRequest) Adopt() bool {
	var adopt bool
	if raw, ok := r.Keys["Adopt"]; ok {
		_ = json.Unmarshal(raw, &adopt)
	}
	return adopt
}

// A rollback pauses the binding until a new commit: the head of the
// rollback does not run, another commit does and ends the pause; a pause
// without a head (destroy, gitops pause) holds until resume.
func TestBindingStatus_PauseUntilNewCommit(t *testing.T) {
	now := time.Now()
	head, next := strings.Repeat("h", 40), strings.Repeat("n", 40)

	st := &BindingStatus{}
	st.Succeeded(&Result{Outcome: OutcomeApplied, Commit: "a"}, now)
	st.Succeeded(&Result{Outcome: OutcomeApplied, Commit: "b"}, now)
	if st.PreviousAppliedCommit != "a" || st.LastAppliedCommit != "b" {
		t.Fatalf("applied %+v", st)
	}

	if st.RollbackCommit() != "a" {
		t.Fatalf("rollback after a success: %q", st.RollbackCommit())
	}
	st.Failed("c", ErrTestFailed, 3, now)
	if st.RollbackCommit() != "b" {
		t.Fatalf("rollback after a failure: %q", st.RollbackCommit())
	}

	st.Paused, st.PausedHead = true, head
	if st.NeedsRun(head, 3, now) {
		t.Fatal("the head of the rollback runs")
	}
	if !st.NeedsRun(next, 3, now) {
		t.Fatal("a new commit does not run")
	}
	st.Succeeded(&Result{Outcome: OutcomeApplied, Commit: next}, now)
	if st.Paused || st.PausedHead != "" {
		t.Fatalf("the pause did not end %+v", st)
	}

	st.Paused, st.PausedHead = true, ""
	if st.NeedsRun(strings.Repeat("x", 40), 3, now) {
		t.Fatal("a hard pause lets a commit run")
	}
}

// A rollback pauses the binding until a new commit, but not one that somebody
// paused before: that pause stays, with its reason, until gitops resume.
func TestBindingStatus_ARollbackKeepsThePause(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	const head, next = "b2b2b2", "c3c3c3"
	const again = "rolled back to a1a1a1 by gitops rollback: paused until a commit other than " + head
	for _, tc := range []struct {
		name   string
		before func(*BindingStatus)
		reason string
		runs   bool // a new commit runs
	}{
		{"no pause", func(*BindingStatus) {}, again, true},
		{"the pause of a rollback", func(st *BindingStatus) { st.RolledBack("a0a0a0", "b1b1b1") }, again, true},
		{"the pause of a rollback, now to its head", func(st *BindingStatus) { st.RolledBack("a0a0a0", "a1a1a1") }, again, true},
		{"a pause", func(st *BindingStatus) { st.Pause("incident") }, "incident", false},
		{"a pause without a reason", func(st *BindingStatus) { st.Pause("") }, "", false},
		{"a pause after a rollback", func(st *BindingStatus) { st.RolledBack("a0a0a0", "b1b1b1"); st.Pause("incident") }, "incident", false},
		{"destroyed", (*BindingStatus).Destroyed, "rolled back to a1a1a1 by gitops rollback after gitops destroy: paused until gitops resume", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &BindingStatus{}
			st.Succeeded(&Result{Outcome: OutcomeApplied, Commit: head}, now)
			tc.before(st)
			st.Succeeded(&Result{Outcome: OutcomeApplied, Commit: "a1a1a1"}, now)
			st.RolledBack("a1a1a1", head)

			if !st.Paused || st.PauseReason != tc.reason || (st.PausedHead != "") != tc.runs {
				t.Fatalf("after the rollback: paused %t (%q) until a commit other than %q", st.Paused, st.PauseReason, st.PausedHead)
			}
			if st.NeedsRun(head, 3, now) || st.NeedsRun(next, 3, now) != tc.runs {
				t.Fatalf("the head runs %t, a new commit runs %t, want %t", st.NeedsRun(head, 3, now), st.NeedsRun(next, 3, now), tc.runs)
			}
			st.Resume()
			if !st.NeedsRun(next, 3, now) {
				t.Fatal("no run after gitops resume")
			}
		})
	}
}

// gitops pause after a rollback holds the binding until gitops resume: the
// pause of the rollback, which ends at a new commit, does not go on under it.
func TestBindingStatus_PauseAfterARollback(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	head, next := strings.Repeat("h", 40), strings.Repeat("n", 40)
	st := &BindingStatus{Paused: true, PausedHead: head, PauseReason: "rolled back"}

	st.Pause("incident")

	if ok, why := st.ShouldRun(next, 3, now); ok || !strings.Contains(why, "incident") {
		t.Fatalf("a new commit runs (%v, %q), though a person paused the binding", ok, why)
	}
	st.endPause(next)
	if !st.Paused {
		t.Fatal("the run of another commit ended the pause of a person")
	}

	st.Resume()
	if !st.NeedsRun(next, 3, now) {
		t.Fatalf("the new commit does not run after gitops resume: %+v", st)
	}
}

// gitops destroy sends a stack destroy per stack of the status, a tree's in
// reverse order; the status lists the releases they own.
func TestDestroyStacksAndOwnedReleases(t *testing.T) {
	f := &fakeNorca{}
	b := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}}
	st := &BindingStatus{Stacks: []StackOutcome{{Stack: "workbook-shared", Namespace: "default"}, {Stack: "workbook-ns-apps", Namespace: "apps"}}}

	if err := DestroyStacks(t.Context(), &Runner{Client: f}, b, st); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, c := range f.called() {
		if strings.HasPrefix(c, "PUT /v1/rigger/stack/destroy") {
			order = append(order, c)
		}
	}
	if len(order) != 2 || !strings.Contains(order[0], "namespace=apps") || !strings.Contains(order[1], "namespace=default") {
		t.Fatalf("destroys %v", order)
	}

	if err := DestroyStacks(t.Context(), &Runner{Client: f}, b, &BindingStatus{}); err == nil || !strings.Contains(err.Error(), "has not run yet") {
		t.Fatalf("no stacks: %v", err)
	}

	api := statusAPIFunc(func(_, path string) (int, string) {
		return http.StatusOK, `[` +
			`{"Namespace":"apps","Name":"workbook-apps","Spec":{"owner":{"kind":"stack","namespace":"apps","name":"workbook-ns-apps"}},"Status":{"phase":"deployed","revision":4}},` +
			`{"Namespace":"apps","Name":"other","Spec":{"owner":{"kind":"stack","namespace":"apps","name":"someone"}}}]`
	})
	owned, err := OwnedReleases(t.Context(), api, b, st)
	if err != nil || len(owned) != 1 || owned[0].Release != "workbook-apps" || owned[0].Revision != 4 {
		t.Fatalf("owned %+v, %v", owned, err)
	}
}

// testingNorca answers the release tests, the rollbacks and the stack
// status on top of the fake cluster; its operations upgrade cache and
// install web.
type testingNorca struct {
	*fakeNorca
	mu        sync.Mutex
	failTest  string
	tested    []string
	rolled    []string
	statusRev uint64
}

func (s *testingNorca) API(ctx context.Context, method, path string, body []byte) (int, string, error) {
	u, _ := url.Parse(path)
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case strings.HasPrefix(u.Path, "/v1/release/") && strings.HasSuffix(u.Path, "/test"):
		name := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/v1/release/"), "/test")
		s.tested = append(s.tested, name)
		if name == s.failTest {
			return http.StatusOK, `{"Succeeded":false,"Hooks":[{"Job":"smoke","Status":"failed","Message":"connection refused"}]}`, nil
		}
		return http.StatusOK, `{"Succeeded":true}`, nil
	case strings.HasPrefix(u.Path, "/v1/release/") && strings.HasSuffix(u.Path, "/rollback"):
		name := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/v1/release/"), "/rollback")
		var req struct{ Revision uint64 }
		_ = json.Unmarshal(body, &req)
		s.rolled = append(s.rolled, fmt.Sprintf("%s@%d", name, req.Revision))
		return http.StatusOK, `{"Revision":9}`, nil
	case u.Path == "/v1/rigger/stack/status":
		return http.StatusOK, fmt.Sprintf(`{"Releases":[{"revision":{"release":{"namespace":"production","name":"cache"},"number":%d}}]}`, s.statusRev), nil
	case strings.HasPrefix(u.Path, "/v1/object/rigger.norca.io/Operation/"):
		s.mu.Unlock()
		status, answer, err := s.fakeNorca.API(ctx, method, path, body)
		s.mu.Lock()
		answer = strings.Replace(answer, `"action":"install","namespace":"production","release":"cache","revision":1`,
			`"action":"upgrade","namespace":"production","release":"cache","revision":3},{"action":"install","namespace":"production","release":"web","revision":1`, 1)
		return status, answer, err
	}
	s.mu.Unlock()
	defer s.mu.Lock()
	return s.fakeNorca.API(ctx, method, path, body)
}

// policy.test runs the tests of the releases the operation installed or
// upgraded; a failure fails the run and is not transient, and with
// on_test_failure = rollback the upgraded release goes back to its
// revision before the run while the installed one stays.
func TestRunner_TestsAfterApply(t *testing.T) {
	binding := func(onFailure string) *config.GitOpsBinding {
		return &config.GitOpsBinding{Name: "b", Namespace: "production",
			Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply, Test: config.GitOpsTestAfterApply, OnTestFailure: onFailure}}
	}
	run := func(api *testingNorca, b *config.GitOpsBinding) (*Result, error) {
		return (&Runner{Client: api}).syncAndTest(t.Context(), b, stackRun())
	}

	api := &testingNorca{fakeNorca: &fakeNorca{}}
	if res, err := run(api, binding("")); err != nil || res.Outcome != OutcomeApplied || strings.Join(api.tested, ",") != "cache,web" {
		t.Fatalf("passing tests: %v, %v, tested %v", res, err, api.tested)
	}

	api = &testingNorca{fakeNorca: &fakeNorca{}, failTest: "web"}
	_, err := run(api, binding(config.GitOpsOnTestReport))
	if !errors.Is(err, ErrTestFailed) || IsTransient(err) || len(api.rolled) != 0 || !strings.Contains(err.Error(), "smoke failed: connection refused") {
		t.Fatalf("report: %v (transient %v), rolled %v", err, IsTransient(err), api.rolled)
	}

	api = &testingNorca{fakeNorca: &fakeNorca{}, failTest: "web", statusRev: 2}
	_, err = run(api, binding(config.GitOpsOnTestRollback))
	if !errors.Is(err, ErrTestFailed) || strings.Join(api.rolled, ",") != "cache@2" || !strings.Contains(err.Error(), "the releases were rolled back") {
		t.Fatalf("rollback: %v, rolled %v", err, api.rolled)
	}
}

// The stack gitops destroy sends names the binding's region, or none: the
// servers take a stack that names none as one of their own region, the one
// the request reaches. The region of the servers is read only to check the
// binding's.
func TestDestroyStacksNamesTheBindingsRegion(t *testing.T) {
	for name, tc := range map[string]struct {
		binding string
		fake    *fakeNorca
		want    string // the region line of stack.hcl; "": none
		reads   int    // the reads of the region of the servers
	}{
		"the binding's":               {"eu2", &fakeNorca{region: "eu2"}, `region    = "eu2"`, 1},
		"none":                        {"", &fakeNorca{region: "eu1"}, "", 0},
		"none, the servers no answer": {"", &fakeNorca{regionsStatus: http.StatusBadGateway}, "", 0},
	} {
		t.Run(name, func(t *testing.T) {
			b := &config.GitOpsBinding{Name: "shop", Region: tc.binding}
			st := &BindingStatus{Stacks: []StackOutcome{{Stack: "shop", Namespace: "production"}}}
			if err := DestroyStacks(t.Context(), &Runner{Client: tc.fake}, b, st); err != nil {
				t.Fatal(err)
			}
			if n := tc.fake.count(regionsCall); n != tc.reads {
				t.Fatalf("read the region of the servers %d times", n)
			}
			reqs := tc.fake.asked()
			if len(reqs) != 1 {
				t.Fatalf("requests %v", tc.fake.called())
			}
			_, files, _, err := readStackArchive(reqs[0].Files)
			if err != nil {
				t.Fatal(err)
			}
			var stack string
			for p, data := range files {
				if strings.HasSuffix(p, "stack.hcl") {
					stack = data
				}
			}
			switch {
			case tc.want == "" && strings.Contains(stack, "region"):
				t.Fatalf("stack.hcl names a region:\n%s", stack)
			case !strings.Contains(stack, tc.want):
				t.Fatalf("stack.hcl:\n%s\nwant %s", stack, tc.want)
			}
		})
	}
}

// otherRegion is the refusal of the binding shop of the region eu when the
// servers the run reaches are of the region us.
const otherRegion = "gitops binding shop: region eu is not the region of the servers (us): " +
	"every region is its own cluster; run the binding against an address of region eu"

// A binding whose region is not the region of the servers is refused before
// anything else: before the fetch, the registries, the plan and the destroy.
// Every region is its own cluster, and the servers serve their own region
// only. A region the servers do not name stops the run as well.
func TestRun_BindingRegionOfOtherServers(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		binding *config.GitOpsBinding
		fake    *fakeNorca
		want    string
	}{
		"a stack": {
			binding: &config.GitOpsBinding{SyncRegistries: []string{"global"}},
			fake:    &fakeNorca{region: "us"}, want: otherRegion,
		},
		"a values file of the region": {
			binding: &config.GitOpsBinding{ValuesFiles: []string{"regions/${region}.vars.hcl?"}},
			fake:    &fakeNorca{region: "us"}, want: otherRegion,
		},
		"a workbook": {
			binding: &config.GitOpsBinding{Tree: &config.GitOpsTree{}},
			fake:    &fakeNorca{region: "us"}, want: otherRegion,
		},
		"servers that do not answer": {
			binding: &config.GitOpsBinding{},
			fake:    &fakeNorca{regionsStatus: http.StatusBadGateway},
			want:    "gitops binding shop: region eu: the region of the servers was not read (",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// A repository of its own: its fetches are this run's.
			var fetches atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fetches.Add(1)
				_, _ = w.Write(tarball(t, "", map[string]string{"r/stack.hcl": stackHCL}))
			}))
			t.Cleanup(srv.Close)

			b := tc.binding
			b.Name, b.Namespace, b.Region = "shop", "production", "eu"
			b.Policy = &config.GitOpsPolicy{Mode: config.GitOpsModeApply}
			b.Forgejo = &config.RepoConfig{URL: srv.URL + "/o/r.git", Branch: "main"}

			tree := treeApplierFunc(func(context.Context, *config.GitOpsBinding, *FetchResult, *Origin, APIClient, func(Event), *IsolationCheck) (*Result, error) {
				t.Error("the workbook was applied")
				return &Result{}, nil
			})

			_, err := (&Runner{Client: tc.fake, Tree: tree}).Run(t.Context(), b, FetchOptionsFor(b), nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if calls := tc.fake.called(); len(calls) != 1 || calls[0] != regionsCall {
				t.Fatalf("calls %v, want only %s", calls, regionsCall)
			}
			if n := fetches.Load(); n != 0 {
				t.Fatalf("fetched %d times", n)
			}
		})
	}
}

// The destroy of a binding whose region is not the region of the servers is
// refused before any stack is destroyed.
func TestDestroyStacksRefusesTheRegionOfOtherServers(t *testing.T) {
	t.Parallel()

	fake := &fakeNorca{region: "us"}
	b := &config.GitOpsBinding{Name: "shop", Region: "eu"}
	st := &BindingStatus{Stacks: []StackOutcome{{Stack: "web", Namespace: "production"}, {Stack: "db", Namespace: "production"}}}

	err := DestroyStacks(t.Context(), &Runner{Client: fake}, b, st)
	if err == nil || err.Error() != otherRegion {
		t.Fatalf("got %v, want %q", err, otherRegion)
	}
	if calls := fake.called(); len(calls) != 1 || calls[0] != regionsCall {
		t.Fatalf("calls %v, want only %s", calls, regionsCall)
	}
}
