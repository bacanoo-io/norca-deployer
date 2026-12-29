// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// The text format: counters by label, a cumulative histogram, gauges from
// the status, label values escaped.
func TestMetrics_Write(t *testing.T) {
	m := NewMetrics()
	m.ran("shop", OutcomeApplied, 3*time.Second)
	m.ran("shop", OutcomeApplied, 40*time.Second)
	m.ran("shop", "skipped", 0)
	m.polled("shop", "ok")
	m.Webhook("", "unauthorized")
	m.observe(`we"ird`, &BindingStatus{Phase: PhaseDegraded, ConsecutiveFailures: 3, Paused: true,
		LastApplied: time.Unix(1764331200, 0), Drifted: []DriftedRelease{{}, {}}})

	var b strings.Builder
	m.Write(&b)
	text := b.String()

	for _, want := range []string{
		"# TYPE norca_deployer_gitops_runs_total counter\n",
		`norca_deployer_gitops_runs_total{binding="shop",result="applied"} 2`,
		`norca_deployer_gitops_runs_total{binding="shop",result="skipped"} 1`,
		"# TYPE norca_deployer_gitops_run_duration_seconds histogram\n",
		`norca_deployer_gitops_run_duration_seconds_bucket{binding="shop",le="1"} 0`,
		`norca_deployer_gitops_run_duration_seconds_bucket{binding="shop",le="5"} 1`,
		`norca_deployer_gitops_run_duration_seconds_bucket{binding="shop",le="60"} 2`,
		`norca_deployer_gitops_run_duration_seconds_bucket{binding="shop",le="+Inf"} 2`,
		`norca_deployer_gitops_run_duration_seconds_sum{binding="shop"} 43`,
		`norca_deployer_gitops_run_duration_seconds_count{binding="shop"} 2`,
		`norca_deployer_gitops_last_applied_timestamp_seconds{binding="we\"ird"} 1.7643312e+09`,
		`norca_deployer_gitops_drifted_releases{binding="we\"ird"} 2`,
		`norca_deployer_gitops_consecutive_failures{binding="we\"ird"} 3`,
		`norca_deployer_gitops_degraded{binding="we\"ird"} 1`,
		`norca_deployer_gitops_paused{binding="we\"ird"} 1`,
		`norca_deployer_gitops_polls_total{binding="shop",result="ok"} 1`,
		`norca_deployer_gitops_webhook_deliveries_total{provider="unknown",result="unauthorized"} 1`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("lacks %s", want)
		}
	}
	if t.Failed() {
		t.Log(text)
	}

	var nilMetrics *Metrics
	nilMetrics.ran("x", "failed", time.Second) // records nothing, no panic
}

// GET /metrics of the daemon needs the API token, as the status does.
func TestDaemon_Metrics(t *testing.T) {
	d := NewDaemon(DaemonConfig{APIToken: "t0ken", Client: &fakeNorca{}})
	defer d.reconciler.Close()

	for _, tc := range []struct {
		token string
		want  int
	}{{"", http.StatusUnauthorized}, {"t0ken", http.StatusOK}} {
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		w := httptest.NewRecorder()
		d.server.Handler.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Fatalf("token %q: %d, want %d", tc.token, w.Code, tc.want)
		}
		if tc.want == http.StatusOK && !strings.Contains(w.Body.String(), "# TYPE norca_deployer_gitops_runs_total counter") {
			t.Fatalf("body %s", w.Body.String())
		}
	}
}

// blockedWriter is a client that reads nothing until end.
type blockedWriter struct {
	once         sync.Once
	reached, end chan struct{}
}

func (b *blockedWriter) Write(p []byte) (int, error) {
	b.once.Do(func() { close(b.reached) })
	<-b.end
	return len(p), nil
}

// A client that asks for the metrics and does not read them holds up nobody: the runs, the
// polls and the check of the nodes go on, and other clients get theirs.
func TestMetrics_SlowReader(t *testing.T) {
	m := NewMetrics()
	m.watchNodes()
	b := &blockedWriter{reached: make(chan struct{}), end: make(chan struct{})}
	var client sync.WaitGroup
	client.Go(func() { m.Write(b) })
	defer client.Wait()
	defer close(b.end)
	<-b.reached
	done := make(chan struct{})
	client.Go(func() {
		defer close(done)
		m.polled("shop", "ok")
		m.nodeCheckFailed()
		m.Write(io.Discard)
	})
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Error("the others wait for the client")
	}
}
