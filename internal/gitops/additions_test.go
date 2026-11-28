package gitops

import (
	"context"
	"encoding/json"
	"net/http"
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
	st := &BindingStatus{Stacks: []StackOutcome{{Stack: "tree-global", Namespace: "default"}, {Stack: "tree-ns-apps", Namespace: "apps"}}}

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
			`{"Namespace":"apps","Name":"tree-apps","Spec":{"owner":{"kind":"stack","namespace":"apps","name":"tree-ns-apps"}},"Status":{"phase":"deployed","revision":4}},` +
			`{"Namespace":"apps","Name":"other","Spec":{"owner":{"kind":"stack","namespace":"apps","name":"someone"}}}]`
	})
	owned, err := OwnedReleases(t.Context(), api, b, st)
	if err != nil || len(owned) != 1 || owned[0].Release != "tree-apps" || owned[0].Revision != 4 {
		t.Fatalf("owned %+v, %v", owned, err)
	}
}
