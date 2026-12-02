// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// call sends a request with the API token and decodes the JSON answer into
// out; it returns the status code.
func (f *daemonFixture) call(t *testing.T, method, path, token string, out any) int {
	t.Helper()
	req, _ := http.NewRequest(method, f.url+path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode < 300 {
		if err := json.Unmarshal(body, out); err != nil {
			t.Fatalf("%s %s: %v: %s", method, path, err, body)
		}
	}
	return resp.StatusCode
}

func TestDaemon_TreeAPI(t *testing.T) {
	logger := NewRingLogger(50)
	f := newDaemonFixture(t, DaemonConfig{Logger: logger, APIToken: "api", TreeAPI: true})

	// The liveness needs no token; the rest does.
	if code := f.call(t, http.MethodGet, "/healthz", "", nil); code != http.StatusOK {
		t.Fatalf("healthz %d", code)
	}
	if code := f.call(t, http.MethodGet, "/v1/workbook/status", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("status without a token %d", code)
	}

	// A push through the tree's webhook route runs the binding.
	req, _ := http.NewRequest(http.MethodPost, f.url+"/v1/workbook/webhook", strings.NewReader(push(sha)))
	req.Header.Set("X-Forgejo-Event", "push")
	req.Header.Set("X-Forgejo-Signature", hmacHex([]byte(push(sha)), "secret"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("webhook %d", resp.StatusCode)
	}
	// The run logs its outcome before it ends: wait for the idle state too.
	waitFor(t, func() bool {
		var runs []LogEntry
		var st TreeWatchStatus
		f.call(t, http.MethodGet, "/v1/workbook/runs", "api", &runs)
		f.call(t, http.MethodGet, "/v1/workbook/status", "api", &st)
		return len(runs) == 1 && runs[0].Phase == "SUCCESS" && st.State == WatchIdle
	})

	var st TreeWatchStatus
	if code := f.call(t, http.MethodGet, "/v1/workbook/status", "api", &st); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if st.Binding != "b" || st.State != WatchIdle || st.Mode != "plan-only" || st.Status == nil || st.Status.LastGoodCommit != sha {
		t.Fatalf("status %+v", st)
	}

	var logs []LogEntry
	if f.call(t, http.MethodGet, "/v1/workbook/logs?tail=2", "api", &logs); len(logs) != 2 || logs[1].Phase != "SUCCESS" {
		t.Fatalf("logs %+v", logs)
	}

	var drift TreeDrift
	if code := f.call(t, http.MethodGet, "/v1/workbook/drift", "api", &drift); code != http.StatusOK || drift.Binding != "b" || drift.Drifted == nil {
		t.Fatalf("drift %d %+v", code, drift)
	}

	// Pause: the state says it, and a sync does not run.
	var paused BindingStatus
	if code := f.call(t, http.MethodPost, "/v1/workbook/pause?reason=upgrade", "api", &paused); code != http.StatusOK || !paused.Paused || paused.PauseReason != "upgrade" {
		t.Fatalf("pause %d %+v", code, paused)
	}
	if f.call(t, http.MethodGet, "/v1/workbook/status", "api", &st); st.State != WatchPaused {
		t.Fatalf("state %s", st.State)
	}
	if code := f.call(t, http.MethodPost, "/v1/workbook/sync", "api", nil); code != http.StatusAccepted {
		t.Fatalf("sync %d", code)
	}
	waitFor(t, func() bool {
		all := logger.All()
		return all[len(all)-1].Phase == "SKIPPED"
	})

	// Resume and sync: it runs again.
	var resumed BindingStatus
	if code := f.call(t, http.MethodPost, "/v1/workbook/resume", "api", &resumed); code != http.StatusOK || resumed.Paused {
		t.Fatalf("resume %d %+v", code, resumed)
	}
	f.call(t, http.MethodPost, "/v1/workbook/sync", "api", nil)
	waitFor(t, func() bool {
		var runs []LogEntry
		f.call(t, http.MethodGet, "/v1/workbook/runs", "api", &runs)
		return len(runs) == 3 && runs[2].Phase == "SUCCESS"
	})

	if code := f.call(t, http.MethodGet, "/v1/workbook/sync", "api", nil); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET sync %d", code)
	}
}

// Without TreeAPI the daemon has no tree routes, but the liveness.
func TestDaemon_NoTreeAPI(t *testing.T) {
	f := newDaemonFixture(t, DaemonConfig{APIToken: "api"})
	if code := f.call(t, http.MethodGet, "/v1/workbook/status", "api", nil); code != http.StatusNotFound {
		t.Fatalf("workbook status %d", code)
	}
	if code := f.call(t, http.MethodGet, "/healthz", "", nil); code != http.StatusOK {
		t.Fatalf("healthz %d", code)
	}
}

// A reload replaces the binding, its policy and the notifications; a
// changed name is refused, a changed poll interval needs a restart.
func TestDaemon_Reload(t *testing.T) {
	f := newDaemonFixture(t, DaemonConfig{APIToken: "api", TreeAPI: true})
	d := f.daemon
	b := d.Bindings()[0]

	renamed := b
	renamed.Name = "other"
	if _, err := d.Reload(Reload{Bindings: []config.GitOpsBinding{renamed}}); err == nil || !strings.Contains(err.Error(), "names of the bindings changed") {
		t.Fatalf("a renamed binding: %v", err)
	}

	changed := *b.WithMode(config.GitOpsModeApply)
	changed.Policy.PollInterval = "30s"
	restart, err := d.Reload(Reload{
		Bindings:      []config.GitOpsBinding{changed},
		Notifications: []config.GitOpsNotification{{Name: "n", URL: "https://chat.example/hook"}},
		Client:        &fakeNorca{},
	})
	if err != nil || len(restart) != 1 || !strings.Contains(restart[0], "poll_interval") {
		t.Fatalf("reload: %v, restart %v", err, restart)
	}
	var st TreeWatchStatus
	if f.call(t, http.MethodGet, "/v1/workbook/status", "api", &st); st.Mode != config.GitOpsModeApply {
		t.Fatalf("mode after the reload %q", st.Mode)
	}
	if got, _ := d.reconciler.binding(b.Name); got.Mode() != config.GitOpsModeApply {
		t.Fatalf("the reconciler's binding %+v", got.Policy)
	}
	d.notifier.mu.RLock()
	defer d.notifier.mu.RUnlock()
	if len(d.notifier.targets) != 1 {
		t.Fatalf("targets %v", d.notifier.targets)
	}
}
