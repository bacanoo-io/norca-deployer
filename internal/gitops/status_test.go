// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

func TestBackoff(t *testing.T) {
	for failures, want := range map[int]time.Duration{1: time.Minute, 2: 2 * time.Minute, 3: 4 * time.Minute, 5: 16 * time.Minute, 6: 30 * time.Minute, 20: 30 * time.Minute} {
		if got := backoff(failures); got != want {
			t.Errorf("backoff(%d) = %s, want %s", failures, got, want)
		}
	}
}

func TestIsTransient(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{fmt.Errorf("plan: %w", &apiError{Status: http.StatusBadGateway}), true},
		{fmt.Errorf("plan: %w", &apiError{Status: http.StatusTooManyRequests}), true},
		{fmt.Errorf("plan: %w", &apiError{Status: http.StatusBadRequest, Body: "stack invalid"}), false},
		{&answerError{err: errors.New("cannot unmarshal")}, false},
		{errors.New("dial tcp 10.0.0.1:4646: connect: connection refused"), true},
		{fmt.Errorf("run: %w", context.DeadlineExceeded), true},
		{errors.New("signature verification failed: no key"), false},
		{errors.New("operation demo-1: failed (release cache: rejected)"), false},
		{errors.New("operation demo-1: interrupted, as the 2 before it"), true},
		{Degraded(errors.New("no token for stack x: connection refused")), false},
		{nil, false},
	} {
		if got := IsTransient(tc.err); got != tc.want {
			t.Errorf("IsTransient(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// Unpause ends the pause and keeps the failures; Resume clears both.
func TestBindingStatus_UnpauseKeepsFailures(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	st := &BindingStatus{Binding: "b"}
	st.Failed("c1", errors.New("the stack is invalid"), 1, now)
	st.Pause("freeze")

	st.Unpause()
	if st.Paused || st.PauseReason != "" || st.Phase != PhaseDegraded || st.ConsecutiveFailures != 1 || st.LastFailedCommit != "c1" {
		t.Fatalf("after Unpause %+v", st)
	}

	st.Resume()
	if st.Phase == PhaseDegraded || st.ConsecutiveFailures != 0 || st.LastFailedCommit != "" {
		t.Fatalf("after Resume %+v", st)
	}
}

// A failure marked Degraded makes the binding Degraded at once, keeps the
// text of its error and is not retried; errors.Is finds ErrDegraded through
// a wrap.
func TestBindingStatus_FailedDegraded(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	st := &BindingStatus{Binding: "b"}

	err := fmt.Errorf("prepare: %w", Degraded(errors.New("no token for stack team-a/web")))
	if !errors.Is(err, ErrDegraded) || err.Error() != "prepare: no token for stack team-a/web" {
		t.Fatalf("the marked error %q, Is ErrDegraded %v", err, errors.Is(err, ErrDegraded))
	}

	st.Failed("", err, 3, now)
	if st.Phase != PhaseDegraded || st.Retryable || !st.NextRetry.IsZero() || st.ConsecutiveFailures != 1 || st.LastError != err.Error() {
		t.Fatalf("after a Degraded failure %+v", st)
	}

	if Degraded(nil) != nil {
		t.Fatal("Degraded(nil) is not nil")
	}
}

// The status of a binding through its runs: a good commit is not run
// again, a failure that may pass is retried after the backoff, one that
// can't waits for a new commit, max_failures makes the binding Degraded,
// and pause stops every run.
func TestBindingStatus_Runs(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	st := &BindingStatus{Binding: "b"}

	if ok, _ := st.ShouldRun("a1", 3, now); !ok {
		t.Fatal("a new binding does not run")
	}

	st.Succeeded(&Result{Outcome: OutcomeApplied, Commit: "a1", Operation: "op-1"}, now)
	if st.Phase != PhaseInSync || st.LastAppliedCommit != "a1" || st.LastGoodCommit != "a1" || st.NeedsRun("a1", 3, now) {
		t.Fatalf("after an apply %+v", st)
	}

	// A transient failure of b2: retried after a minute.
	st.Failed("b2", &apiError{Status: http.StatusServiceUnavailable}, 3, now)
	if st.Phase != PhaseFailed || !st.Retryable || st.ConsecutiveFailures != 1 || !st.NextRetry.Equal(now.Add(time.Minute)) {
		t.Fatalf("after a transient failure %+v", st)
	}

	if st.NeedsRun("b2", 3, now.Add(30*time.Second)) || !st.NeedsRun("b2", 3, now.Add(time.Minute)) {
		t.Fatal("the retry is not at its time")
	}

	// Two more: Degraded, and not retried even after the backoff.
	st.Failed("b2", &apiError{Status: http.StatusServiceUnavailable}, 3, now)
	st.Failed("b2", &apiError{Status: http.StatusServiceUnavailable}, 3, now)

	if ok, why := st.ShouldRun("b2", 3, now.Add(time.Hour)); st.Phase != PhaseDegraded || ok || why != "the binding is Degraded after 3 failed runs: it waits for a new commit or gitops resume" {
		t.Fatalf("Degraded: %+v, %v %q", st, ok, why)
	}

	// A new commit runs, and a failure that can't pass is not retried.
	if !st.NeedsRun("c3", 3, now) {
		t.Fatal("a new commit of a Degraded binding does not run")
	}

	st.Failed("c3", errors.New("signature verification failed"), 3, now)
	if st.ConsecutiveFailures != 1 || st.Retryable || st.NeedsRun("c3", 3, now.Add(24*time.Hour)) {
		t.Fatalf("a failure that can't pass %+v", st)
	}

	if _, why := st.ShouldRun("c3", 3, now); why != "the commit c3 failed and is not retried until a new commit or gitops resume" {
		t.Fatalf("a failure that can't pass: %q", why)
	}

	// The good commit again (a revert): it runs, the failure is past.
	if !st.NeedsRun("a1", 3, now) {
		t.Fatal("a revert to the good commit does not run")
	}

	st.Paused, st.PauseReason = true, "maintenance"
	if ok, why := st.ShouldRun("d4", 3, now); ok || why != "the binding is paused: maintenance" {
		t.Fatalf("paused: %v %q", ok, why)
	}
}

// vars is a fake of the Variables API. afterRead runs between a read and its
// answer, as another writer does.
type vars struct {
	mu        sync.Mutex
	items     map[string]map[string]string
	index     map[string]uint64
	puts      int
	afterRead func()
}

func (v *vars) API(ctx context.Context, method, path string, body []byte) (int, string, error) {
	status, answer, err := v.api(ctx, method, path, body)
	if method == http.MethodGet && v.afterRead != nil {
		v.afterRead()
	}

	return status, answer, err
}

func (v *vars) api(_ context.Context, method, path string, body []byte) (int, string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	u, err := url.Parse(path)
	if err != nil {
		return 0, "", err
	}

	key := u.Query().Get("namespace") + "/" + strings.TrimPrefix(u.Path, "/v1/var/")

	switch method {
	case http.MethodGet:
		items, ok := v.items[key]
		if !ok {
			return http.StatusNotFound, "variable not found", nil
		}

		data, _ := json.Marshal(map[string]any{"Items": items, "ModifyIndex": v.index[key]})

		return http.StatusOK, string(data), nil
	case http.MethodPut:
		var in struct {
			Namespace, Path string
			Items           map[string]string
		}
		if err := json.Unmarshal(body, &in); err != nil {
			return http.StatusBadRequest, err.Error(), nil
		}

		if in.Namespace+"/"+in.Path != key {
			return http.StatusBadRequest, "path", nil
		}

		if v.items == nil {
			v.items, v.index = map[string]map[string]string{}, map[string]uint64{}
		}

		if cas := u.Query().Get("cas"); cas != "" && cas != strconv.FormatUint(v.index[key], 10) {
			return http.StatusConflict, `{"ModifyIndex":` + strconv.FormatUint(v.index[key], 10) + `}`, nil
		}

		v.items[key] = in.Items
		v.index[key] = uint64(v.puts) + 10
		v.puts++

		return http.StatusOK, "{}", nil
	}

	return http.StatusMethodNotAllowed, "", nil
}

func TestVariableStore(t *testing.T) {
	api := &vars{}
	store := &VariableStore{Client: api}
	b := &config.GitOpsBinding{Name: "platform", Namespace: "ops"}

	st, err := store.Load(t.Context(), b)
	if err != nil || st.Binding != "platform" || st.Phase != "" {
		t.Fatalf("a binding without a status: %+v, %v", st, err)
	}

	st.Phase, st.LastGoodCommit, st.Paused = PhaseInSync, "a1", true
	if err := store.Save(t.Context(), b, st); err != nil {
		t.Fatal(err)
	}

	if api.items["ops/gitops/platform/status"] == nil {
		t.Fatalf("stored at %v", api.items)
	}

	back, err := store.Load(t.Context(), b)
	if err != nil || back.Phase != PhaseInSync || back.LastGoodCommit != "a1" || !back.Paused {
		t.Fatalf("read back %+v, %v", back, err)
	}

	// The default namespace.
	if err := store.Save(t.Context(), &config.GitOpsBinding{Name: "x"}, &BindingStatus{}); err != nil || api.items["default/gitops/x/status"] == nil {
		t.Fatalf("default namespace: %v %v", err, api.items)
	}
}

func TestHeadCommit(t *testing.T) {
	dir, first, second := localRepo(t)
	url := "file://" + filepath.ToSlash(dir)
	branch := branchOf(t, dir)

	for name, tc := range map[string]struct {
		opts FetchOptions
		want string
		err  string
	}{
		// The repository's default branch is not main (TestFetch_NothingNamedFollowsMain).
		"nothing named":    {FetchOptions{}, "", "has no branch main"},
		"a branch":         {FetchOptions{Branch: branch}, second, ""},
		"a tag":            {FetchOptions{Tag: "v1"}, first, ""},
		"a ref":            {FetchOptions{Ref: "v1"}, first, ""},
		"a pinned commit":  {FetchOptions{Branch: branch, CommitSHA: first}, first, ""},
		"a missing branch": {FetchOptions{Branch: "nope"}, "", "branch nope: not in the repository"},
		// The order of the fetch: another one would look at a commit that does not run.
		"a ref before a branch": {FetchOptions{Ref: "v1", Branch: branch}, first, ""},
		"a ref before a tag":    {FetchOptions{Ref: branch, Tag: "v1"}, second, ""},
		"a tag before a branch": {FetchOptions{Tag: "v1", Branch: branch}, first, ""},
	} {
		t.Run(name, func(t *testing.T) {
			opts := tc.opts
			opts.URL = url

			got, err := HeadCommit(t.Context(), &opts)

			switch {
			case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
				t.Fatalf("HeadCommit error %v, want %q", err, tc.err)
			case tc.err == "" && (err != nil || got != tc.want):
				t.Fatalf("HeadCommit = %s, %v, want %s", got, err, tc.want)
			}
		})
	}
}

// pollFixture is a reconciler of one plan-only binding with a Git server, a
// fake cluster, a clock and a head the test moves.
type pollFixture struct {
	r     *Reconciler
	norca *fakeNorca
	store *MemoryStore
	head  atomic.Value
	now   atomic.Value
}

func newPollFixture(t *testing.T, maxFailures int) *pollFixture {
	t.Helper()

	gitSrv := newTarballServer(t)
	f := &pollFixture{norca: &fakeNorca{}, store: &MemoryStore{}}
	f.head.Store("")
	f.now.Store(time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC))

	f.r = NewReconciler(nil, f.norca, 10*time.Millisecond)
	f.r.SetStore(f.store)
	f.r.now = func() time.Time { return f.now.Load().(time.Time) }
	f.r.head = func(context.Context, *FetchOptions) (string, error) { return f.head.Load().(string), nil }
	f.r.RegisterBinding(config.GitOpsBinding{
		Name: "b", Namespace: "production",
		Policy:  &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly, MaxFailures: &maxFailures},
		Forgejo: &config.RepoConfig{URL: gitSrv + "/o/r.git", Branch: "main"},
	})
	t.Cleanup(f.r.Close)

	return f
}

// poll moves the head and the clock, polls, and waits for the plans.
func (f *pollFixture) poll(t *testing.T, head string, later time.Duration, plans int) *BindingStatus {
	t.Helper()

	f.head.Store(head)
	f.now.Store(f.now.Load().(time.Time).Add(later))
	f.r.PollOnce(t.Context(), "b")
	waitFor(t, func() bool { return f.norca.count(planCall) == plans })
	time.Sleep(50 * time.Millisecond)

	if n := f.norca.count(planCall); n != plans {
		t.Fatalf("%d plans, want %d", n, plans)
	}

	return f.status(t)
}

func (f *pollFixture) status(t *testing.T) *BindingStatus {
	t.Helper()

	waitFor(t, func() bool {
		st, _ := f.store.Load(t.Context(), &config.GitOpsBinding{Name: "b"})
		return st.Phase != PhaseApplying
	})

	st, _ := f.store.Load(t.Context(), &config.GitOpsBinding{Name: "b"})

	return st
}

func TestReconciler_Poll(t *testing.T) {
	f := newPollFixture(t, 2)
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)

	// A new head runs once; the same head again does not.
	st := f.poll(t, a, 0, 1)
	if st.LastGoodCommit != a || st.Phase != PhaseOutOfSync || st.LastPoll.IsZero() {
		t.Fatalf("after the first poll %+v", st)
	}

	f.poll(t, a, time.Minute, 1)

	// The servers fail: retried after the backoff, Degraded after two.
	f.norca.mu.Lock()
	f.norca.refuse = http.StatusServiceUnavailable
	f.norca.mu.Unlock()

	st = f.poll(t, b, 0, 2)
	if st.Phase != PhaseFailed || st.LastFailedCommit != b || !st.Retryable {
		t.Fatalf("after a failure %+v", st)
	}

	f.poll(t, b, 30*time.Second, 2)

	st = f.poll(t, b, time.Minute, 3)
	if st.Phase != PhaseDegraded || st.ConsecutiveFailures != 2 {
		t.Fatalf("after two failures %+v", st)
	}

	f.poll(t, b, time.Hour, 3)

	// gitops sync runs a Degraded binding; pause stops it as well.
	f.norca.mu.Lock()
	f.norca.refuse = 0
	f.norca.mu.Unlock()

	f.r.ScheduleTrigger("b", TriggerManual, &WebhookEvent{Branch: "main", CommitSHA: b})
	waitFor(t, func() bool { return f.norca.count(planCall) == 4 })

	if st = f.status(t); st.Phase != PhaseOutOfSync || st.LastGoodCommit != b || st.ConsecutiveFailures != 0 {
		t.Fatalf("after gitops sync %+v", st)
	}

	paused := *st
	paused.Paused = true
	_ = f.store.Save(t.Context(), &config.GitOpsBinding{Name: "b"}, &paused)

	c := strings.Repeat("c", 40)
	f.poll(t, c, time.Minute, 4)
	f.r.ScheduleTrigger("b", TriggerManual, &WebhookEvent{Branch: "main", CommitSHA: c})
	time.Sleep(100 * time.Millisecond)

	if n := f.norca.count(planCall); n != 4 {
		t.Fatalf("a paused binding ran: %d plans", n)
	}

	if st = f.status(t); st.LastPoll.IsZero() || !st.Paused || st.LastSeenCommit != c || st.LastGoodCommit != b {
		t.Fatalf("a paused binding is not watched %+v", st)
	}
}

// A webhook event is a trigger only: the run takes the head of the branch
// or the tag as the Git host has it when the run starts, never the commit
// of the payload, so a replayed or redelivered old push deploys nothing old
// (review G5.3).
func TestReconciler_AWebhookRunsTheCurrentHead(t *testing.T) {
	old, head := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for name, event := range map[string]*WebhookEvent{
		"a push":    {Event: "push", Branch: "main", CommitSHA: old},
		"a release": {Event: "release", Tag: "v1", CommitSHA: old},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPollFixture(t, 2)
			f.head.Store(head)
			b, _ := f.r.binding("b")
			b.Webhook = &config.WebhookConfig{SecretKey: "s", Events: []string{"push", "release"}, FilterTags: []string{"v*"}}
			f.r.RegisterBinding(b)
			f.r.Schedule("b", event)
			waitFor(t, func() bool { return f.norca.count(planCall) == 1 })
			if got := f.norca.asked()[0].Origin["commit"]; got != head {
				t.Fatalf("the run took commit %s, want the head %s", got, head)
			}
			if st := f.status(t); st.LastSeenCommit != head {
				t.Fatalf("status %+v", st)
			}
		})
	}
}

// newTarballServer is a Git host whose archive API answers the stack of
// the fake cluster's tests.
func newTarballServer(t *testing.T) string {
	t.Helper()

	return newTarballServerOf(t, map[string]string{"r/stack.hcl": stackHCL})
}

// newTarballServerOf is a Git host whose archive API answers these files, at the
// commit sha: the archives of the hosts name their commit.
func newTarballServerOf(t *testing.T, files map[string]string) string {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(tarball(t, sha, files))
	}))
	t.Cleanup(srv.Close)

	return srv.URL
}

// treeApplierFunc is a TreeApplier of a function.
type treeApplierFunc func(context.Context, *config.GitOpsBinding, *FetchResult, *Origin, APIClient, func(Event), *IsolationCheck) (*Result, error)

func (f treeApplierFunc) ApplyTree(ctx context.Context, b *config.GitOpsBinding, res *FetchResult, o *Origin, c APIClient, r func(Event), check *IsolationCheck) (*Result, error) {
	return f(ctx, b, res, o, c, r, check)
}

// A tree binding fetches the root of a tree (workbook.hcl, not stack.hcl) and
// hands it to the tree applier; without one it is refused.
func TestRunner_TreeBinding(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(tarball(t, "", map[string]string{"r/cluster/workbook.hcl": "workbook {}", "r/cluster/shared/x.namespace.hcl": "namespace \"x\" {}"}))
	}))
	t.Cleanup(srv.Close)

	b := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly},
		Forgejo: &config.RepoConfig{URL: srv.URL + "/o/r.git", Branch: "main", Subpath: "cluster"}}

	if _, err := (&Runner{Client: &fakeNorca{}}).Run(t.Context(), b, FetchOptionsFor(b), nil); err == nil || !strings.Contains(err.Error(), "needs the workbook commands") {
		t.Fatalf("no applier: %v", err)
	}

	var got *FetchResult

	applier := treeApplierFunc(func(_ context.Context, _ *config.GitOpsBinding, res *FetchResult, _ *Origin, _ APIClient, _ func(Event), _ *IsolationCheck) (*Result, error) {
		got = res
		return &Result{Outcome: OutcomeInSync}, nil
	})

	res, err := (&Runner{Client: &fakeNorca{}, Tree: applier}).Run(t.Context(), b, FetchOptionsFor(b), nil)
	if err != nil || res.Outcome != OutcomeInSync || got == nil || got.Files["workbook.hcl"] == nil || got.Files["shared/x.namespace.hcl"] == nil {
		t.Fatalf("workbook run: %+v, %v, %+v", res, err, got)
	}

	// A subpath without a manifest is no tree.
	b.Forgejo.Subpath = ""
	if _, err := (&Runner{Client: &fakeNorca{}, Tree: applier}).Run(t.Context(), b, FetchOptionsFor(b), nil); err == nil || !strings.Contains(err.Error(), "no workbook.hcl") {
		t.Fatalf("no manifest: %v", err)
	}
}

// gitops run --adopt reaches the tree applier of a workbook binding for
// that run only: the binding carries nothing, and the next run without it
// adopts nothing.
func TestRunner_TreeBindingAdopt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(tarball(t, "", map[string]string{"r/cluster/workbook.hcl": "workbook {}", "r/cluster/shared/x.namespace.hcl": "namespace \"x\" {}"}))
	}))
	t.Cleanup(srv.Close)

	b := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly},
		Forgejo: &config.RepoConfig{URL: srv.URL + "/o/r.git", Branch: "main", Subpath: "cluster"}}
	before := *b

	var adopted []bool

	applier := treeApplierFunc(func(ctx context.Context, got *config.GitOpsBinding, _ *FetchResult, _ *Origin, _ APIClient, _ func(Event), _ *IsolationCheck) (*Result, error) {
		adopted = append(adopted, AdoptOf(ctx))
		if got.Name != b.Name {
			t.Errorf("the applier got the binding %+v", got)
		}
		return &Result{Outcome: OutcomeInSync}, nil
	})

	for _, adopt := range []bool{true, false} {
		if _, err := (&Runner{Client: &fakeNorca{}, Tree: applier, Adopt: adopt}).Run(t.Context(), b, FetchOptionsFor(b), nil); err != nil {
			t.Fatalf("adopt %t: %v", adopt, err)
		}
	}

	if !slices.Equal(adopted, []bool{true, false}) {
		t.Fatalf("the tree applier saw adopt %v, want [true false]", adopted)
	}

	if !reflect.DeepEqual(*b, before) {
		t.Fatalf("the run changed the binding: %+v", *b)
	}
}

// driftAPI answers the releases of two stacks, the drift of each release,
// and the rollbacks of a heal (the release and the revision of each).
type driftAPI struct {
	*fakeNorca
	mu        sync.Mutex
	drift     map[string]string
	gets      int
	rollbacks []string
	// releases, when set, answers GET /v1/releases in place of the two
	// releases.
	releases string
}

func (d *driftAPI) rolledBack() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.rollbacks)
}

func (d *driftAPI) API(ctx context.Context, method, path string, body []byte) (int, string, error) {
	u, _ := url.Parse(path)
	switch {
	case u.Path == "/v1/releases" && d.releases != "":
		return http.StatusOK, d.releases, nil
	case u.Path == "/v1/releases":
		return http.StatusOK, `[` +
			`{"Namespace":"production","Name":"cache","Spec":{"owner":{"kind":"stack","namespace":"production","name":"demo"}},"Status":{"revision":3}},` +
			`{"Namespace":"production","Name":"other","Spec":{"owner":{"kind":"stack","namespace":"production","name":"someone"}}}]`, nil
	case strings.HasSuffix(u.Path, "/drift"):
		d.mu.Lock()
		defer d.mu.Unlock()
		d.gets++
		name := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/v1/release/"), "/drift")
		if body, ok := d.drift[name]; ok {
			return http.StatusOK, body, nil
		}
		return http.StatusOK, `{"Drifted":false,"Resources":[]}`, nil
	case method == http.MethodPut && strings.HasSuffix(u.Path, "/rollback"):
		var req struct{ Revision uint64 }
		_ = json.Unmarshal(body, &req)
		d.mu.Lock()
		defer d.mu.Unlock()
		name := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/v1/release/"), "/rollback")
		d.rollbacks = append(d.rollbacks, fmt.Sprintf("%s/%s@%d", u.Query().Get("namespace"), name, req.Revision))
		return http.StatusOK, `{"Revision":4}`, nil
	}
	return d.fakeNorca.API(ctx, method, path, body)
}

// The drift of the releases of a binding's stack is recorded in the status;
// with drift = "heal" each drifted release is rolled back to its deployed
// revision, without a plan; another stack's releases are not looked at.
func TestReconciler_Drift(t *testing.T) {
	api := &driftAPI{fakeNorca: &fakeNorca{}, drift: map[string]string{
		"cache": `{"Drifted":true,"Resources":[{"type":"job","name":"cache","reason":"modified"}]}`,
		"other": `{"Drifted":true,"Resources":[{"type":"job","name":"x","reason":"missing"}]}`,
	}}
	store := &MemoryStore{}
	r := NewReconciler(nil, api, 10*time.Millisecond)
	r.SetStore(store)
	t.Cleanup(r.Close)

	gitSrv := newTarballServer(t)
	good := strings.Repeat("a", 40)
	for _, b := range []config.GitOpsBinding{
		{Name: "report", Namespace: "production", Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly}, Forgejo: &config.RepoConfig{URL: gitSrv + "/o/r.git"}},
		{Name: "heal", Namespace: "production", Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly, Drift: config.GitOpsDriftHeal}, Forgejo: &config.RepoConfig{URL: gitSrv + "/o/r.git"}},
	} {
		r.RegisterBinding(b)
		_ = store.Save(t.Context(), &b, &BindingStatus{Binding: b.Name, Stack: "demo", LastGoodCommit: good, Phase: PhaseInSync})
	}

	r.CheckDrift(t.Context(), "report")
	st, _ := store.Load(t.Context(), &config.GitOpsBinding{Name: "report"})
	if len(st.Drifted) != 1 || st.Drifted[0].Release != "cache" || st.Drifted[0].Resources[0].Reason != "modified" || st.LastDriftCheck.IsZero() {
		t.Fatalf("drift %+v", st)
	}
	time.Sleep(50 * time.Millisecond)
	if n := api.count(planCall); n != 0 {
		t.Fatalf("a report binding ran: %d plans", n)
	}

	// A plan-only binding is never healed, even with drift = "heal".
	r.CheckDrift(t.Context(), "heal")
	time.Sleep(50 * time.Millisecond)
	if n := api.count(planCall); n != 0 {
		t.Fatalf("a plan-only binding was healed: %d plans", n)
	}

	// A binding that applies and heals: the drifted release is set back to
	// its deployed revision, without a plan.
	applies := config.GitOpsBinding{Name: "applies", Namespace: "production",
		Policy:  &config.GitOpsPolicy{Mode: config.GitOpsModeApply, Drift: config.GitOpsDriftHeal},
		Verify:  &config.VerifyConfig{PublicKeys: []string{"key"}},
		Forgejo: &config.RepoConfig{URL: gitSrv + "/o/r.git"}}
	r.RegisterBinding(applies)
	_ = store.Save(t.Context(), &applies, &BindingStatus{Binding: "applies", Stack: "demo", LastGoodCommit: good})

	r.CheckDrift(t.Context(), "applies")
	waitFor(t, func() bool {
		for _, e := range r.logger.Tail(20, "applies") {
			if e.Trigger == triggerHeal && e.Phase == "TRIGGER" && e.CommitSHA == good {
				return true
			}
		}
		return false
	})
	if st, _ := store.Load(t.Context(), &applies); st.LastHeal.IsZero() {
		t.Fatalf("no heal recorded %+v", st)
	}
	waitFor(t, func() bool { return len(api.rolledBack()) == 1 })
	if got := api.rolledBack(); got[0] != "production/cache@3" || api.count(planCall) != 0 {
		t.Fatalf("rollbacks %v, %d plans", got, api.count(planCall))
	}

	// The same drift again is not healed a second time. The heal run ends
	// first: its later entries are not a second heal.
	waitFor(t, func() bool {
		for _, e := range r.logger.Tail(50, "applies") {
			if e.Trigger == triggerHeal && (e.Phase == "SUCCESS" || e.Phase == "FAILED") {
				return true
			}
		}
		return false
	})
	before := len(r.logger.Tail(100, "applies"))
	r.CheckDrift(t.Context(), "applies")
	time.Sleep(100 * time.Millisecond)
	for _, e := range r.logger.Tail(100, "applies")[before:] {
		if e.Trigger == triggerHeal && e.Phase == "TRIGGER" {
			t.Fatalf("healed again for the same drift: %+v", e)
		}
	}
}

// Two namespaces may each have a stack of one name: the drift of a binding
// is the drift of the releases of its own stack, by namespace and name, not
// of the stack of that name in another namespace (doc/errors.md 2.4).
func TestReconciler_DriftOfAStackOfTheSameNameInAnotherNamespace(t *testing.T) {
	api := &driftAPI{fakeNorca: &fakeNorca{}, drift: map[string]string{
		"theirs": `{"Drifted":true,"Resources":[{"type":"job","name":"theirs","reason":"modified"}]}`,
	}, releases: `[` +
		`{"Namespace":"production","Name":"ours","Spec":{"owner":{"kind":"stack","namespace":"production","name":"web"}},"Status":{"revision":3}},` +
		`{"Namespace":"staging","Name":"theirs","Spec":{"owner":{"kind":"stack","namespace":"staging","name":"web"}},"Status":{"revision":7}}]`}
	store := &MemoryStore{}
	r := NewReconciler(nil, api, 10*time.Millisecond)
	r.SetStore(store)
	t.Cleanup(r.Close)

	b := config.GitOpsBinding{Name: "web", Namespace: "production",
		Policy:  &config.GitOpsPolicy{Mode: config.GitOpsModeApply, Drift: config.GitOpsDriftHeal},
		Verify:  &config.VerifyConfig{PublicKeys: []string{"key"}},
		Forgejo: &config.RepoConfig{URL: newTarballServer(t) + "/o/r.git"}}
	r.RegisterBinding(b)
	_ = store.Save(t.Context(), &b, &BindingStatus{Binding: b.Name, Stack: "web", LastGoodCommit: strings.Repeat("a", 40), Phase: PhaseInSync})

	r.CheckDrift(t.Context(), "web")
	st, _ := store.Load(t.Context(), &b)
	if len(st.Drifted) != 0 {
		t.Fatalf("the drift of another namespace's stack was taken: %+v", st)
	}
	time.Sleep(50 * time.Millisecond)
	if got := api.rolledBack(); len(got) != 0 {
		t.Fatalf("another namespace's release was healed: %v", got)
	}
}

// After gitops destroy the binding's stacks are gone: resume installs the
// last commit again, and the binding is not in sync meanwhile. The last
// applied commit stays, for gitops rollback and the status
// (doc/errors.md 2.6).
func TestBindingStatus_DestroyedRunsAgainAfterResume(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	st := &BindingStatus{Binding: "b", Phase: PhaseInSync, LastSeenCommit: "c1", LastGoodCommit: "c1", LastGoodRef: "refs/heads/main", LastAppliedCommit: "c1"}

	st.Destroyed()
	if !st.Paused || st.Phase == PhaseInSync || st.LastAppliedCommit != "c1" {
		t.Fatalf("after Destroyed %+v", st)
	}

	st.Resume()
	if !st.NeedsRun("c1", 3, now) {
		t.Fatalf("resume does not install the commit again: %+v", st)
	}
}

// A run that succeeds ends the wait for the change window whatever it
// found: one at the opening with nothing to apply left the binding
// "waiting", and a restart armed the timer again (doc/errors.md 2.16).
// A run outside the window sets the wait again after Succeeded.
func TestSucceededEndsTheWindowWait(t *testing.T) {
	now := time.Date(2026, 12, 2, 7, 1, 0, 0, time.UTC)
	for _, outcome := range []string{OutcomeApplied, OutcomeInSync, OutcomePlanned} {
		st := &BindingStatus{WindowWait: now.Add(-time.Minute)}
		st.Succeeded(&Result{Outcome: outcome, Commit: "c1"}, now)
		if !st.WindowWait.IsZero() {
			t.Errorf("%s: still waits until %s", outcome, st.WindowWait)
		}
	}
}

// UpdateStatus makes its change on the status as it is when it writes:
// what the daemon wrote while a command ran (a rollback, a destroy) stays
// (doc/errors.md 2.16).
func TestUpdateStatusKeepsWhatWasWrittenMeanwhile(t *testing.T) {
	b := &config.GitOpsBinding{Name: "shop"}
	store := &MemoryStore{}
	if err := store.Save(t.Context(), b, &BindingStatus{Binding: "shop", LastSeenCommit: "c1"}); err != nil {
		t.Fatal(err)
	}
	// The daemon, while the command ran.
	if err := store.Save(t.Context(), b, &BindingStatus{Binding: "shop", LastSeenCommit: "c2", ConsecutiveFailures: 2}); err != nil {
		t.Fatal(err)
	}

	st, err := UpdateStatus(t.Context(), store, b, (*BindingStatus).Destroyed)
	if err != nil {
		t.Fatal(err)
	}
	saved, _ := store.Load(t.Context(), b)
	if !saved.Paused || saved.LastSeenCommit != "c2" || saved.ConsecutiveFailures != 2 || st.LastSeenCommit != "c2" {
		t.Fatalf("saved %+v", saved)
	}
}

// A commit planned outside the change window is applied by a poll once
// the window has opened when the run at the opening did not happen (the
// binding was paused then, the daemon stopped): its plan made it the
// good commit, and a poll took it as applied (doc/errors.md 2.16).
func TestNeedsRunAfterTheWindowOpenedWithoutItsRun(t *testing.T) {
	opens := time.Date(2026, 12, 2, 7, 0, 0, 0, time.UTC)
	st := &BindingStatus{Phase: PhaseOutOfSync, LastSeenCommit: "c1", LastGoodCommit: "c1", WindowWait: opens}
	if st.NeedsRun("c1", 3, opens.Add(-time.Minute)) {
		t.Fatal("a run before the window opens")
	}
	if !st.NeedsRun("c1", 3, opens.Add(time.Hour)) {
		t.Fatal("no run after the window opened")
	}
}

// The status keeps the outputs of a stack within a budget: one output too
// large for the 64 KiB status Variable is noted, not kept, so the status
// is still written (doc/errors.md 2.16).
func TestSucceededKeepsTheOutputsWithinABudget(t *testing.T) {
	big, _ := json.Marshal(strings.Repeat("x", 70<<10))
	st := &BindingStatus{}
	st.Succeeded(&Result{Outcome: OutcomeApplied, Commit: "c1", Outputs: map[string]json.RawMessage{
		"url": json.RawMessage(`"https://shop"`), "manifest": big,
	}}, time.Now())
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > 32<<10 {
		t.Fatalf("the status is %d bytes", len(raw))
	}
	if string(st.Outputs["url"]) != `"https://shop"` {
		t.Fatalf("url %s", st.Outputs["url"])
	}
	var note string
	if err := json.Unmarshal(st.Outputs["manifest"], &note); err != nil || !strings.Contains(note, "not kept") {
		t.Fatalf("manifest %.80s", st.Outputs["manifest"])
	}
}

// No drift is checked while a run of the binding is under way: the
// releases it is applying differ from what they last applied, and that
// would be recorded (and healed) as drift (doc/errors.md 2.16).
func TestCheckDriftWaitsForTheRun(t *testing.T) {
	api := &driftAPI{fakeNorca: &fakeNorca{}, drift: map[string]string{
		"cache": `{"Drifted":true,"Resources":[{"type":"job","name":"cache","reason":"modified"}]}`,
	}}
	store := &MemoryStore{}
	r := NewReconciler(nil, api, time.Hour)
	r.SetStore(store)
	t.Cleanup(r.Close)
	b := config.GitOpsBinding{Name: "report", Namespace: "production", Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly},
		Forgejo: &config.RepoConfig{URL: "https://git.example/o/r.git"}}
	r.RegisterBinding(b)
	_ = store.Save(t.Context(), &b, &BindingStatus{Binding: b.Name, Stack: "demo", LastGoodCommit: strings.Repeat("a", 40), Phase: PhaseApplying})

	r.mu.Lock()
	r.debouncers[b.Name] = &debouncer{running: true}
	r.mu.Unlock()
	r.CheckDrift(t.Context(), b.Name)

	if st, _ := store.Load(t.Context(), &b); len(st.Drifted) != 0 || !st.LastDriftCheck.IsZero() {
		t.Fatalf("checked during the run: %+v", st)
	}
}

// Two writers of a status keep what each of them wrote: a write that comes
// between the read and the write of another one is read again. A status that is
// written again and again in between is an error, and not a loss.
func TestUpdateStatus_TwoWriters(t *testing.T) {
	b := &config.GitOpsBinding{Name: "shop"}
	for name, had := range map[string]bool{"the first status": false, "a status that is there": true} {
		t.Run(name, func(t *testing.T) {
			api := &vars{}
			store := &VariableStore{Client: api}
			if had {
				if _, err := UpdateStatus(t.Context(), store, b, func(st *BindingStatus) { st.LastSeenCommit = "c1" }); err != nil {
					t.Fatal(err)
				}
			}
			// The daemon records a pushed tag while gitops pause runs.
			api.afterRead = func() {
				api.afterRead = nil
				if _, err := UpdateStatus(t.Context(), store, b, func(st *BindingStatus) { st.FollowedRef = "refs/tags/v1" }); err != nil {
					t.Fatal(err)
				}
			}
			st, err := UpdateStatus(t.Context(), store, b, func(st *BindingStatus) { st.Pause("incident") })
			if err != nil {
				t.Fatal(err)
			}
			saved, err := store.Load(t.Context(), b)
			st.Updated, saved.Updated = time.Time{}, time.Time{}
			if err != nil || !reflect.DeepEqual(st, saved) {
				t.Fatalf("returned %+v, saved %+v, %v", st, saved, err)
			}
			if !saved.Paused || saved.FollowedRef != "refs/tags/v1" || (saved.LastSeenCommit != "") != had {
				t.Fatalf("a write is lost: %+v", saved)
			}
		})
	}

	t.Run("no end", func(t *testing.T) {
		api := &vars{}
		store := &VariableStore{Client: api}
		reads := 0
		api.afterRead = func() {
			reads++
			body := []byte(`{"Namespace":"default","Path":"gitops/shop/status","Items":{"status":"{\"lastSeenCommit\":\"other\"}"}}`)
			if status, answer, _ := api.api(t.Context(), http.MethodPut, "/v1/var/gitops/shop/status?namespace=default", body); status != http.StatusOK {
				t.Fatal(answer)
			}
		}
		_, err := UpdateStatus(t.Context(), store, b, func(st *BindingStatus) { st.Pause("incident") })
		if err == nil || !strings.Contains(err.Error(), "shop") || reads > 20 {
			t.Fatalf("error %v after %d reads", err, reads)
		}
		api.afterRead = nil
		if saved, err := store.Load(t.Context(), b); err != nil || saved.LastSeenCommit != "other" || saved.Paused {
			t.Fatalf("saved %+v, %v", saved, err)
		}
	})
}

// Save puts a status in the place of the one of a binding.
func (v *VariableStore) Save(ctx context.Context, b *config.GitOpsBinding, st *BindingStatus) error {
	_, err := v.Change(ctx, b, func(cur *BindingStatus) { *cur = *st })
	return err
}
