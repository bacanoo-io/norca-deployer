// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// receiver records the bodies posted to it and answers with its script of
// statuses; the last one stays.
type receiver struct {
	mu       sync.Mutex
	bodies   []string
	statuses []int
}

func (rc *receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	rc.mu.Lock()
	rc.bodies = append(rc.bodies, string(body))
	status := http.StatusOK
	if len(rc.statuses) > 0 {
		status = rc.statuses[0]
		if len(rc.statuses) > 1 {
			rc.statuses = rc.statuses[1:]
		}
	}
	rc.mu.Unlock()
	w.WriteHeader(status)
}

func (rc *receiver) received() []string {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return append([]string{}, rc.bodies...)
}

func newNotifier(targets []config.GitOpsNotification, logger *RingLogger, m *Metrics) *Notifier {
	n := NewNotifier(targets, logger, m)
	n.backoff = func(int) time.Duration { return time.Millisecond }
	return n
}

func TestNotificationBody(t *testing.T) {
	note := Notification{Event: config.NotifyFailed, Binding: "shop", Commit: strings.Repeat("a", 40), Operation: "op-1",
		Summary: "the run failed", Error: "boom", Time: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)}

	for _, tc := range []struct{ format, want string }{
		{"", `"event":"failed","binding":"shop","commit":"` + strings.Repeat("a", 40) + `","operation":"op-1","summary":"the run failed","error":"boom"`},
		{config.NotificationFormatSlack, `{"text":"[failed] gitops binding shop: the run failed (commit aaaaaaaaaaaa), operation op-1\nboom"}`},
		{config.NotificationFormatMattermost, `"username":"norca-deployer"`},
	} {
		t.Run("format "+tc.format, func(t *testing.T) {
			body, err := notificationBody(tc.format, note)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(body), tc.want) {
				t.Fatalf("body %s, want %s", body, tc.want)
			}
		})
	}

	drift := notificationText(Notification{Event: config.NotifyDrifted, Binding: "shop", Summary: "releases drifted: 1",
		Drifted: []DriftedRelease{{Namespace: "apps", Release: "web", Resources: []DriftResource{{Type: "job", Name: "web", Reason: "modified"}}}}})
	if !strings.Contains(drift, "\n- apps/web: job web modified") {
		t.Fatalf("drift text %q", drift)
	}
}

// A target gets the events and the bindings it names; a 5xx is tried
// again, a 4xx is not, and a failure is logged and counted without the URL,
// which holds the token of the webhook.
func TestNotifier_Deliver(t *testing.T) {
	ok, flaky, refusing := &receiver{}, &receiver{statuses: []int{502, 200}}, &receiver{statuses: []int{403}}
	servers := map[string]*httptest.Server{}
	for name, rc := range map[string]*receiver{"ok": ok, "flaky": flaky, "refusing": refusing} {
		servers[name] = httptest.NewServer(rc)
		t.Cleanup(servers[name].Close)
	}

	logger, metrics := NewRingLogger(10), NewMetrics()
	n := newNotifier([]config.GitOpsNotification{
		{Name: "ok", URL: servers["ok"].URL + "/hooks/secret-token", Events: []string{config.NotifyFailed}, Bindings: []string{"shop"}},
		{Name: "flaky", URL: servers["flaky"].URL, Format: config.NotificationFormatSlack},
		{Name: "refusing", URL: servers["refusing"].URL + "/hooks/secret-token"},
	}, logger, metrics)

	n.Notify(Notification{Event: config.NotifyFailed, Binding: "shop", Summary: "the run failed"})
	n.Notify(Notification{Event: config.NotifyApplied, Binding: "shop", Summary: "applied"})
	n.Notify(Notification{Event: config.NotifyFailed, Binding: "other", Summary: "the run failed"})
	n.Wait(t.Context())

	if got := ok.received(); len(got) != 1 || !strings.Contains(got[0], `"binding":"shop"`) {
		t.Fatalf("ok got %v", got)
	}
	if got := flaky.received(); len(got) != 4 {
		t.Fatalf("flaky got %d bodies, want 3 notifications and one retry", len(got))
	}
	if got := refusing.received(); len(got) != 3 {
		t.Fatalf("refusing got %d bodies, want 3 without retries", len(got))
	}

	var warned int
	for _, e := range logger.All() {
		if strings.Contains(e.Error, "secret-token") || strings.Contains(e.Details, "secret-token") {
			t.Fatalf("the URL is logged: %+v", e)
		}
		if e.Phase == "WARN" && strings.Contains(e.Details, "notification refusing") && strings.Contains(e.Error, "HTTP 403") {
			warned++
		}
	}
	if warned != 3 {
		t.Fatalf("%d warnings, want 3: %+v", warned, logger.All())
	}

	var text strings.Builder
	metrics.Write(&text)
	for _, want := range []string{
		`norca_deployer_gitops_notifications_total{notification="flaky",result="sent"} 3`,
		`norca_deployer_gitops_notifications_total{notification="refusing",result="failed"} 3`,
		`norca_deployer_gitops_notifications_total{notification="ok",result="sent"} 1`,
	} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("metrics lack %s:\n%s", want, text.String())
		}
	}
}

// A receiver that can't be reached: the error does not repeat the URL
// (its host may stay; the token is in the path).
func TestNotifier_UnreachableHidesTheURL(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	target := srv.URL + "/hooks/secret-token"
	srv.Close()

	logger := NewRingLogger(10)
	n := newNotifier([]config.GitOpsNotification{{Name: "gone", URL: target}}, logger, nil)
	n.Notify(Notification{Event: config.NotifyFailed, Binding: "shop"})
	n.Wait(t.Context())

	all := logger.All()
	if len(all) != 1 || all[0].Error == "" || strings.Contains(all[0].Error, "secret-token") {
		t.Fatalf("entries %+v", all)
	}
}

// The reconciler notifies a failed run, Degraded once at max_failures, an
// applied commit, and a heal as healed; the metrics count the runs.
func TestReconciler_Notifies(t *testing.T) {
	rc := &receiver{}
	srv := httptest.NewServer(rc)
	t.Cleanup(srv.Close)

	release, key := newKey(t, "release")
	stranger, _ := newKey(t, "stranger")
	r := newSignedRepo(t, release, stranger)
	branch := branchOf(t, r.dir)

	f := &driftAPI{fakeNorca: &fakeNorca{}, drift: map[string]string{
		"cache": `{"Drifted":true,"Resources":[{"type":"job","name":"cache","reason":"modified"}]}`,
	}}
	rec := NewReconciler(NewRingLogger(50), f, time.Millisecond)
	defer rec.Close()
	metrics := NewMetrics()
	notifier := newNotifier([]config.GitOpsNotification{{Name: "all", URL: srv.URL}}, nil, metrics)
	rec.SetMetrics(metrics)
	rec.SetNotifier(notifier)
	maxFailures := 2
	rec.RegisterBinding(config.GitOpsBinding{Name: "b", Namespace: "production",
		Forgejo: &config.RepoConfig{URL: "file://" + filepath.ToSlash(r.dir), Branch: branch},
		Verify:  &config.VerifyConfig{PublicKeys: []string{key}},
		Policy:  &config.GitOpsPolicy{MaxFailures: &maxFailures, Drift: config.GitOpsDriftHeal}})

	ctx := context.Background()
	// Two failures: failed, failed and Degraded.
	for range 2 {
		_ = rec.ReconcileBinding(ctx, "b", TriggerManual, &WebhookEvent{Branch: branch, CommitSHA: r.unsigned})
	}
	// A good commit, then a heal of it.
	if err := rec.ReconcileBinding(ctx, "b", TriggerManual, &WebhookEvent{Branch: branch, CommitSHA: r.signed}); err != nil {
		t.Fatal(err)
	}
	if err := rec.ReconcileBinding(ctx, "b", triggerHeal, &WebhookEvent{Branch: branch, CommitSHA: r.signed}); err != nil {
		t.Fatal(err)
	}
	notifier.Wait(t.Context())

	var events []string
	for _, body := range rc.received() {
		var note Notification
		if err := json.Unmarshal([]byte(body), &note); err != nil {
			t.Fatal(err)
		}
		events = append(events, note.Event)
	}
	// The deliveries run side by side: their order is not kept.
	slices.Sort(events)
	if got := strings.Join(events, ","); got != "applied,degraded,failed,failed,healed" {
		t.Fatalf("events %s", got)
	}

	var text strings.Builder
	metrics.Write(&text)
	for _, want := range []string{
		`norca_deployer_gitops_runs_total{binding="b",result="applied"} 2`,
		`norca_deployer_gitops_runs_total{binding="b",result="failed"} 2`,
		`norca_deployer_gitops_run_duration_seconds_count{binding="b"} 4`,
		`norca_deployer_gitops_consecutive_failures{binding="b"} 0`,
		`norca_deployer_gitops_degraded{binding="b"} 0`,
		`norca_deployer_gitops_last_applied_timestamp_seconds{binding="b"} `,
	} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("metrics lack %s:\n%s", want, text.String())
		}
	}
}
