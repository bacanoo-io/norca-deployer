// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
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

	got, err := valuesOf(b, files, map[string]any{"color": "blue"})
	if err != nil {
		t.Fatal(err)
	}
	if got["replicas"] != float64(3) || got["color"] != "blue" {
		t.Fatalf("values %v", got)
	}

	for _, tc := range []struct{ file, want string }{
		{"values/none.vars.hcl", "is not in the stack directory"},
		{"values/bad.vars.hcl", "is not a plain value"},
	} {
		b.ValuesFiles = []string{tc.file}
		if _, err := valuesOf(b, files, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.file, err, tc.want)
		}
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

// gitops destroy sends a stack destroy per stack of the status, a tree's in
// reverse order; the status lists the releases they own.
func TestDestroyStacksAndOwnedReleases(t *testing.T) {
	f := &fakeNorca{}
	b := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}}
	st := &BindingStatus{Stacks: []StackOutcome{{Stack: "workbook-global", Namespace: "default"}, {Stack: "workbook-ns-apps", Namespace: "apps"}}}

	if _, err := DestroyStacks(t.Context(), &Runner{Client: f}, b, st); err != nil {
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

	if _, err := DestroyStacks(t.Context(), &Runner{Client: f}, b, &BindingStatus{}); err == nil || !strings.Contains(err.Error(), "has not run yet") {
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

// The stack gitops destroy sends names the region of the servers when the
// binding names none: Rigger reads a stack without one as of global, which
// the servers of another region refuse (doc/errors.md 2.13).
func TestDestroyStacksNamesTheRegionOfTheServers(t *testing.T) {
	for name, tc := range map[string]struct {
		binding, servers, want string
	}{
		"the servers' region": {"", "eu1", `region    = "eu1"`},
		"the binding's":       {"eu2", "eu2", `region    = "eu2"`},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeNorca{region: tc.servers}
			b := &config.GitOpsBinding{Name: "shop", Region: tc.binding}
			st := &BindingStatus{Stacks: []StackOutcome{{Stack: "shop", Namespace: "production"}}}
			if _, err := DestroyStacks(t.Context(), &Runner{Client: f}, b, st); err != nil {
				t.Fatal(err)
			}
			reqs := f.asked()
			if len(reqs) != 1 {
				t.Fatalf("requests %v", f.called())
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
			if !strings.Contains(stack, tc.want) {
				t.Fatalf("stack.hcl:\n%s\nwant %s", stack, tc.want)
			}
		})
	}
}

// gitops destroy of the federation binding is a federation destroy of the
// servers' region: the servers then keep what stops work (a plain destroy
// uninstalls it), and the destroy returns what they held. Its stack names
// no region, which the servers refuse of a federation stack. Only with
// PruneGuarded do the servers remove what is held.
func TestDestroyStacks_Federation(t *testing.T) {
	const held = "node-pool/pool-old: node pool"

	for name, tc := range map[string]struct {
		pruneGuarded bool
		holds        []string
	}{
		"holds what stops work":         {holds: []string{held}},
		"prune-guarded removes it too":  {pruneGuarded: true},
		"nothing to hold, nothing held": {},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeNorca{region: "eu", outcomeHolds: tc.holds}
			b := federationBinding(false)
			st := &BindingStatus{Stack: federationStack}

			var lines []string

			r := &Runner{Client: f, PruneGuarded: tc.pruneGuarded, Report: func(e Event) { lines = append(lines, e.Details) }}

			got, err := DestroyStacks(t.Context(), r, b, st)
			if err != nil {
				t.Fatal(err)
			}

			if !slices.Equal(got, tc.holds) {
				t.Fatalf("held %q, want %q", got, tc.holds)
			}

			reqs := f.asked()
			if len(reqs) != 1 || !strings.HasPrefix(reqs[0].Path, "/v1/rigger/stack/destroy") {
				t.Fatalf("requests %v", f.called())
			}

			if !reqs[0].Federation || reqs[0].PruneGuarded != tc.pruneGuarded {
				t.Fatalf("request %+v; want a federation destroy, prune-guarded %v", reqs[0], tc.pruneGuarded)
			}

			_, files, _, err := readStackArchive(reqs[0].Files)
			if err != nil {
				t.Fatal(err)
			}

			for p, data := range files {
				if strings.HasSuffix(p, "stack.hcl") && (strings.Contains(data, "region") || !strings.Contains(data, `name      = "federation"`)) {
					t.Fatalf("stack.hcl:\n%s\nwant the stack federation without a region", data)
				}
			}

			if n := f.count("GET /v1/agent/self"); n != 0 {
				t.Fatalf("the region of the servers was read %d times for a stack that names none", n)
			}

			if said := strings.Join(lines, "\n"); len(tc.holds) > 0 && !strings.Contains(said, held) {
				t.Fatalf("the run said nothing of %q:\n%s", held, said)
			}
		})
	}

	// A binding that is no federation binding is destroyed as before.
	f := &fakeNorca{region: "eu"}

	if _, err := DestroyStacks(t.Context(), &Runner{Client: f}, &config.GitOpsBinding{Name: "shop"}, &BindingStatus{Stack: "shop"}); err != nil {
		t.Fatal(err)
	}

	if reqs := f.asked(); len(reqs) != 1 || reqs[0].Federation || reqs[0].PruneGuarded {
		t.Fatalf("requests %+v; want a plain destroy", reqs)
	}
}

// A token without agent:read cannot read the region of the servers: the
// destroy of a binding without region still runs, its stack naming no
// region, as before it named the servers' one (in the global region that
// is right; elsewhere set region on the binding).
func TestDestroyStacksWithoutTheRightToReadTheAgent(t *testing.T) {
	f := &fakeNorca{agentStatus: http.StatusForbidden}
	b := &config.GitOpsBinding{Name: "shop"}
	st := &BindingStatus{Stacks: []StackOutcome{{Stack: "shop", Namespace: "production"}}}
	if _, err := DestroyStacks(t.Context(), &Runner{Client: f}, b, st); err != nil {
		t.Fatal(err)
	}
	reqs := f.asked()
	if len(reqs) != 1 {
		t.Fatalf("requests %v", f.called())
	}
	_, files, _, err := readStackArchive(reqs[0].Files)
	if err != nil {
		t.Fatal(err)
	}
	for p, data := range files {
		if strings.HasSuffix(p, "stack.hcl") && strings.Contains(data, "region") {
			t.Fatalf("stack.hcl names a region:\n%s", data)
		}
	}
}

// Only a refusal of the right falls back to a stack without region: a
// server that does not answer (a timeout, 502) stops the destroy, which
// would otherwise send the stack as of global to the servers of another
// region.
func TestDestroyStacksStopsWhenTheAgentDoesNotAnswer(t *testing.T) {
	f := &fakeNorca{agentStatus: http.StatusBadGateway}
	b := &config.GitOpsBinding{Name: "shop"}
	st := &BindingStatus{Stacks: []StackOutcome{{Stack: "shop", Namespace: "production"}}}
	_, err := DestroyStacks(t.Context(), &Runner{Client: f}, b, st)
	if err == nil || !strings.Contains(err.Error(), "set region on the binding") {
		t.Fatalf("err = %v, want the destroy stopped", err)
	}
	if reqs := f.asked(); len(reqs) != 0 {
		t.Fatalf("a stack was sent: %v", f.called())
	}
}
