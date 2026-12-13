// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"cmp"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/controller"
	"github.com/bacanoo-io/norca/norca/controller/fake"
	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/fedpackage"
	riggersign "github.com/bacanoo-io/norca/rigger/sign"
	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/object"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/tree"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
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

// clusterRequest is a request the fake agent got, with the switches of the
// body of a plan or an apply.
type clusterRequest struct {
	Method, Path, Namespace, Region, Token string

	Prune, Adopt, Federation, PruneGuarded bool
	FederationObject                       string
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
	// onPlan, when set, is called at each plan, before it is answered.
	onPlan func()
	// onApply, when set, is called at each apply, before it is answered.
	onApply func()
	// opPhase is the phase the operations end with; "" is Succeeded.
	opPhase string
	// outcomes are the outcomes of the operations, a JSON list; "" is none.
	outcomes string
	// vars are the Variables the agent answers, by their path.
	vars map[string]string
	// federation answers GET /v1/federation/current; "" is not found.
	// packages answer GET /v1/federation/package/<object> by object; an
	// object without one is not found.
	federation string
	packages   map[string][]byte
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

	req := clusterRequest{Method: r.Method, Path: r.URL.Path, Namespace: ns, Region: q.Get("region"), Token: r.Header.Get("X-Nomad-Token")}
	if r.URL.Path == "/v1/rigger/stack/plan" || r.URL.Path == "/v1/rigger/stack/apply" {
		// The members of a stack request are named as the fields.
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	c.mu.Lock()
	c.requests = append(c.requests, req)
	plan, ok := c.plans[ns]
	refuse, hold, region, onPlan, onApply, opPhase, federation := c.refuse, c.hold, c.region, c.onPlan, c.onApply, c.opPhase, c.federation
	outcomes := cmp.Or(c.outcomes, "[]")
	variable, isVar := c.vars[strings.TrimPrefix(r.URL.Path, "/v1/var/")]
	envelope, isPackage := c.packages[strings.TrimPrefix(r.URL.Path, "/v1/federation/package/")]
	c.mu.Unlock()

	if !ok {
		plan = planAnswer("web", ns, region, "install", "")
	}

	if opPhase == "" {
		opPhase = "Succeeded"
	}

	p := r.URL.Path

	switch {
	case strings.HasPrefix(p, "/v1/var/") && r.Method == http.MethodGet && isVar:
		_, _ = io.WriteString(w, variable)
	case strings.HasPrefix(p, "/v1/var/") && r.Method != http.MethodGet:
		_, _ = io.WriteString(w, "{}")
	case p == "/v1/rigger/stack/plan" && onPlan != nil:
		onPlan()
		_, _ = io.WriteString(w, plan)
	case p == "/v1/rigger/info":
		_, _ = io.WriteString(w, `{"Version":"0.4.0","Evaluation":{"Mode":"`+gitops.EvaluationProcess+`"}}`)
	case p == "/v1/agent/self":
		_, _ = io.WriteString(w, `{"config":{"Region":"`+region+`"}}`)
	case p == "/v1/agent/members":
		_, _ = io.WriteString(w, `{"Members":[{"Name":"s1","Status":"alive","Tags":{"role":"nomad","region":"`+region+`","norca_vsn":"0.4.0"}}]}`)
	case p == "/v1/releases":
		_, _ = io.WriteString(w, "[]")
	case p == "/v1/federation/current" && federation != "":
		_, _ = io.WriteString(w, federation)
	case strings.HasPrefix(p, "/v1/federation/package/") && isPackage:
		_, _ = w.Write(envelope)
	case p == "/v1/rigger/stack/plan" && refuse != 0:
		http.Error(w, "the stack is refused", refuse)
	case p == "/v1/rigger/stack/plan":
		_, _ = io.WriteString(w, plan)
	case p == "/v1/rigger/stack/apply":
		if onApply != nil {
			onApply()
		}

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

		_, _ = io.WriteString(w, `{"Phase":"`+opPhase+`","Finished":true,"Lines":[]}`)
	case strings.HasPrefix(p, "/v1/object/rigger.norca.io/Operation/"):
		name := strings.TrimPrefix(p, "/v1/object/rigger.norca.io/Operation/")
		_, _ = io.WriteString(w, `{"Name":"`+name+`","Status":{"phase":"`+opPhase+`","error":"the operation failed","outcomes":`+outcomes+`}}`)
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

// set changes the fake under its lock.
func (c *testCluster) set(change func(c *testCluster)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	change(c)
}

// setHolds makes the operations from now on end with the release r holding
// these resources, as its outcome names them; none: it holds nothing.
func (c *testCluster) setHolds(held ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.outcomes = ""

	if len(held) > 0 {
		list, _ := json.Marshal(held)
		c.outcomes = `[{"namespace":"norca-system","release":"r","action":"upgrade","held":true,"holds":` + string(list) + `}]`
	}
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
		// The repositories of the tests are file:// ones.
		AllowFileURLs: true,
		Workers:       2, Resync: time.Hour, Debounce: 10 * time.Millisecond, Version: "0.1.0",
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

// settled waits until the run of the binding under way has ended and its
// notifications are delivered.
func (h *harness) settled(binding string) {
	h.t.Helper()
	waitFor(h.t, "the end of the run", func() bool { return !h.c.loop().Running(binding) })
	h.c.notifier.Wait(h.t.Context())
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

// A federation Binding names no region, and the operator puts in none for
// it as it does for the other Bindings: the object as the controller reads
// it is valid and registers, with no region. Paused, so that nothing runs.
func TestReconcile_FederationBindingRegisters(t *testing.T) {
	t.Parallel()

	backend := fake.New()
	h := newHarness(t, backend, "norca-system", map[string]map[string]string{"gitops/federation/token": {"token": "fed-token"}})
	h.start()

	doc, err := json.Marshal(map[string]any{
		"federation":   map[string]any{"trusted_keys": []string{federationKeyPEM(t)}},
		"tokens":       map[string]any{"default": "gitops/federation/token"},
		"policy":       map[string]any{"poll_interval": "1h", "drift_interval": "off"},
		"paused":       true,
		"pause_reason": "no run in this test",
	})
	if err != nil {
		t.Fatal(err)
	}
	putBinding(t, backend, "norca-system", "federation", string(doc))

	st := waitStatus(t, backend, "norca-system", "federation", "the federation binding registered and paused", func(s Status) bool {
		return s.Paused
	})
	if st.IsTrue(controller.ConditionDegraded) || st.LastError != "" {
		t.Fatalf("status %+v", st)
	}

	spec, key, ok := h.c.spec("norca-system.federation")
	if !ok || key.Namespace != "norca-system" || key.Name != "federation" {
		t.Fatalf("not registered: %v %v", ok, key)
	}
	if spec.Federation == nil || spec.Region != "" {
		t.Fatalf("registered spec: federation %+v, region %q", spec.Federation, spec.Region)
	}
}

// Without -allow-file-urls, a Binding whose repository is on the operator's
// host (a file:// URL or a local path) is Degraded and reads nothing: no
// secret, no repository, no request to the servers.
func TestReconcile_FileURLRefused(t *testing.T) {
	t.Parallel()

	repo := newTestRepo(t)
	repo.commit(stackFiles("team-a", "1.0.0"))

	for _, tc := range []struct{ name, url string }{
		{"file URL", repo.url()},
		{"upper-case scheme", "FILE://" + strings.TrimPrefix(repo.url(), "file://")},
		{"local path", repo.dir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			backend := fake.New()
			h := newHarness(t, backend, "team-a", teamSecrets(), func(cfg *controllerConfig) { cfg.AllowFileURLs = false })
			h.start()

			doc := strings.Replace(stackDoc(repo, ""), `"url": "`+repo.url()+`"`, `"url": `+strconv.Quote(tc.url), 1)
			putBinding(t, backend, "team-a", "web", doc)

			st := waitStatus(t, backend, "team-a", "web", "the binding Degraded", func(s Status) bool {
				return s.Phase == gitops.PhaseDegraded
			})

			if !strings.Contains(st.LastError, "-allow-file-urls") || !st.IsTrue(controller.ConditionDegraded) {
				t.Fatalf("status %+v", st)
			}

			if got := h.cluster.asked("/"); len(got) != 0 || len(h.secrets.readPaths()) != 0 || !st.LastPoll.IsZero() {
				t.Fatalf("a refused Binding worked: %+v, secrets %v, last poll %s", got, h.secrets.readPaths(), st.LastPoll)
			}
		})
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
// workbookFiles is a workbook with the jobs gitops (namespace apps) and site
// (namespace web).
func workbookFiles() map[string]string {
	return map[string]string{
		"workbook.hcl": "workbook {\n  name    = \"acme\"\n  version = \"norca.io/workbook/v1alpha1\"\n}\n\n" +
			"requires {\n  norca = \">= 0.3.0\"\n}\n\nstack_order = [\"workbook-ns-apps\"]\n",
		"namespaces/apps/jobs/gitops.norca.hcl": `job "gitops" {}`,
		"namespaces/web/jobs/site.norca.hcl":    `job "site" {}`,
	}
}

// workbookDoc is the spec of the workbook binding norca-system/platform over
// the repository.
func workbookDoc(r *testRepo) string {
	return `{"repository": {"provider": "forgejo", "url": "` + r.url() + `", "branch": "` + r.branch() + `"},
	  "workbook": {}, "tokens": {"default": "gitops/platform/token"}, "policy": {"poll_interval": "1h", "drift_interval": "off"}}`
}

func platformSecrets() map[string]map[string]string {
	return map[string]map[string]string{"gitops/platform/token": {"token": "platform-token"}}
}

// workbookPlans has the fake plan the stacks of workbookFiles: the global
// one unchanged, the others with a change of their job.
func workbookPlans(c *testCluster) {
	c.setPlan("default", planAnswer("workbook-global", "default", "eu-1", "unchanged", ""))
	c.setPlan("apps", planAnswer("workbook-ns-apps", "apps", "eu-1", "upgrade", `{"kind":"job","name":"gitops","action":"update"}`))
	c.setPlan("web", planAnswer("workbook-ns-web", "web", "eu-1", "upgrade", `{"kind":"job","name":"site","action":"update"}`))
}

func TestSelfGuard(t *testing.T) {
	t.Parallel()

	repo := newTestRepo(t)
	repo.commit(workbookFiles())

	backend := fake.New()
	h := newHarness(t, backend, "norca-system", platformSecrets(),
		func(cfg *controllerConfig) { cfg.Self = tree.SelfJob{Namespace: "apps", Job: "gitops"} })
	workbookPlans(h.cluster)
	h.start()

	putBinding(t, backend, "norca-system", "platform", workbookDoc(repo))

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

// refusing is a Leading that refuses once refuse is set: the instance lost
// its lease.
func refusing(refuse *atomic.Bool) func(*controllerConfig) {
	return func(cfg *controllerConfig) {
		cfg.Leading = func(context.Context) error {
			if refuse.Load() {
				return fmt.Errorf("%w: the lease is gone", controller.ErrNotLeader)
			}

			return nil
		}
	}
}

// endedRun reports whether the ring log has a run of the binding that ended
// without success: failed, or stopped (CANCELLED).
func endedRun(c *bindingController, binding string) bool {
	return slices.ContainsFunc(c.ring.Tail(0, binding), func(e gitops.LogEntry) bool { return e.Phase == "FAILED" || e.Phase == "CANCELLED" })
}

// failedRun reports whether the ring log has a failed run of the binding.
func failedRun(c *bindingController, binding string) bool {
	return slices.ContainsFunc(c.ring.Tail(0, binding), func(e gitops.LogEntry) bool { return e.Phase == "FAILED" })
}

// chatReceiver is the target of the notifications of a Binding: it counts
// the events it gets.
type chatReceiver struct {
	mu     sync.Mutex
	bodies []string
}

func (r *chatReceiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)

	r.mu.Lock()
	r.bodies = append(r.bodies, string(body))
	r.mu.Unlock()

	w.WriteHeader(http.StatusOK)
}

func (r *chatReceiver) received() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.bodies)
}

// withChat adds the notification chat of every event to the secrets of the
// Binding name, sent to a receiver it returns, with the member of the spec
// that names it.
func withChat(t *testing.T, name string, secrets map[string]map[string]string) (*chatReceiver, string) {
	t.Helper()

	rc := &chatReceiver{}
	srv := httptest.NewServer(rc)
	t.Cleanup(srv.Close)

	secrets["gitops/"+name+"/chat"] = map[string]string{URLItem: srv.URL + "/hook", AllowedURLsItem: srv.URL + "/"}

	return rc, `"notifications": [{"name": "chat", "url_secret": "gitops/` + name + `/chat", "events": ["failed", "degraded", "applied"]}]`
}

// An instance that loses its lease after the plan sends no apply: every
// request of a run that is not a read is fenced by Leading, the scoped
// clients of a workbook too, and the refused run is no failure: it writes
// nothing and notifies nothing (the new leader runs the binding).
func TestFence_RefusesApplies(t *testing.T) {
	t.Parallel()

	t.Run("stack", func(t *testing.T) {
		t.Parallel()

		repo := newTestRepo(t)
		head := repo.commit(stackFiles("team-a", "1.0.0"))

		var refuse atomic.Bool

		secrets := teamSecrets()
		chat, notifications := withChat(t, "web", secrets)

		backend := fake.New()
		h := newHarness(t, backend, "team-a", secrets, refusing(&refuse))
		h.cluster.set(func(c *testCluster) { c.onPlan = func() { refuse.Store(true) } })
		h.start()

		putBinding(t, backend, "team-a", "web", stackDoc(repo, notifications))
		waitFor(t, "the refused run", func() bool { return endedRun(h.c, "team-a.web") })
		h.settled("team-a.web")

		if got := h.cluster.asked("/v1/rigger/stack/apply"); len(got) != 0 {
			t.Fatalf("applies after the lease was gone: %+v", got)
		}

		st, _ := statusOf(t, backend, "team-a", "web")
		if st.Phase == gitops.PhaseFailed || st.Phase == gitops.PhaseDegraded || st.ConsecutiveFailures != 0 || st.LastError != "" {
			t.Fatalf("the refused run wrote a failure: %+v", st)
		}

		if got := chat.received(); len(got) != 0 {
			t.Errorf("the refused run notified: %v", got)
		}

		if failedRun(h.c, "team-a.web") {
			t.Errorf("the refused run is logged as failed: %+v", h.c.ring.Tail(0, "team-a.web"))
		}

		// The lease is back: the poll of the leader runs the binding again.
		h.cluster.set(func(c *testCluster) { c.onPlan = nil })
		refuse.Store(false)
		h.c.loop().PollAll(t.Context())
		waitStatus(t, backend, "team-a", "web", "the binding run again after the lease came back", func(s Status) bool {
			return s.Phase == gitops.PhaseInSync && s.LastAppliedCommit == head
		})
	})

	t.Run("workbook", func(t *testing.T) {
		t.Parallel()

		repo := newTestRepo(t)
		repo.commit(workbookFiles())

		var refuse atomic.Bool

		secrets := platformSecrets()
		chat, notifications := withChat(t, "platform", secrets)

		backend := fake.New()
		h := newHarness(t, backend, "norca-system", secrets, refusing(&refuse))
		workbookPlans(h.cluster)
		h.cluster.set(func(c *testCluster) { c.onPlan = func() { refuse.Store(true) } })
		h.start()

		doc := strings.TrimSuffix(strings.TrimSpace(workbookDoc(repo)), "}") + ", " + notifications + "}"
		putBinding(t, backend, "norca-system", "platform", doc)
		waitFor(t, "the refused run", func() bool { return endedRun(h.c, "norca-system.platform") })
		h.settled("norca-system.platform")

		if got := h.cluster.asked("/v1/rigger/stack/apply"); len(got) != 0 {
			t.Fatalf("applies after the lease was gone: %+v", got)
		}

		if got := h.cluster.asked("/v1/rigger/stack/plan"); len(got) != 1 {
			t.Fatalf("%d plans, want only the one before the lease was gone", len(got))
		}

		if got := chat.received(); len(got) != 0 {
			t.Fatalf("the refused run notified: %v", got)
		}
	})
}

// The fence of the operator marks its refusal with gitops.ErrNotLeader, so
// that the reconciler takes a refused run for no failure.
func TestFence_WrapsErrNotLeader(t *testing.T) {
	t.Parallel()

	refuse := atomic.Bool{}
	refuse.Store(true)

	h := newHarness(t, fake.New(), "team-a", nil, refusing(&refuse))

	err := h.c.leading(t.Context())
	if !errors.Is(err, gitops.ErrNotLeader) || !errors.Is(err, controller.ErrNotLeader) || err.Error() != "not the leader: the lease is gone" {
		t.Fatalf("the fence refused with %q (%v)", err, err)
	}

	refuse.Store(false)

	if err := h.c.leading(t.Context()); err != nil {
		t.Fatalf("the fence of the leader: %v", err)
	}
}

// The operator's own identity only reads: a request that is not a GET is
// refused before it is sent.
func TestOperatorClient_ReadOnly(t *testing.T) {
	t.Parallel()

	h := newHarness(t, fake.New(), "team-a", nil)

	for _, method := range []string{http.MethodPut, http.MethodPost, http.MethodDelete} {
		if _, _, err := h.c.client.API(t.Context(), method, "/v1/var/gitops/team-a.web/image-updates", nil); !errors.Is(err, errReadOnly) {
			t.Errorf("%s = %v, want errReadOnly", method, err)
		}
	}

	if got := h.cluster.asked("/"); len(got) != 0 {
		t.Fatalf("requests sent: %+v", got)
	}

	status, _, err := h.c.client.API(t.Context(), http.MethodGet, "/v1/releases", nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("GET = %d, %v", status, err)
	}

	if got := h.cluster.asked("/v1/releases"); len(got) != 1 || got[0].Token != operatorToken {
		t.Fatalf("the read %+v", got)
	}
}

// The image updates of a run are settled with the binding's token: a failed
// operation marks its applying image update failed, and the marker is
// written with that token, never the operator's.
func TestImageUpdates_SettledWithTheBindingsToken(t *testing.T) {
	t.Parallel()

	repo := newTestRepo(t)
	repo.commit(stackFiles("team-a", "1.0.0"))

	backend := fake.New()
	h := newHarness(t, backend, "team-a", teamSecrets())
	h.cluster.set(func(c *testCluster) {
		c.opPhase = "Failed"
		c.vars = map[string]string{"gitops/team-a.web/image-updates": `{"Items":{"entries":"[{\"image\":\"api\",\"from\":\"1.0\",\"to\":\"1.1\",\"state\":\"applying\"}]"}}`}
	})
	h.start()

	putBinding(t, backend, "team-a", "web", stackDoc(repo, ""))
	waitFor(t, "the marker written", func() bool {
		return slices.ContainsFunc(h.cluster.asked("/v1/var/"), func(r clusterRequest) bool { return r.Method == http.MethodPut })
	})

	for _, r := range h.cluster.asked("/") {
		if r.Method != http.MethodGet && r.Token != "team-token" {
			t.Errorf("%s %s went with the token %q, want the binding's", r.Method, r.Path, r.Token)
		}
	}
}

// A Binding paused while no instance led does not run when an instance
// takes over: the pause of the spec is set before the first poll.
func TestNewLeader_KeepsThePause(t *testing.T) {
	t.Parallel()

	repo := newTestRepo(t)
	first := repo.commit(stackFiles("team-a", "1.0.0"))

	backend := fake.New()
	a := newHarness(t, backend, "team-a", teamSecrets())
	stopA := a.start()

	putBinding(t, backend, "team-a", "web", stackDoc(repo, ""))
	waitStatus(t, backend, "team-a", "web", "the first commit applied", func(s Status) bool { return s.LastAppliedCommit == first })
	stopA()

	// While nobody leads: a new commit, and the Binding paused.
	repo.commit(stackFiles("team-a", "2.0.0"))
	putBinding(t, backend, "team-a", "web", stackDoc(repo, `"paused": true, "pause_reason": "freeze"`))

	started := time.Now()
	b := newHarness(t, backend, "team-a", teamSecrets())
	b.start()

	waitStatus(t, backend, "team-a", "web", "the poll of the new instance", func(s Status) bool {
		return s.Paused && s.LastPoll.After(started)
	})
	time.Sleep(300 * time.Millisecond) // a run would start meanwhile

	if got := b.cluster.asked("/v1/rigger/stack/"); len(got) != 0 {
		t.Fatalf("the paused binding ran: %+v", got)
	}

	if st, _ := statusOf(t, backend, "team-a", "web"); st.LastAppliedCommit != first {
		t.Fatalf("the paused binding applied %s", st.LastAppliedCommit)
	}
}

// pauseLog is a backend that records the pause of every status written.
type pauseLog struct {
	*fake.Backend

	mu     sync.Mutex
	paused []bool
}

func (p *pauseLog) UpdateObjectStatus(ctx context.Context, kind controller.Kind, namespace, name string, status map[string]any, cas uint64) (*api.CustomObject, error) {
	out, err := p.Backend.UpdateObjectStatus(ctx, kind, namespace, name, status, cas)
	if err == nil {
		paused, _ := status["paused"].(bool)

		p.mu.Lock()
		p.paused = append(p.paused, paused)
		p.mu.Unlock()
	}

	return out, err
}

// undone reports whether a status without the pause was written after one
// with it, and the pauses of the statuses written.
func (p *pauseLog) undone() (bool, []bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	i := slices.Index(p.paused, true)

	return i >= 0 && slices.Contains(p.paused[i:], false), slices.Clone(p.paused)
}

// A Binding paused right as a term starts, after the term found its
// unpaused spec: the term's reconciles wait until the term set the pauses
// it found, so the stale spec undoes no pause, and nothing is applied while
// the binding is paused.
func TestNewLeader_PauseAtTermStart(t *testing.T) {
	t.Parallel()

	repo := newTestRepo(t)
	first := repo.commit(stackFiles("team-a", "1.0.0"))

	backend := fake.New()
	a := newHarness(t, backend, "team-a", teamSecrets())
	stopA := a.start()

	putBinding(t, backend, "team-a", "web", stackDoc(repo, ""))
	waitStatus(t, backend, "team-a", "web", "the first commit applied", func(s Status) bool { return s.LastAppliedCommit == first })
	stopA()

	key := controller.ObjectKey{Namespace: "team-a", Name: "web"}
	log := &pauseLog{Backend: backend}

	var (
		b       *harness
		requeue atomic.Int64
	)

	b = newHarness(t, backend, "team-a", teamSecrets(), func(cfg *controllerConfig) {
		cfg.Backend = log
		cfg.BeforePauses = func(ctx context.Context) {
			// The pause is written after the term found the Binding, and a
			// reconcile of it comes at once.
			putBinding(t, backend, "team-a", "web", stackDoc(repo, `"paused": true, "pause_reason": "freeze"`))

			wait, err := b.c.Reconcile(ctx, key)
			if err != nil {
				t.Errorf("the reconcile at the term start: %v", err)
			}

			requeue.Store(int64(wait))
		}
	})

	started := time.Now()
	b.start()

	waitStatus(t, backend, "team-a", "web", "the pause and the poll of the term", func(s Status) bool {
		return s.Paused && s.PauseReason == "freeze" && s.LastPoll.After(started)
	})

	if got := time.Duration(requeue.Load()); got != loopWait {
		t.Errorf("the reconcile before the pauses were set came back after %s, want %s", got, loopWait)
	}

	// A commit while paused, and a poll of it: plans only.
	repo.commit(stackFiles("team-a", "2.0.0"))

	polled := time.Now()
	b.c.loop().PollAll(t.Context())
	waitStatus(t, backend, "team-a", "web", "the poll of the new commit", func(s Status) bool { return s.LastPoll.After(polled) })
	time.Sleep(300 * time.Millisecond) // a run would start meanwhile

	if undone, written := log.undone(); undone {
		t.Errorf("the pause was undone: the statuses written were paused %v", written)
	}

	if got := b.cluster.asked("/v1/rigger/stack/apply"); len(got) != 0 {
		t.Errorf("the paused binding applied: %+v", got)
	}

	if st, _ := statusOf(t, backend, "team-a", "web"); !st.Paused || st.LastAppliedCommit != first {
		t.Errorf("the status after the poll: paused %t, applied %s", st.Paused, st.LastAppliedCommit)
	}
}

// Unpausing keeps the failures: only resume_request clears them (design
// 6b, point 2).
func TestReconcile_UnpauseKeepsFailures(t *testing.T) {
	t.Parallel()

	repo := newTestRepo(t)
	repo.commit(stackFiles("team-a", "1.0.0"))

	backend := fake.New()
	h := newHarness(t, backend, "team-a", teamSecrets())
	h.cluster.setRefuse(http.StatusBadRequest)
	h.start()

	putBinding(t, backend, "team-a", "web", stackDoc(repo, ""))
	waitStatus(t, backend, "team-a", "web", "the binding Degraded", func(s Status) bool {
		return s.Phase == gitops.PhaseDegraded && s.ConsecutiveFailures == 1
	})

	putBinding(t, backend, "team-a", "web", stackDoc(repo, `"paused": true`))
	waitStatus(t, backend, "team-a", "web", "the binding paused", func(s Status) bool { return s.Paused })

	putBinding(t, backend, "team-a", "web", stackDoc(repo, `"paused": false`))
	st := waitStatus(t, backend, "team-a", "web", "the binding unpaused", func(s Status) bool { return !s.Paused })

	if st.Phase != gitops.PhaseDegraded || st.ConsecutiveFailures != 1 || st.LastError == "" {
		t.Fatalf("the unpause cleared the failures: %+v", st)
	}

	putBinding(t, backend, "team-a", "web", stackDoc(repo, `"resume_request": "r1"`))
	st = waitStatus(t, backend, "team-a", "web", "the failures cleared", func(s Status) bool { return s.ResumeRequestServed == "r1" })

	if st.ConsecutiveFailures != 0 || st.Phase == gitops.PhaseDegraded {
		t.Fatalf("status after the resume %+v", st)
	}
}

// A spec changed while the binding is paused runs when it is unpaused: the
// run it scheduled was skipped, so the change is not served yet
// (doc/errors.md 5.4).
func TestReconcile_SpecChangedWhilePausedRunsAtTheUnpause(t *testing.T) {
	t.Parallel()

	repo := newTestRepo(t)
	first := repo.commit(stackFiles("team-a", "1.0.0"))

	backend := fake.New()
	h := newHarness(t, backend, "team-a", teamSecrets())
	h.start()

	putBinding(t, backend, "team-a", "web", stackDoc(repo, ""))
	waitStatus(t, backend, "team-a", "web", "the first commit applied", func(s Status) bool { return s.LastAppliedCommit == first })

	putBinding(t, backend, "team-a", "web", stackDoc(repo, `"paused": true`))
	waitStatus(t, backend, "team-a", "web", "the binding paused", func(s Status) bool { return s.Paused })

	second := repo.commit(stackFiles("team-a", "2.0.0"))
	putBinding(t, backend, "team-a", "web", stackDoc(repo, `"paused": true, "values": {"replicas": 2}`))
	time.Sleep(200 * time.Millisecond)
	if st, _ := statusOf(t, backend, "team-a", "web"); st.LastAppliedCommit != first {
		t.Fatalf("a paused binding applied %s", st.LastAppliedCommit)
	}

	putBinding(t, backend, "team-a", "web", stackDoc(repo, `"values": {"replicas": 2}`))
	waitStatus(t, backend, "team-a", "web", "the changed spec run at the unpause", func(s Status) bool {
		return !s.Paused && s.LastAppliedCommit == second
	})
}

// The error of an invalid spec is gone when the spec is corrected and paused
// in one edit: the pause the operator sets writes the status first, and the
// Degraded it leaves no longer names InvalidSpec (doc/errors.md 5.5).
func TestReconcile_InvalidSpecCorrectedAndPaused(t *testing.T) {
	t.Parallel()

	repo := newTestRepo(t)
	repo.commit(stackFiles("team-a", "1.0.0"))

	backend := fake.New()
	h := newHarness(t, backend, "team-a", teamSecrets())
	h.start()

	invalid := strings.Replace(stackDoc(repo, ""), "gitops/web/token", "gitops/other/token", 1)
	putBinding(t, backend, "team-a", "web", invalid)
	waitStatus(t, backend, "team-a", "web", "the binding Degraded", func(s Status) bool { return s.Phase == gitops.PhaseDegraded })

	putBinding(t, backend, "team-a", "web", stackDoc(repo, `"paused": true, "pause_reason": "freeze"`))
	waitStatus(t, backend, "team-a", "web", "the corrected binding paused", func(s Status) bool { return s.Paused })
	time.Sleep(200 * time.Millisecond)
	st, _ := statusOf(t, backend, "team-a", "web")
	if st.Phase == gitops.PhaseDegraded || st.LastError != "" || st.IsTrue(controller.ConditionDegraded) {
		t.Fatalf("the corrected binding keeps the error of the invalid spec: phase %s, %q", st.Phase, st.LastError)
	}
}

// fedSigner is a publisher of the federation in the tests: its key signs the
// packages, and the Binding federation trusts its public key.
type fedSigner struct {
	key       *ecdsa.PrivateKey
	publicPEM string
}

func newFedSigner(t *testing.T) fedSigner {
	t.Helper()

	key, err := riggersign.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	pub, err := riggersign.MarshalPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	return fedSigner{key: key, publicPEM: string(pub)}
}

// publish makes the package epoch.version of the federation, the stack
// federation of norca-system whose comment is note, signed for its pair, and
// has the fake agent serve it and name it in its pointer. It returns the
// revision of a binding that applies it.
func (c *testCluster) publish(t *testing.T, s fedSigner, epoch, version uint64, note string) string {
	t.Helper()

	files := fstest.MapFS{
		"stack.hcl": {Data: []byte("# " + note + "\nrigger {\n  name      = \"federation\"\n  namespace = \"norca-system\"\n}\n\n" +
			"module \"ns\" {\n  source = \"./modules/ns\"\n}\n")},
		"modules/ns/metadata.hcl":       {Data: []byte("module {\n  name    = \"ns\"\n  version = \"1.0.0\"\n}\n")},
		"modules/ns/team.namespace.hcl": {Data: []byte("namespace \"team\" {\n  description = \"the team\"\n}\n")},
	}

	eng, err := rigger.New(rigger.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	st, diags := eng.LoadStack(t.Context(), files, ".")
	if diags.HasErrors() {
		t.Fatal(diags.Error())
	}

	digest, err := st.Digest()
	if err != nil {
		t.Fatal(err)
	}

	archive, err := st.Archive()
	if err != nil {
		t.Fatal(err)
	}

	sig, err := riggersign.ForLineage(s.key, digest, "federation", fmt.Sprintf("%d.%d", epoch, version), fedTestLineage)
	if err != nil {
		t.Fatal(err)
	}

	envelope, err := fedpackage.Write(archive, []riggersign.Signature{sig})
	if err != nil {
		t.Fatal(err)
	}

	body, rev := fedCurrent(t, epoch, version, digest)

	c.set(func(c *testCluster) {
		if c.packages == nil {
			c.packages = map[string][]byte{}
		}
		c.packages[fmt.Sprintf("%d.%d-%s", epoch, version, digest)] = envelope
		c.federation = body
	})

	return rev
}

// fedRunDoc is the spec of the Binding federation that trusts the signer,
// with the policy (no poll, no drift check, so that only the spec, the events
// and the test run it), adopt, and more members of the spec.
func fedRunDoc(t *testing.T, s fedSigner, mode string, adopt bool, more map[string]any) string {
	t.Helper()

	spec := map[string]any{
		"federation": map[string]any{"trusted_keys": []string{s.publicPEM}, "adopt": adopt},
		"tokens":     map[string]any{"default": config.FederationTokenSecret},
		"policy":     map[string]any{"mode": mode, "poll_interval": config.GitOpsPollOff, "drift_interval": "off"},
	}
	maps.Copy(spec, more)

	doc, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}

	return string(doc)
}

// fedPlan is the answer of a plan of the stack federation of norca-system in
// eu-1 with one release, ns, of the action and the members of its plan.
func fedPlan(t *testing.T, action string, members map[string]any) string {
	t.Helper()

	rp := map[string]any{
		"release": map[string]string{"namespace": config.SystemNamespace, "name": "ns"},
		"action":  action,
		"module":  map[string]string{"name": "ns", "version": "1.0.0"},
	}
	maps.Copy(rp, members)

	raw, err := json.Marshal(map[string]any{"Plan": map[string]any{
		"stack": config.FederationBinding, "region": "eu-1", "releases": []any{rp}, "outputs": []any{},
	}})
	if err != nil {
		t.Fatal(err)
	}

	return string(raw)
}

// fedApplies are the applies the fake agent got.
func (c *testCluster) fedApplies() []clusterRequest {
	return c.asked("/v1/rigger/stack/apply")
}

// The first run of a new federation Binding only plans, under mode apply
// too: the Binding is OutOfSync and its status names what the apply would
// take over. A sync applies it, with the adopt of the spec, and the next
// package of the pointer applies by itself.
func TestFederationBinding_FirstRunPlans(t *testing.T) {
	t.Parallel()

	backend := fake.New()
	h := newHarness(t, backend, config.SystemNamespace, fedSecrets())
	h.start()

	signer := newFedSigner(t)
	first := h.cluster.publish(t, signer, 1, 1, "first")
	h.cluster.setPlan(config.SystemNamespace, fedPlan(t, "install", map[string]any{
		"takes_over": "resources no release owns: namespace/team",
		"changes":    []any{map[string]any{"kind": "namespace", "name": "team", "action": "update"}},
	}))

	putBinding(t, backend, config.SystemNamespace, config.FederationBinding, fedRunDoc(t, signer, config.GitOpsModeApply, true, nil))

	st := waitStatus(t, backend, config.SystemNamespace, config.FederationBinding, "the first package planned", func(s Status) bool {
		return s.LastGoodCommit == first && s.Phase == gitops.PhaseOutOfSync
	})
	h.settled("norca-system.federation")

	if st.LastAppliedCommit != "" || len(h.cluster.fedApplies()) != 0 {
		t.Fatalf("the first run applied: applied %q, applies %+v", st.LastAppliedCommit, h.cluster.fedApplies())
	}
	if st.TakesOver != "norca-system/ns: an apply takes over resources no release owns: namespace/team" {
		t.Fatalf("takes over %q", st.TakesOver)
	}
	if ready := st.Condition(controller.ConditionReady); ready == nil || !strings.Contains(ready.Message, "namespace/team") {
		t.Fatalf("Ready %+v", ready)
	}

	// A sync applies it, with adopt from the spec.
	putBinding(t, backend, config.SystemNamespace, config.FederationBinding,
		fedRunDoc(t, signer, config.GitOpsModeApply, true, map[string]any{"sync_request": "s1"}))

	st = waitStatus(t, backend, config.SystemNamespace, config.FederationBinding, "the first package applied", func(s Status) bool {
		return s.LastAppliedCommit == first && s.Phase == gitops.PhaseInSync && s.SyncRequestServed == "s1"
	})

	applies := h.cluster.fedApplies()
	if len(applies) != 1 || !applies[0].Adopt || !applies[0].Federation || applies[0].PruneGuarded || applies[0].Token != fedToken {
		t.Fatalf("applies %+v", applies)
	}
	if st.TakesOver != "" {
		t.Fatalf("takes over %q after the apply", st.TakesOver)
	}

	// The next package applies by itself.
	h.settled("norca-system.federation")
	h.cluster.setPlan(config.SystemNamespace, fedPlan(t, "upgrade", map[string]any{
		"changes": []any{map[string]any{"kind": "namespace", "name": "team", "action": "update"}},
	}))
	second := h.cluster.publish(t, signer, 1, 2, "second")
	h.c.pollFederation(t.Context())

	waitStatus(t, backend, config.SystemNamespace, config.FederationBinding, "the second package applied", func(s Status) bool {
		return s.LastAppliedCommit == second && s.Phase == gitops.PhaseInSync
	})

	if n := len(h.cluster.fedApplies()); n != 2 {
		t.Fatalf("%d applies, want 2", n)
	}
}

// Under mode plan-only every package stops at its plan; a sync applies the
// one the pointer names, and the next one stops at its plan again.
func TestFederationBinding_PlanOnlyMode(t *testing.T) {
	t.Parallel()

	backend := fake.New()
	h := newHarness(t, backend, config.SystemNamespace, fedSecrets())
	h.start()

	signer := newFedSigner(t)
	h.cluster.setPlan(config.SystemNamespace, fedPlan(t, "install", nil))
	first := h.cluster.publish(t, signer, 1, 1, "first")

	putBinding(t, backend, config.SystemNamespace, config.FederationBinding, fedRunDoc(t, signer, config.GitOpsModePlanOnly, false, nil))
	waitStatus(t, backend, config.SystemNamespace, config.FederationBinding, "the first package planned", func(s Status) bool {
		return s.LastGoodCommit == first && s.Phase == gitops.PhaseOutOfSync
	})
	h.settled("norca-system.federation")

	second := h.cluster.publish(t, signer, 1, 2, "second")
	h.c.pollFederation(t.Context())
	waitStatus(t, backend, config.SystemNamespace, config.FederationBinding, "the second package planned", func(s Status) bool {
		return s.LastGoodCommit == second && s.Phase == gitops.PhaseOutOfSync
	})
	h.settled("norca-system.federation")

	if n := len(h.cluster.fedApplies()); n != 0 {
		t.Fatalf("%d applies before the sync", n)
	}

	putBinding(t, backend, config.SystemNamespace, config.FederationBinding,
		fedRunDoc(t, signer, config.GitOpsModePlanOnly, false, map[string]any{"sync_request": "s1"}))
	waitStatus(t, backend, config.SystemNamespace, config.FederationBinding, "the second package applied", func(s Status) bool {
		return s.LastAppliedCommit == second && s.Phase == gitops.PhaseInSync
	})
	h.settled("norca-system.federation")

	third := h.cluster.publish(t, signer, 1, 3, "third")
	h.c.pollFederation(t.Context())
	st := waitStatus(t, backend, config.SystemNamespace, config.FederationBinding, "the third package planned", func(s Status) bool {
		return s.LastGoodCommit == third && s.Phase == gitops.PhaseOutOfSync
	})
	h.settled("norca-system.federation")

	if n := len(h.cluster.fedApplies()); n != 1 || st.LastAppliedCommit != second {
		t.Fatalf("%d applies, applied %q; want one apply, of %q", n, st.LastAppliedCommit, second)
	}
}

// An apply whose plan holds a resource reports it in Held. A later run whose
// plan has nothing but what the release holds is InSync, with Held, and
// applies nothing. A prune-guarded request runs once with PruneGuarded, and
// Held empties.
func TestFederationBinding_PruneGuarded(t *testing.T) {
	t.Parallel()

	backend := fake.New()
	h := newHarness(t, backend, config.SystemNamespace, fedSecrets())
	h.start()

	const name, held = "norca-system.federation", "namespace/team: namespace"

	signer := newFedSigner(t)
	heldDelete := map[string]any{"kind": "namespace", "name": "team", "action": "delete", "held": true, "held_reason": "namespace"}

	// The package drops the namespace team, which jobs still use, and changes
	// a variable: the apply holds the delete and changes the variable.
	h.cluster.setPlan(config.SystemNamespace, fedPlan(t, "upgrade", map[string]any{
		"changes": []any{heldDelete, map[string]any{"kind": "variable", "namespace": "norca-system", "name": "v", "action": "update"}},
	}))
	h.cluster.setHolds(held)
	rev := h.cluster.publish(t, signer, 1, 1, "first")

	// run writes the spec with the requests and waits for the end of the run
	// they start.
	run := func(what string, before Status, requests map[string]any) Status {
		t.Helper()

		putBinding(t, backend, config.SystemNamespace, config.FederationBinding, fedRunDoc(t, signer, config.GitOpsModeApply, false, requests))
		st := waitStatus(t, backend, config.SystemNamespace, config.FederationBinding, what, func(s Status) bool {
			return s.LastRun.After(before.LastRun)
		})
		h.settled(name)

		return st
	}

	st := run("the apply", Status{}, map[string]any{"sync_request": "s1"})
	if st.LastAppliedCommit != rev || st.Phase != gitops.PhaseInSync || !slices.Equal(st.Held, []string{held}) {
		t.Fatalf("status %+v; want %s applied, InSync, %q held", st, rev, held)
	}
	if ready := st.Condition(controller.ConditionReady); ready == nil || !strings.Contains(ready.Message, "--prune-guarded") {
		t.Fatalf("Ready %+v", ready)
	}

	// The release holds the namespace now: every plan shows it, and nothing
	// else is to do. The run applies nothing and is InSync.
	h.cluster.setPlan(config.SystemNamespace, fedPlan(t, "upgrade", map[string]any{
		"changes": []any{heldDelete}, "held": []string{held}, "holding": true,
	}))

	st = run("the run of the held plan", st, map[string]any{"sync_request": "s2"})
	if n := len(h.cluster.fedApplies()); n != 1 || st.Phase != gitops.PhaseInSync || !slices.Equal(st.Held, []string{held}) {
		t.Fatalf("%d applies, status %+v; want one apply, InSync and %q held", n, st, held)
	}

	// --prune-guarded: one run with PruneGuarded, which the servers plan
	// without holding the delete, and whose apply holds nothing.
	h.cluster.setHolds()
	h.cluster.setPlan(config.SystemNamespace, fedPlan(t, "upgrade", map[string]any{
		"changes": []any{map[string]any{"kind": "namespace", "name": "team", "action": "delete"}}, "held": []string{held},
	}))

	st = run("the prune-guarded run", st, map[string]any{"sync_request": "s2", "prune_guarded_request": "p1"})
	if st.PruneGuardedRequestServed != "p1" || st.Phase != gitops.PhaseInSync || len(st.Held) != 0 {
		t.Fatalf("status %+v; want p1 served, InSync, nothing held", st)
	}

	applies := h.cluster.fedApplies()
	if len(applies) != 2 || applies[0].PruneGuarded || !applies[1].PruneGuarded || !applies[1].Federation {
		t.Fatalf("applies %+v: want two, PruneGuarded only on the second", applies)
	}

	// The request is served once: the next sync of a change applies without
	// PruneGuarded.
	h.cluster.setPlan(config.SystemNamespace, fedPlan(t, "upgrade", map[string]any{
		"changes": []any{map[string]any{"kind": "variable", "namespace": "norca-system", "name": "v", "action": "update"}},
	}))

	run("the next sync", st, map[string]any{"sync_request": "s3", "prune_guarded_request": "p1"})

	applies = h.cluster.fedApplies()
	if len(applies) != 3 || applies[2].PruneGuarded {
		t.Fatalf("applies %+v: want a third without PruneGuarded", applies)
	}
}

// A package that drops a module removes its release, as the Binding the
// deployer writes has policy.prune: the apply deletes what the release may
// lose and holds what stops work. While only the held deletion is left the
// binding is InSync with it in Held; a prune-guarded request removes it.
func TestFederationBinding_RemovedReleaseHeld(t *testing.T) {
	t.Parallel()

	backend := fake.New()
	h := newHarness(t, backend, config.SystemNamespace, fedSecrets())
	h.start()

	const name, held = "norca-system.federation", "namespace/team: namespace"

	signer := newFedSigner(t)
	heldDelete := map[string]any{"kind": "namespace", "name": "team", "action": "delete", "held": true, "held_reason": "namespace"}
	policy := map[string]any{"mode": config.GitOpsModeApply, "prune": true, "poll_interval": config.GitOpsPollOff, "drift_interval": "off"}

	// The package no longer has the module of the release ns: its removal
	// deletes the job web and holds the namespace team, which jobs still use.
	h.cluster.setPlan(config.SystemNamespace, fedPlan(t, "remove", map[string]any{
		"changes": []any{map[string]any{"kind": "job", "namespace": "team", "name": "web", "action": "delete"}, heldDelete},
	}))
	h.cluster.setHolds(held)
	rev := h.cluster.publish(t, signer, 1, 1, "first")

	run := func(what string, before Status, requests map[string]any) Status {
		t.Helper()

		requests["policy"] = policy
		putBinding(t, backend, config.SystemNamespace, config.FederationBinding, fedRunDoc(t, signer, config.GitOpsModeApply, false, requests))
		st := waitStatus(t, backend, config.SystemNamespace, config.FederationBinding, what, func(s Status) bool {
			return s.LastRun.After(before.LastRun)
		})
		h.settled(name)

		return st
	}

	st := run("the apply of the removal", Status{}, map[string]any{"sync_request": "s1"})
	if st.LastAppliedCommit != rev || st.Phase != gitops.PhaseInSync || !slices.Equal(st.Held, []string{held}) {
		t.Fatalf("status %+v; want %s applied, InSync, %q held", st, rev, held)
	}
	applies := h.cluster.fedApplies()
	if len(applies) != 1 || !applies[0].Prune || applies[0].PruneGuarded {
		t.Fatalf("applies %+v: want one, with Prune, without PruneGuarded", applies)
	}

	// Only the held deletion is left: the run applies nothing.
	h.cluster.setPlan(config.SystemNamespace, fedPlan(t, "remove", map[string]any{
		"changes": []any{heldDelete}, "held": []string{held},
	}))

	st = run("the run of the held removal", st, map[string]any{"sync_request": "s2"})
	if n := len(h.cluster.fedApplies()); n != 1 || st.Phase != gitops.PhaseInSync || !slices.Equal(st.Held, []string{held}) {
		t.Fatalf("%d applies, status %+v; want one apply, InSync and %q held", n, st, held)
	}

	// --prune-guarded: the servers plan the removal without holding, and
	// its apply holds nothing.
	h.cluster.setHolds()
	h.cluster.setPlan(config.SystemNamespace, fedPlan(t, "remove", map[string]any{
		"changes": []any{map[string]any{"kind": "namespace", "name": "team", "action": "delete"}}, "held": []string{held},
	}))

	st = run("the prune-guarded run", st, map[string]any{"sync_request": "s2", "prune_guarded_request": "p1"})
	if st.PruneGuardedRequestServed != "p1" || st.Phase != gitops.PhaseInSync || len(st.Held) != 0 {
		t.Fatalf("status %+v; want p1 served, InSync, nothing held", st)
	}

	applies = h.cluster.fedApplies()
	if len(applies) != 2 || !applies[1].Prune || !applies[1].PruneGuarded {
		t.Fatalf("applies %+v: want a second with Prune and PruneGuarded", applies)
	}
}

// A sync of a person is served by a run that ended it: an operator that stops
// before the run leaves it pending in the status, and the next operator runs
// the binding with it, applying the first package. A prune-guarded request
// written with the Binding counts for no package: the status shows no plan
// yet, so it ends at once, nothing is pruned for it, and the status says to
// ask again after the plan.
func TestFederationBinding_PruneGuardedOfANewBindingEnds(t *testing.T) {
	t.Parallel()

	const name = "norca-system.federation"

	backend := fake.New()
	signer := newFedSigner(t)

	// The first operator sees the requests, but its run would start only
	// after an hour: it stops before.
	first := newHarness(t, backend, config.SystemNamespace, fedSecrets(), func(c *controllerConfig) { c.Debounce = time.Hour })
	stop := first.start()

	putBinding(t, backend, config.SystemNamespace, config.FederationBinding,
		fedRunDoc(t, signer, config.GitOpsModeApply, false, map[string]any{"sync_request": "s1", "prune_guarded_request": "p1"}))
	st := waitStatus(t, backend, config.SystemNamespace, config.FederationBinding, "the requests seen", func(s Status) bool {
		return s.SyncRequestPending == "s1" && s.PruneGuardedRequestServed == "p1"
	})
	stop()

	if st.PruneGuardedRequestPending != "" || !strings.Contains(st.RequestEnded, "ask again after the plan") {
		t.Fatalf("status %+v: want p1 ended, with a word to ask again after the plan", st)
	}

	st, _ = statusOf(t, backend, config.SystemNamespace, config.FederationBinding)
	if st.SyncRequestServed != "" || !st.LastRun.IsZero() {
		t.Fatalf("status %+v: the sync is served before its run", st)
	}

	second := newHarness(t, backend, config.SystemNamespace, fedSecrets())
	second.cluster.setPlan(config.SystemNamespace, fedPlan(t, "upgrade", map[string]any{
		"changes": []any{map[string]any{"kind": "variable", "namespace": "norca-system", "name": "v", "action": "update"}},
	}))
	applied := fedPlan(t, "unchanged", nil)
	second.cluster.set(func(c *testCluster) {
		c.onApply = func() { c.setPlan(config.SystemNamespace, applied) }
	})
	rev := second.cluster.publish(t, signer, 1, 1, "first")
	second.start()

	st = waitStatus(t, backend, config.SystemNamespace, config.FederationBinding, "the run of the sync", func(s Status) bool {
		return s.SyncRequestServed == "s1" && s.LastAppliedCommit == rev
	})
	second.settled(name)

	if st.SyncRequestPending != "" || st.PruneGuardedRequestPending != "" || st.PlannedObject == "" {
		t.Fatalf("status %+v: want the sync served, nothing pending, and the package of the plan named", st)
	}

	if applies := second.cluster.fedApplies(); len(applies) != 1 || applies[0].PruneGuarded {
		t.Fatalf("applies %+v: want one, without PruneGuarded", applies)
	}

	for _, p := range second.cluster.asked("/v1/rigger/stack/plan") {
		if p.PruneGuarded {
			t.Fatalf("a plan with PruneGuarded for a request that ended: %+v", second.cluster.asked("/v1/rigger/stack/plan"))
		}
	}
}

// A request the person takes back while it is pending (the key removed from
// the spec, or set back) is dropped from the status: no run carries it any
// more, and it is not served.
func TestFederationBinding_RequestWithdrawn(t *testing.T) {
	t.Parallel()

	backend := fake.New()
	signer := newFedSigner(t)

	// The run would start only after an hour: the requests stay pending.
	h := newHarness(t, backend, config.SystemNamespace, fedSecrets(), func(c *controllerConfig) { c.Debounce = time.Hour })
	h.start()

	put := func(more map[string]any) {
		putBinding(t, backend, config.SystemNamespace, config.FederationBinding, fedRunDoc(t, signer, config.GitOpsModeApply, false, more))
	}
	pending := func(what, sync, pruneGuarded string) Status {
		return waitStatus(t, backend, config.SystemNamespace, config.FederationBinding, what, func(s Status) bool {
			return s.SyncRequestPending == sync && s.PruneGuardedRequestPending == pruneGuarded
		})
	}

	put(map[string]any{"sync_request": "s1"})
	pending("the request seen", "s1", "")

	put(nil)
	if st := pending("the sync taken back", "", ""); st.SyncRequestServed != "" {
		t.Fatalf("status %+v: a request that was taken back is served", st)
	}
}

// An operator that starts again before the sync of the first package still
// only plans: the next package of the pointer stops at its plan too.
func TestFederationBinding_FirstRunPlansAfterRestart(t *testing.T) {
	t.Parallel()

	const name = "norca-system.federation"

	backend := fake.New()
	signer := newFedSigner(t)

	first := newHarness(t, backend, config.SystemNamespace, fedSecrets())
	first.cluster.setPlan(config.SystemNamespace, fedPlan(t, "install", nil))
	rev1 := first.cluster.publish(t, signer, 1, 1, "first")
	stop := first.start()

	putBinding(t, backend, config.SystemNamespace, config.FederationBinding, fedRunDoc(t, signer, config.GitOpsModeApply, false, nil))
	waitStatus(t, backend, config.SystemNamespace, config.FederationBinding, "the first package planned", func(s Status) bool {
		return s.LastGoodCommit == rev1 && s.Phase == gitops.PhaseOutOfSync
	})
	first.settled(name)
	stop()

	second := newHarness(t, backend, config.SystemNamespace, fedSecrets())
	second.cluster.setPlan(config.SystemNamespace, fedPlan(t, "install", nil))
	rev2 := second.cluster.publish(t, signer, 1, 2, "second")
	second.start()

	// The poll of the new operator finds the next package once the binding
	// is registered.
	waitFor(t, "the second package planned", func() bool {
		second.c.pollFederation(t.Context())
		st, _ := statusOf(t, backend, config.SystemNamespace, config.FederationBinding)

		return st.LastGoodCommit == rev2 && st.Phase == gitops.PhaseOutOfSync
	})
	second.settled(name)

	st, _ := statusOf(t, backend, config.SystemNamespace, config.FederationBinding)
	if n := len(first.cluster.fedApplies()) + len(second.cluster.fedApplies()); n != 0 || st.LastAppliedCommit != "" {
		t.Fatalf("%d applies, applied %q: the restarted operator applied before a sync", n, st.LastAppliedCommit)
	}
}
