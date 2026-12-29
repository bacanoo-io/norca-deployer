// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/controller"
	"github.com/bacanoo-io/norca/norca/controller/fake"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

const (
	testWebhookKey    = "s3cr3t-webhook-key"
	testWebhookSecret = "gitops/web/webhook"
)

// webhookSecrets are the secrets of team-a/web: its token and its webhook
// key.
func webhookSecrets() map[string]map[string]string {
	s := teamSecrets()
	s[testWebhookSecret] = map[string]string{KeyItem: testWebhookKey}

	return s
}

// webhookFixture is a started controller with the Binding team-a/web (a
// webhook, in sync with its first commit) and the server of its mux.
type webhookFixture struct {
	*harness
	repo   *testRepo
	server *httptest.Server
	head   string
}

func newWebhookFixture(t *testing.T, opts ...func(*controllerConfig)) *webhookFixture {
	t.Helper()

	repo := newTestRepo(t)
	head := repo.commit(stackFiles("team-a", "1.0.0"))

	backend := fake.New()
	h := newHarness(t, backend, "team-a", webhookSecrets(), opts...)
	h.start()

	putBinding(t, backend, "team-a", "web", stackDoc(repo, `"webhook": {"secret": "`+testWebhookSecret+`"}`))
	waitStatus(t, backend, "team-a", "web", "the binding in sync", func(s Status) bool {
		return s.Phase == gitops.PhaseInSync && s.LastAppliedCommit == head
	})

	srv := httptest.NewServer(newMux(h.c))
	t.Cleanup(srv.Close)

	return &webhookFixture{harness: h, repo: repo, server: srv, head: head}
}

// pushBody is the payload of a Forgejo push of sha to the branch of repoURL.
func pushBody(repoURL, branch, sha string) []byte {
	return []byte(`{"ref":"refs/heads/` + branch + `","after":"` + sha + `","repository":{"clone_url":"` + repoURL + `"}}`)
}

// sign is the Forgejo signature of body.
func sign(key string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write(body)

	return hex.EncodeToString(mac.Sum(nil))
}

// post sends a signed Forgejo push of body to path of the server; the
// status and the body of the answer.
func post(t *testing.T, url string, body []byte, key string) (int, string) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("X-Forgejo-Event", "push")
	req.Header.Set("X-Forgejo-Signature", sign(key, body))

	return do(t, req)
}

func do(t *testing.T, req *http.Request) (int, string) {
	t.Helper()

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	return resp.StatusCode, string(out)
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}

	return do(t, req)
}

func (f *webhookFixture) hook(binding string) string {
	return f.server.URL + "/webhook?binding=" + binding
}

// A signed push of the binding's repository runs the binding at once, with
// the commit the poll (every hour) would not see.
func TestWebhook_Leader(t *testing.T) {
	t.Parallel()

	f := newWebhookFixture(t)
	second := f.repo.commit(stackFiles("team-a", "2.0.0"))

	status, body := post(t, f.hook("team-a.web"), pushBody(f.repo.url(), f.repo.branch(), second), testWebhookKey)
	if status != http.StatusAccepted {
		t.Fatalf("status %d (%s), want 202", status, body)
	}

	if !strings.Contains(body, `"matched_bindings":1`) || !strings.Contains(body, `"provider":"forgejo"`) {
		t.Errorf("body %s", body)
	}

	waitStatus(t, f.backend, "team-a", "web", "the pushed commit applied", func(s Status) bool {
		return s.LastAppliedCommit == second
	})

	// The same endpoint under its versioned path.
	third := f.repo.commit(stackFiles("team-a", "3.0.0"))

	status, body = post(t, f.server.URL+"/v1/gitops/webhook?binding=team-a.web", pushBody(f.repo.url(), f.repo.branch(), third), testWebhookKey)
	if status != http.StatusAccepted {
		t.Fatalf("v1 status %d (%s), want 202", status, body)
	}

	waitStatus(t, f.backend, "team-a", "web", "the second pushed commit applied", func(s Status) bool {
		return s.LastAppliedCommit == third
	})
}

// A push of another repository, or an event the binding's filters refuse, is
// answered but runs nothing.
func TestWebhook_NoMatchRunsNothing(t *testing.T) {
	t.Parallel()

	f := newWebhookFixture(t)
	applies := len(f.cluster.asked("/v1/rigger/stack/apply"))

	for name, body := range map[string][]byte{
		"another repository": pushBody("https://git.example.com/other/repo.git", f.repo.branch(), "abc"),
		"no repository":      []byte(`{"ref":"refs/heads/` + f.repo.branch() + `","after":"abc"}`),
		"another branch":     pushBody(f.repo.url(), "feature", "abc"),
	} {
		status, out := post(t, f.hook("team-a.web"), body, testWebhookKey)
		if status != http.StatusOK || !strings.Contains(out, `"matched_bindings":0`) {
			t.Errorf("%s: status %d (%s), want 200 with no match", name, status, out)
		}
	}

	time.Sleep(300 * time.Millisecond) // the debounce window of a run that must not come

	if n := len(f.cluster.asked("/v1/rigger/stack/apply")); n != applies {
		t.Errorf("%d applies, want %d", n, applies)
	}
}

// A standby answers 503 before it reads a secret.
func TestWebhook_NonLeader503(t *testing.T) {
	t.Parallel()

	h := newHarness(t, fake.New(), "team-a", webhookSecrets()) // not started: leads nothing
	srv := httptest.NewServer(newMux(h.c))
	t.Cleanup(srv.Close)

	body := pushBody("file:///r", "main", "abc")

	status, out := post(t, srv.URL+"/webhook?binding=team-a.web", body, testWebhookKey)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status %d (%s), want 503", status, out)
	}

	if reads := h.secrets.readPaths(); len(reads) != 0 {
		t.Errorf("a standby read secrets: %v", reads)
	}
}

// An unknown binding, a missing or a wrong signature, a binding without a
// webhook and one whose secret has no key are all answered with the same 401.
func TestWebhook_Refused401(t *testing.T) {
	t.Parallel()

	f := newWebhookFixture(t)
	body := pushBody(f.repo.url(), f.repo.branch(), "abc")

	// A binding without a webhook, and one whose secret has no key item.
	for name, more := range map[string]string{
		"plain": "",
		"nokey": `"webhook": {"secret": "gitops/nokey/webhook"}`,
	} {
		f.secrets.set("gitops/"+name+"/token", map[string]string{"token": "t"})
		f.secrets.set("gitops/"+name+"/webhook", map[string]string{"other": "x"})
		putBinding(t, f.backend, "team-a", name, strings.ReplaceAll(stackDoc(f.repo, more), "gitops/web/", "gitops/"+name+"/"))
	}

	waitFor(t, "the other bindings registered", func() bool {
		_, _, plain := f.c.spec("team-a.plain")
		_, _, nokey := f.c.spec("team-a.nokey")

		return plain && nokey
	})

	unsigned, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.hook("team-a.web"), bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	type answer struct {
		name   string
		status int
		body   string
	}

	var got []answer

	record := func(name string, status int, out string) { got = append(got, answer{name, status, out}) }

	status, out := post(t, f.hook("team-a.nope"), body, testWebhookKey)
	record("unknown binding", status, out)

	status, out = post(t, f.hook(""), body, testWebhookKey)
	record("no binding", status, out)

	status, out = post(t, f.hook("team-a.web"), body, "a-wrong-key")
	record("wrong signature", status, out)

	status, out = do(t, unsigned)
	record("no signature", status, out)

	status, out = post(t, f.hook("team-a.plain"), body, testWebhookKey)
	record("no webhook", status, out)

	status, out = post(t, f.hook("team-a.nokey"), body, testWebhookKey)
	record("no key in the secret", status, out)

	for _, a := range got {
		if a.status != http.StatusUnauthorized || a.body != got[0].body {
			t.Errorf("%s: status %d body %q, want 401 with %q", a.name, a.status, a.body, got[0].body)
		}

		if strings.Contains(a.body, testWebhookKey) || strings.Contains(a.body, testWebhookSecret) {
			t.Errorf("%s: the answer names the key or its path: %q", a.name, a.body)
		}
	}
}

// The key is read once for the requests within 30 s.
func TestWebhook_KeyIsCached(t *testing.T) {
	t.Parallel()

	f := newWebhookFixture(t)
	body := pushBody("https://git.example.com/other/repo.git", f.repo.branch(), "abc")
	read := func() int {
		n := 0

		for _, p := range f.secrets.readPaths() {
			if p == "team-a:"+testWebhookSecret {
				n++
			}
		}

		return n
	}

	if n := read(); n != 0 {
		t.Fatalf("the key was read %d times by the runs, want 0", n)
	}

	for range 3 {
		if status, out := post(t, f.hook("team-a.web"), body, testWebhookKey); status != http.StatusOK {
			t.Fatalf("status %d (%s)", status, out)
		}
	}

	if n := read(); n != 1 {
		t.Errorf("the key was read %d times by three requests, want 1", n)
	}
}

// A body over 25 MiB is refused.
func TestWebhook_BodyTooLarge(t *testing.T) {
	t.Parallel()

	f := newWebhookFixture(t)
	body := bytes.Repeat([]byte{' '}, gitops.MaxWebhookBytes+1)

	if status, _ := post(t, f.hook("team-a.web"), body, testWebhookKey); status != http.StatusRequestEntityTooLarge {
		t.Errorf("status %d, want 413", status)
	}
}

// The answers about the body do not tell a stranger which bindings exist: an
// oversized body gets the same status for a known and an unknown binding.
func TestWebhook_BodyTooLarge_SameForUnknownBinding(t *testing.T) {
	t.Parallel()

	f := newWebhookFixture(t)
	body := bytes.Repeat([]byte{' '}, gitops.MaxWebhookBytes+1)

	for _, binding := range []string{"team-a.web", "team-a.nope", ""} {
		if status, out := post(t, f.hook(binding), body, testWebhookKey); status != http.StatusRequestEntityTooLarge {
			t.Errorf("binding %q: status %d (%s), want 413", binding, status, out)
		}
	}
}

// With every slot of the bodies taken the answer is 503, for a known and an
// unknown binding alike.
func TestWebhook_Busy(t *testing.T) {
	t.Parallel()

	f := newWebhookFixture(t)

	for range gitops.WebhookReaders {
		if !f.c.web.slot() {
			t.Fatal("a slot is taken before the test took them")
		}
	}

	body := pushBody(f.repo.url(), f.repo.branch(), "abc")

	for _, binding := range []string{"team-a.web", "team-a.nope"} {
		if status, out := post(t, f.hook(binding), body, testWebhookKey); status != http.StatusServiceUnavailable {
			t.Errorf("binding %q: status %d (%s), want 503", binding, status, out)
		}
	}

	f.c.web.release()

	if status, out := post(t, f.hook("team-a.web"), pushBody("https://git.example.com/o/r.git", "main", "abc"), testWebhookKey); status != http.StatusOK {
		t.Errorf("after a slot is free: status %d (%s), want 200", status, out)
	}
}

func TestWebhook_OnlyPost(t *testing.T) {
	t.Parallel()

	f := newWebhookFixture(t)

	if status, _ := get(t, f.hook("team-a.web")); status != http.StatusMethodNotAllowed {
		t.Errorf("status %d, want 405", status)
	}
}

func TestHealthz(t *testing.T) {
	t.Parallel()

	h := newHarness(t, fake.New(), "team-a", webhookSecrets()) // not started: no leader
	srv := httptest.NewServer(newMux(h.c))
	t.Cleanup(srv.Close)

	if status, _ := get(t, srv.URL+"/healthz"); status != http.StatusOK {
		t.Errorf("/healthz = %d, want 200", status)
	}
}

// Only the leader passes /healthz/leader.
func TestHealthzLeader(t *testing.T) {
	t.Parallel()

	h := newHarness(t, fake.New(), "team-a", webhookSecrets())
	srv := httptest.NewServer(newMux(h.c))
	t.Cleanup(srv.Close)

	if status, _ := get(t, srv.URL+"/healthz/leader"); status != http.StatusServiceUnavailable {
		t.Errorf("before it leads: %d, want 503", status)
	}

	h.start()
	waitFor(t, "the controller leads", h.c.ctrl.IsLeader)

	if status, _ := get(t, srv.URL+"/healthz/leader"); status != http.StatusOK {
		t.Errorf("leading: %d, want 200", status)
	}
}

// /metrics has the controller's series and the gitops series.
func TestMetrics_BothSets(t *testing.T) {
	t.Parallel()

	f := newWebhookFixture(t, func(cfg *controllerConfig) { cfg.Metrics = controller.NewTextMetrics() })

	post(t, f.hook("team-a.web"), pushBody("https://git.example.com/other/repo.git", "main", "abc"), testWebhookKey)
	post(t, f.hook("team-a.nope"), nil, testWebhookKey)

	status, out := get(t, f.server.URL+"/metrics")
	if status != http.StatusOK {
		t.Fatalf("status %d", status)
	}

	for _, want := range []string{
		"norca_controller_leader",
		"norca_deployer_gitops_runs_total",
		`norca_deployer_gitops_webhook_deliveries_total{provider="forgejo",result="ignored"} 1`,
		`norca_deployer_gitops_webhook_deliveries_total{provider="forgejo",result="unauthorized"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("/metrics lacks %q:\n%s", want, out)
		}
	}
}

// The server serves until its context ends, then shuts down.
func TestServe_ShutsDown(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /ping", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "pong") })

	ctx, cancel := context.WithCancel(t.Context())

	var wg sync.WaitGroup

	serve(ctx, &wg, ln, mux, slog.New(slog.DiscardHandler), "test")

	if status, out := get(t, "http://"+ln.Addr().String()+"/ping"); status != http.StatusOK || out != "pong" {
		t.Fatalf("%d %q", status, out)
	}

	cancel()

	done := make(chan struct{})

	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the server did not shut down")
	}

	if conn, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second); err == nil {
		conn.Close()
		t.Error("the listener still accepts")
	}
}

// The Git host gets its answer after the status has the tag of its push: a leader
// that ends before the run does not take the push with it.
func TestWebhook_TheTagIsWrittenBeforeTheAnswer(t *testing.T) {
	t.Parallel()

	f := newWebhookFixture(t)
	putBinding(t, f.backend, "team-a", "web", stackDoc(f.repo, `"webhook": {"secret": "`+testWebhookSecret+`", "filter_tags": ["v*"]}`))
	waitFor(t, "the filters", func() bool {
		spec, _, ok := f.c.spec("team-a.web")
		return ok && spec.Webhook != nil && len(spec.Webhook.FilterTags) == 1
	})
	f.settled("team-a.web")

	body := bytes.Replace(pushBody(f.repo.url(), "v1", f.head), []byte("refs/heads/"), []byte("refs/tags/"), 1)
	if status, out := post(t, f.hook("team-a.web"), body, testWebhookKey); status != http.StatusAccepted {
		t.Fatalf("status %d (%s), want 202", status, out)
	}

	if st, _ := statusOf(t, f.backend, "team-a", "web"); st.FollowedRef != "refs/tags/v1" {
		t.Fatalf("status %+v", st)
	}
}
