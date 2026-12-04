// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/controller"
	"github.com/bacanoo-io/norca/norca/controller/fake"
	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/object"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/tree"
)

// operatorToken is the operator's own token in the tests: no run applies
// with it.
const operatorToken = "operator-token"

// testRepo is a Git repository of a test, read as file://.
type testRepo struct {
	t    *testing.T
	dir  string
	repo *git.Repository
}

func newTestRepo(t *testing.T) *testRepo {
	t.Helper()

	dir := t.TempDir()

	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}

	return &testRepo{t: t, dir: dir, repo: repo}
}

// commit writes the files and commits them; it returns the commit.
func (r *testRepo) commit(files map[string]string) string {
	r.t.Helper()

	w, err := r.repo.Worktree()
	if err != nil {
		r.t.Fatal(err)
	}

	for name, data := range files {
		path := filepath.Join(r.dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			r.t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			r.t.Fatal(err)
		}

		if _, err := w.Add(name); err != nil {
			r.t.Fatal(err)
		}
	}

	h, err := w.Commit("a commit", &git.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()}})
	if err != nil {
		r.t.Fatal(err)
	}

	return h.String()
}

func (r *testRepo) url() string { return "file://" + filepath.ToSlash(r.dir) }

func (r *testRepo) branch() string {
	r.t.Helper()

	head, err := r.repo.Head()
	if err != nil {
		r.t.Fatal(err)
	}

	return head.Name().Short()
}

// stackFiles is the stack of a stack binding at the subpath stack; the
// version of its module tells the commits apart.
func stackFiles(namespace, version string) map[string]string {
	return map[string]string{"stack/stack.hcl": "rigger {\n  name      = \"web\"\n  namespace = \"" + namespace + "\"\n}\n\n" +
		"module \"cache\" {\n  source  = \"norca/redis\"\n  version = \"" + version + "\"\n}\n"}
}

// clusterRequest is a request the fake agent got.
type clusterRequest struct {
	Method, Path, Namespace, Region, Token string
}

// testCluster is the API of the local agent as the runs of the tests see
// it: the Rigger stack endpoints and what a workbook reads of the servers.
// A stack plans the install of one release unless plans names its plan, and
// its operation succeeds at once.
type testCluster struct {
	url string

	mu       sync.Mutex
	requests []clusterRequest
	plans    map[string]string // by namespace
	refuse   int               // non-zero: the status of every plan
	hold     chan struct{}     // non-nil: the log of an operation waits for it, or for the end of the request
	region   string
	// logAsked gets a value when the log of an operation is asked for.
	logAsked chan struct{}
}

func newTestCluster(t *testing.T, region string) *testCluster {
	t.Helper()

	c := &testCluster{plans: map[string]string{}, region: region, logAsked: make(chan struct{}, 1)}
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	c.url = srv.URL

	return c
}

// planAnswer is the answer of a plan of a stack with one release.
func planAnswer(stack, namespace, region, action, changes string) string {
	return `{"Plan":{"stack":"` + stack + `","region":"` + region + `","releases":[{"release":{"namespace":"` + namespace +
		`","name":"r"},"action":"` + action + `","module":{"name":"r","version":"1.0.0"},"changes":[` + changes + `]}]}}`
}

func (c *testCluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ns := q.Get("namespace")

	c.mu.Lock()
	c.requests = append(c.requests, clusterRequest{Method: r.Method, Path: r.URL.Path, Namespace: ns, Region: q.Get("region"), Token: r.Header.Get("X-Nomad-Token")})
	plan, ok := c.plans[ns]
	refuse, hold, region := c.refuse, c.hold, c.region
	c.mu.Unlock()

	if !ok {
		plan = planAnswer("web", ns, region, "install", "")
	}

	p := r.URL.Path

	switch {
	case p == "/v1/rigger/info":
		_, _ = io.WriteString(w, `{"Version":"0.4.0","Evaluation":{"Mode":"`+gitops.EvaluationProcess+`"}}`)
	case p == "/v1/agent/self":
		_, _ = io.WriteString(w, `{"config":{"Region":"`+region+`"}}`)
	case p == "/v1/agent/members":
		_, _ = io.WriteString(w, `{"Members":[{"Name":"s1","Status":"alive","Tags":{"role":"nomad","region":"`+region+`","norca_vsn":"0.4.0"}}]}`)
	case p == "/v1/releases":
		_, _ = io.WriteString(w, "[]")
	case p == "/v1/rigger/stack/plan" && refuse != 0:
		http.Error(w, "the stack is refused", refuse)
	case p == "/v1/rigger/stack/plan":
		_, _ = io.WriteString(w, plan)
	case p == "/v1/rigger/stack/apply":
		_, _ = io.WriteString(w, `{"namespace":"`+ns+`","name":"op-`+ns+`","status":{"phase":"Running"}}`)
	case strings.HasPrefix(p, "/v1/rigger/operation/") && strings.HasSuffix(p, "/log"):
		select {
		case c.logAsked <- struct{}{}:
		default:
		}

		if hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
		}

		_, _ = io.WriteString(w, `{"Phase":"Succeeded","Finished":true,"Lines":[]}`)
	case strings.HasPrefix(p, "/v1/object/rigger.norca.io/Operation/"):
		name := strings.TrimPrefix(p, "/v1/object/rigger.norca.io/Operation/")
		_, _ = io.WriteString(w, `{"Name":"`+name+`","Status":{"phase":"Succeeded","outcomes":[]}}`)
	default:
		http.NotFound(w, r)
	}
}

// holdLogs has the logs of the operations wait until the test ends.
func (c *testCluster) holdLogs(t *testing.T) {
	t.Helper()

	hold := make(chan struct{})
	c.mu.Lock()
	c.hold = hold
	c.mu.Unlock()
	t.Cleanup(func() { close(hold) })
}

func (c *testCluster) setRefuse(status int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refuse = status
}

func (c *testCluster) setPlan(namespace, plan string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.plans[namespace] = plan
}

// asked returns the requests so far whose path has the prefix.
func (c *testCluster) asked(prefix string) []clusterRequest {
	c.mu.Lock()
	defer c.mu.Unlock()

	var out []clusterRequest

	for _, r := range c.requests {
		if strings.HasPrefix(r.Path, prefix) {
			out = append(out, r)
		}
	}

	return out
}

// harness is a controller of the Bindings over a fake backend, with a fake
// agent and the secrets of one namespace.
type harness struct {
	t       *testing.T
	backend *fake.Backend
	cluster *testCluster
	secrets *fakeSecrets
	c       *bindingController
}

func testLogger(t *testing.T) *slog.Logger {
	t.Helper()

	if testing.Verbose() {
		return slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}

	return slog.New(slog.DiscardHandler)
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

func newHarness(t *testing.T, backend *fake.Backend, namespace string, secrets map[string]map[string]string, opts ...func(*controllerConfig)) *harness {
	t.Helper()

	cluster := newTestCluster(t, "eu-1")
	fs := &fakeSecrets{namespace: namespace, items: secrets}
	cfg := controllerConfig{
		Backend: backend, Secrets: fs, AgentAddr: cluster.url, AgentToken: operatorToken,
		Region: "eu-1", Namespace: "*", WorkbookNamespace: "norca-system",
		Workers: 2, Resync: time.Hour, Debounce: 10 * time.Millisecond, Version: "0.1.0",
		Logger: testLogger(t),
	}

	for _, o := range opts {
		o(&cfg)
	}

	c, err := newBindingController(cfg)
	if err != nil {
		t.Fatal(err)
	}

	return &harness{t: t, backend: backend, cluster: cluster, secrets: fs, c: c}
}

// start runs the controller until the test ends; the function it returns
// stops it earlier and waits for it.
func (h *harness) start() func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)

		if err := h.c.ctrl.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			h.t.Errorf("the controller ended with %v", err)
		}
	}()

	var once sync.Once

	stop := func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
	h.t.Cleanup(stop)

	return stop
}

// running waits until the gitops loop of the controller runs.
func (h *harness) running() {
	h.t.Helper()
	waitFor(h.t, "the gitops loop", func() bool { return h.c.loop() != nil })
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// putBinding writes the Binding namespace/name with the spec doc, as a user
// does with norca object apply.
func putBinding(t *testing.T, backend *fake.Backend, namespace, name, doc string) {
	t.Helper()

	var spec map[string]any
	if err := json.Unmarshal([]byte(doc), &spec); err != nil {
		t.Fatal(err)
	}

	backend.PutObject(&api.CustomObject{Group: Kind.Group, Kind: Kind.Kind, Namespace: namespace, Name: name, Spec: spec})
}

// statusOf is the status of the Binding as the server keeps it; false when
// the Binding is gone.
func statusOf(t *testing.T, backend *fake.Backend, namespace, name string) (Status, bool) {
	t.Helper()

	obj := backend.GetObject(Kind, namespace, name)
	if obj == nil {
		return Status{}, false
	}

	raw, err := json.Marshal(obj.Status)
	if err != nil {
		t.Fatal(err)
	}

	var s Status
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}

	return s, true
}

// waitStatus waits until the status of the Binding meets cond.
func waitStatus(t *testing.T, backend *fake.Backend, namespace, name, what string, cond func(Status) bool) Status {
	t.Helper()

	var last Status

	waitFor(t, what, func() bool {
		s, ok := statusOf(t, backend, namespace, name)
		last = s

		return ok && cond(s)
	})

	return last
}

// stackDoc is the spec of the stack binding team-a/web over the repository;
// more are more members of the spec.
func stackDoc(r *testRepo, more string) string {
	doc := `{"repository": {"provider": "forgejo", "url": "` + r.url() + `", "branch": "` + r.branch() + `", "subpath": "stack"},
	  "tokens": {"default": "gitops/web/token"},
	  "policy": {"poll_interval": "1h", "drift_interval": "off", "max_failures": 1}`
	if more != "" {
		doc += ", " + more
	}

	return doc + "}"
}

func teamSecrets() map[string]map[string]string {
	return map[string]map[string]string{"gitops/web/token": {"token": "team-token"}}
}

// A stack Binding is registered and run: its status is in the object, its
// stack applied with the token of its secret, never the operator's.
func TestReconcile_RegistersAndRuns(t *testing.T) {
	t.Parallel()

	repo := newTestRepo(t)
	head := repo.commit(stackFiles("team-a", "1.0.0"))

	backend := fake.New()
	h := newHarness(t, backend, "team-a", teamSecrets())
	h.start()

	putBinding(t, backend, "team-a", "web", stackDoc(repo, ""))

	st := waitStatus(t, backend, "team-a", "web", "the binding in sync and observed", func(s Status) bool {
		return s.Phase == gitops.PhaseInSync && s.LastAppliedCommit == head && s.SpecHash != ""
	})

	obj := backend.GetObject(Kind, "team-a", "web")
	if !slices.Contains(obj.Finalizers, Finalizer) {
		t.Errorf("finalizers %v, want %s", obj.Finalizers, Finalizer)
	}

	if st.Binding != "team-a.web" || st.ObservedGeneration != obj.Generation || !st.IsTrue(controller.ConditionReady) {
		t.Errorf("status %+v", st)
	}

	applies := h.cluster.asked("/v1/rigger/stack/apply")
	if len(applies) != 1 || applies[0].Namespace != "team-a" {
		t.Fatalf("applies %+v", applies)
	}

	for _, r := range h.cluster.asked("/v1/rigger/") {
		if r.Token != "team-token" {
			t.Errorf("%s %s went with the token %q, want the binding's", r.Method, r.Path, r.Token)
		}
	}
}

// An invalid spec makes the Binding Degraded with the error and an event,
// runs nothing, and a corrected spec runs.
func TestReconcile_InvalidSpec(t *testing.T) {
	t.Parallel()

	repo := newTestRepo(t)
	head := repo.commit(stackFiles("team-a", "1.0.0"))

	backend := fake.New()
	h := newHarness(t, backend, "team-a", teamSecrets())
	h.start()

	// Another Binding's secret.
	invalid := strings.Replace(stackDoc(repo, ""), "gitops/web/token", "gitops/other/token", 1)
	putBinding(t, backend, "team-a", "web", invalid)

	st := waitStatus(t, backend, "team-a", "web", "the binding Degraded", func(s Status) bool {
		return s.Phase == gitops.PhaseDegraded
	})

	degraded := st.Condition(controller.ConditionDegraded)
	if !strings.Contains(st.LastError, "tokens.default") || degraded == nil || degraded.Status != controller.ConditionTrue ||
		degraded.Reason != reasonInvalidSpec || st.IsTrue(controller.ConditionReady) {
		t.Fatalf("status %+v", st)
	}

	waitFor(t, "the event", func() bool {
		for _, e := range backend.ObjectEvents(Kind, "team-a", "web") {
			if e.Reason == reasonInvalidSpec && e.Type == controller.EventTypeWarning && strings.Contains(e.Message, "tokens.default") {
				return true
			}
		}

		return false
	})

	if got := h.cluster.asked("/v1/rigger/"); len(got) != 0 || len(h.secrets.readPaths()) != 0 {
		t.Fatalf("an invalid Binding ran: %+v, secrets %v", got, h.secrets.readPaths())
	}

	putBinding(t, backend, "team-a", "web", stackDoc(repo, ""))

	st = waitStatus(t, backend, "team-a", "web", "the corrected binding in sync", func(s Status) bool {
		return s.Phase == gitops.PhaseInSync && s.LastAppliedCommit == head
	})

	if st.IsTrue(controller.ConditionDegraded) || st.LastError != "" {
		t.Fatalf("status of the corrected binding %+v", st)
	}
}

// A stack binding without a token is Degraded with "no token for stack", and
// nothing applies with the operator's identity.
func TestReconcile_NoTokenDegraded(t *testing.T) {
	t.Parallel()

	repo := newTestRepo(t)
	repo.commit(stackFiles("team-a", "1.0.0"))

	backend := fake.New()
	h := newHarness(t, backend, "team-a", teamSecrets())
	h.start()

	doc := strings.Replace(stackDoc(repo, ""), `"tokens": {"default": "gitops/web/token"},`, "", 1)
	putBinding(t, backend, "team-a", "web", doc)

	st := waitStatus(t, backend, "team-a", "web", "the binding Degraded", func(s Status) bool {
		return s.Phase == gitops.PhaseDegraded
	})

	if !strings.Contains(st.LastError, "no token for stack team-a/web") || st.Retryable || !st.IsTrue(controller.ConditionDegraded) {
		t.Fatalf("status %+v", st)
	}

	if got := h.cluster.asked("/v1/rigger/stack/"); len(got) != 0 {
		t.Fatalf("a binding without a token reached the servers: %+v", got)
	}
}

// Pause, sync and resume through the spec: a paused binding skips the sync
// it is asked for and records it as served; an unpaused one runs the next;
// a resume clears the failures of a Degraded binding.
func TestReconcile_PauseResumeSync(t *testing.T) {
	t.Parallel()

	repo := newTestRepo(t)
	first := repo.commit(stackFiles("team-a", "1.0.0"))

	backend := fake.New()
	h := newHarness(t, backend, "team-a", teamSecrets())
	h.start()

	putBinding(t, backend, "team-a", "web", stackDoc(repo, ""))
	waitStatus(t, backend, "team-a", "web", "the first commit applied", func(s Status) bool { return s.LastAppliedCommit == first })

	putBinding(t, backend, "team-a", "web", stackDoc(repo, `"paused": true, "pause_reason": "freeze"`))
	waitStatus(t, backend, "team-a", "web", "the binding paused", func(s Status) bool { return s.Paused && s.PauseReason == "freeze" })

	second := repo.commit(stackFiles("team-a", "2.0.0"))
	putBinding(t, backend, "team-a", "web", stackDoc(repo, `"paused": true, "pause_reason": "freeze", "sync_request": "s1"`))
	waitStatus(t, backend, "team-a", "web", "the sync served", func(s Status) bool { return s.SyncRequestServed == "s1" })
	waitFor(t, "the skipped sync", func() bool {
		return slices.ContainsFunc(h.c.ring.Tail(0, "team-a.web"), func(e gitops.LogEntry) bool {
			return e.Phase == "SKIPPED" && e.Trigger == gitops.TriggerManual
		})
	})

	if st, _ := statusOf(t, backend, "team-a", "web"); st.LastAppliedCommit != first {
		t.Fatalf("a paused binding applied %s", st.LastAppliedCommit)
	}

	putBinding(t, backend, "team-a", "web", stackDoc(repo, `"sync_request": "s2"`))
	waitStatus(t, backend, "team-a", "web", "the second commit applied", func(s Status) bool {
		return !s.Paused && s.LastAppliedCommit == second && s.SyncRequestServed == "s2"
	})

	// A refused stack fails once: Degraded (max_failures 1).
	h.cluster.setRefuse(http.StatusBadRequest)
	repo.commit(stackFiles("team-a", "3.0.0"))
	putBinding(t, backend, "team-a", "web", stackDoc(repo, `"sync_request": "s3"`))
	waitStatus(t, backend, "team-a", "web", "the binding Degraded", func(s Status) bool {
		return s.Phase == gitops.PhaseDegraded && s.ConsecutiveFailures == 1
	})

	h.cluster.setRefuse(0)
	putBinding(t, backend, "team-a", "web", stackDoc(repo, `"sync_request": "s3", "resume_request": "r1"`))
	st := waitStatus(t, backend, "team-a", "web", "the failures cleared", func(s Status) bool { return s.ResumeRequestServed == "r1" })

	if st.ConsecutiveFailures != 0 || st.Phase == gitops.PhaseDegraded || st.LastFailedCommit != "" {
		t.Fatalf("status after the resume %+v", st)
	}
}

// Two instances with leader election: the standby runs, polls and writes
// nothing; when the leader stops, the standby takes over and polls every
// binding at once.
func TestLeaderOnly(t *testing.T) {
	t.Parallel()

	repo := newTestRepo(t)
	first := repo.commit(stackFiles("team-a", "1.0.0"))
	backend := fake.New()

	election := func(id string) func(*controllerConfig) {
		return func(cfg *controllerConfig) {
			cfg.LeaderElection = &controller.LeaderElectionConfig{
				Namespace: "norca-system", Identity: id, ReleaseOnCancel: true,
				LeaseDuration: 3 * time.Second, RenewDeadline: 2 * time.Second, RetryPeriod: 100 * time.Millisecond,
			}
		}
	}

	a := newHarness(t, backend, "team-a", teamSecrets(), election("a"))
	stopA := a.start()
	waitFor(t, "a leads", a.c.ctrl.IsLeader)

	putBinding(t, backend, "team-a", "web", stackDoc(repo, ""))
	waitStatus(t, backend, "team-a", "web", "the first commit applied", func(s Status) bool { return s.LastAppliedCommit == first })

	b := newHarness(t, backend, "team-a", teamSecrets(), election("b"))
	b.start()
	waitFor(t, "the cache of b", b.c.ctrl.Informer().HasSynced)
	time.Sleep(500 * time.Millisecond) // b campaigns meanwhile

	if b.c.ctrl.IsLeader() || b.c.loop() != nil {
		t.Fatal("b leads too")
	}

	writes := backend.Calls("UpdateObjectStatus")
	key := controller.ObjectKey{Namespace: "team-a", Name: "web"}

	if requeue, err := b.c.Reconcile(t.Context(), key); requeue != time.Minute || err != nil {
		t.Fatalf("the reconcile of the standby = %s, %v", requeue, err)
	}

	if n := backend.Calls("UpdateObjectStatus"); n != writes {
		t.Fatalf("the standby wrote %d statuses", n-writes)
	}

	if got := b.cluster.asked("/"); len(got) != 0 || len(b.secrets.readPaths()) != 0 {
		t.Fatalf("the standby worked: %+v, secrets %v", got, b.secrets.readPaths())
	}

	// A commit no poll of a (every hour) sees: b's first poll applies it.
	second := repo.commit(stackFiles("team-a", "2.0.0"))

	stopA()

	seen := len(a.cluster.asked("/"))

	waitFor(t, "b leads", b.c.ctrl.IsLeader)
	waitStatus(t, backend, "team-a", "web", "the second commit applied by b", func(s Status) bool { return s.LastAppliedCommit == second })

	if len(b.cluster.asked("/v1/rigger/stack/apply")) != 1 {
		t.Fatalf("b applied %+v", b.cluster.asked("/v1/rigger/stack/apply"))
	}

	if n := len(a.cluster.asked("/")); n != seen {
		t.Fatalf("a worked after it stopped: %d requests", n-seen)
	}
}

// A Binding deleted while its run is under way: the run is cancelled, the
// binding unregistered, the finalizer removed, and no status is written
// after the delete.
func TestDeleteDuringRun(t *testing.T) {
	t.Parallel()

	repo := newTestRepo(t)
	repo.commit(stackFiles("team-a", "1.0.0"))

	backend := fake.New()
	h := newHarness(t, backend, "team-a", teamSecrets())
	h.cluster.holdLogs(t)
	h.start()
	h.running()

	putBinding(t, backend, "team-a", "web", stackDoc(repo, ""))

	select {
	case <-h.cluster.logAsked:
	case <-time.After(30 * time.Second):
		t.Fatal("the run did not reach its operation")
	}

	waitStatus(t, backend, "team-a", "web", "the run applying", func(s Status) bool {
		obj := backend.GetObject(Kind, "team-a", "web")
		return s.Phase == gitops.PhaseApplying && obj != nil && s.ObservedGeneration == obj.Generation
	})

	writes := backend.Calls("UpdateObjectStatus")

	backend.RemoveObject(Kind, "team-a", "web")
	waitFor(t, "the Binding gone", func() bool { return backend.GetObject(Kind, "team-a", "web") == nil })

	if n := backend.Calls("UpdateObjectStatus"); n != writes {
		t.Fatalf("%d status writes after the delete", n-writes)
	}

	if _, _, ok := h.c.spec("team-a.web"); ok {
		t.Fatal("the spec of the binding is kept")
	}

	if rec := h.c.loop(); rec == nil || rec.Running("team-a.web") {
		t.Fatal("the run of the binding goes on")
	} else if _, err := rec.Status(t.Context(), "team-a.web"); err == nil {
		t.Fatal("the binding is still registered")
	}
}

// A workbook binding never applies the operator's own job: the stack that
// changes it is held, and so is every stack after it. The empty region of
// the spec is the operator's.
func TestSelfGuard(t *testing.T) {
	t.Parallel()

	repo := newTestRepo(t)
	repo.commit(map[string]string{
		"workbook.hcl": "workbook {\n  name    = \"acme\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n\n" +
			"requires {\n  norca = \">= 0.3.0\"\n}\n\nstack_order = [\"workbook-ns-apps\"]\n",
		"namespaces/apps/jobs/gitops.norca.hcl": `job "gitops" {}`,
		"namespaces/web/jobs/site.norca.hcl":    `job "site" {}`,
	})

	backend := fake.New()
	h := newHarness(t, backend, "norca-system", map[string]map[string]string{"gitops/platform/token": {"token": "platform-token"}},
		func(cfg *controllerConfig) { cfg.Self = tree.SelfJob{Namespace: "apps", Job: "gitops"} })
	h.cluster.setPlan("default", planAnswer("workbook-global", "default", "eu-1", "unchanged", ""))
	h.cluster.setPlan("apps", planAnswer("workbook-ns-apps", "apps", "eu-1", "upgrade", `{"kind":"job","name":"gitops","action":"update"}`))
	h.cluster.setPlan("web", planAnswer("workbook-ns-web", "web", "eu-1", "upgrade", `{"kind":"job","name":"site","action":"update"}`))
	h.start()

	putBinding(t, backend, "norca-system", "platform", `{"repository": {"provider": "forgejo", "url": "`+repo.url()+`", "branch": "`+repo.branch()+`"},
	  "workbook": {}, "tokens": {"default": "gitops/platform/token"}, "policy": {"poll_interval": "1h", "drift_interval": "off"}}`)

	st := waitStatus(t, backend, "norca-system", "platform", "the run of the workbook", func(s Status) bool { return len(s.Stacks) > 0 })

	var apps, web gitops.StackOutcome

	for _, s := range st.Stacks {
		switch s.Stack {
		case "workbook-ns-apps":
			apps = s
		case "workbook-ns-web":
			web = s
		}
	}

	if apps.Outcome != gitops.OutcomeHeld || !strings.Contains(apps.Reason, "own job apps/gitops") || web.Outcome != gitops.OutcomeHeld {
		t.Fatalf("stacks %+v", st.Stacks)
	}

	if got := h.cluster.asked("/v1/rigger/stack/apply"); len(got) != 0 {
		t.Fatalf("applies %+v", got)
	}

	plans := h.cluster.asked("/v1/rigger/stack/plan")
	if len(plans) == 0 {
		t.Fatal("no plan")
	}

	for _, p := range plans {
		if p.Region != "eu-1" || p.Token != "platform-token" {
			t.Errorf("the plan of %s went to region %q with the token %q", p.Namespace, p.Region, p.Token)
		}
	}
}
