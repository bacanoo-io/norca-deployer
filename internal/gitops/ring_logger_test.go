// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestRingLoggerCapacityAndFIFO(t *testing.T) {
	logger := NewRingLogger(3)

	logger.Log(LogEntry{BindingName: "b1", Details: "First"})
	logger.Log(LogEntry{BindingName: "b1", Details: "Second"})
	logger.Log(LogEntry{BindingName: "b2", Details: "Third"})
	logger.Log(LogEntry{BindingName: "b1", Details: "Fourth"}) // Should evict "First"

	entries := logger.All()
	if len(entries) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(entries))
	}

	if entries[0].Details != "Second" {
		t.Errorf("expected first entry to be 'Second', got %q", entries[0].Details)
	}
	if entries[2].Details != "Fourth" {
		t.Errorf("expected last entry to be 'Fourth', got %q", entries[2].Details)
	}

	// Filter by binding name
	filtered := logger.Tail(10, "b2")
	if len(filtered) != 1 || filtered[0].Details != "Third" {
		t.Errorf("expected 1 entry for b2 ('Third'), got %v", filtered)
	}
}

func TestRingLoggerRedaction(t *testing.T) {
	logger := NewRingLogger(10)
	logger.Log(LogEntry{
		Details: "Connecting with token: ghp_12345secret and password=supersecretpass",
	})

	entries := logger.All()
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}

	if strings.Contains(entries[0].Details, "ghp_12345secret") {
		t.Errorf("token was not redacted: %s", entries[0].Details)
	}
	if strings.Contains(entries[0].Details, "supersecretpass") {
		t.Errorf("password was not redacted: %s", entries[0].Details)
	}
}

// What the status and the notifications keep of an error has no
// credentials, also a password with a "/".
func TestSafeError(t *testing.T) {
	err := errors.New(`Get "https://bob:pa/ss@git.example/o/r.git/info/refs": token=abc123 refused`)
	got := safeError(err)
	if strings.Contains(got, "pa/ss") || strings.Contains(got, "abc123") || !strings.Contains(got, "git.example") {
		t.Fatalf("safeError: %s", got)
	}
}

// The redaction takes the whole of a secret and leaves ordinary messages
// as they are (review G6.4); safeError, which feeds the binding status and
// the notifications, does the same.
func TestRedact_WholeSecretsAndOrdinaryMessages(t *testing.T) {
	for in, want := range map[string]string{
		"ACL token not found":                   "ACL token not found",
		"the key of the stack is missing":       "the key of the stack is missing",
		"token=ab+cd/ef==":                      "token: [REDACTED]",
		"password: s3/cr+et= refused":           "password: [REDACTED] refused",
		"secret_key=abc.def":                    "secret_key: [REDACTED]",
		"Authorization: Bearer eyJh.b+c/d=":     "Authorization: Bearer [REDACTED]",
		"Authorization: token ghp_abc":          "Authorization: token [REDACTED]",
		"sent with bearer abc/def==":            "sent with bearer [REDACTED]",
		"Authorization: Basic dXNlcjpwYXNz":     "Authorization: Basic [REDACTED]",
		"https://bob:pa/ss@git.example/o/r.git": "https://[REDACTED]@git.example/o/r.git",
	} {
		if got := redact(in); got != want {
			t.Errorf("redact(%q) = %q, want %q", in, got, want)
		}
		if got := safeError(errors.New(in)); got != want {
			t.Errorf("safeError(%q) = %q, want %q", in, got, want)
		}
	}
}

// A quoted value is taken to its quote, an unquoted one to a space or one
// of ,;&, a JSON key and the secret headers of the providers too (review
// of fix/review-2026-12-01, B5).
func TestRedact_QuotedJSONAndHeaderSecrets(t *testing.T) {
	for in, want := range map[string]string{
		`password = "hunter2"`:                 "password: [REDACTED]",
		`password: "s3 cr3t", user=bob`:        "password: [REDACTED], user=bob",
		`token='a b' sent`:                     "token: [REDACTED] sent",
		`{"token":"abcdef123"}`:                `{"token":"[REDACTED]"}`,
		`{"password": "x y", "user": "bob"}`:   `{"password":"[REDACTED]", "user": "bob"}`,
		"password=p@ss#w0rd":                   "password: [REDACTED]",
		"secret=abc%2Fdef refused":             "secret: [REDACTED] refused",
		"GET /api?private_token=abc&page=2":    "GET /api?private_token: [REDACTED]&page=2",
		"X-Gitlab-Token abcdef":                "X-Gitlab-Token: [REDACTED]",
		"X-Gitlab-Token: abcdef":               "X-Gitlab-Token: [REDACTED]",
		"X-Hub-Signature-256: sha256=0123abcd": "X-Hub-Signature-256: [REDACTED]",
		"PRIVATE-TOKEN glpat-xyz":              "PRIVATE-TOKEN: [REDACTED]",
	} {
		if got := redact(in); got != want {
			t.Errorf("redact(%q) = %q, want %q", in, got, want)
		}
	}
}

// The errors of a verification and of a deploy key read as they were
// written, not as a redacted credential.
func TestRedact_ErrorsOfTheFetch(t *testing.T) {
	_, err := sshAuth(&AuthCredentials{SSHPrivateKey: "not a key"}, "ssh://git@h/o/r.git")
	if err == nil || strings.Contains(redact(err.Error()), "REDACTED") {
		t.Fatalf("got %v, redacted %q", err, redact(fmt.Sprint(err)))
	}
}

// The logs API gives the entries after one the reader has, all of them, and
// says how many were dropped from the ring before they could be read:
// gitops logs -f loses no entry without a word (review G6.8).
func TestDaemon_LogsAfterAnEntry(t *testing.T) {
	logger := NewRingLogger(5)
	d := NewDaemon(DaemonConfig{Client: &fakeNorca{}, Logger: logger, APIToken: "api"})
	defer d.reconciler.Close()
	srv := httptest.NewServer(d.server.Handler)
	defer srv.Close()
	get := func(query string) ([]LogEntry, http.Header) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/gitops/logs?"+query, nil)
		req.Header.Set("Authorization", "Bearer api")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var entries []LogEntry
		if err := json.NewDecoder(resp.Body).Decode(&entries); err != nil {
			t.Fatal(err)
		}
		return entries, resp.Header
	}
	ids := func(entries []LogEntry) string {
		var out []string
		for _, e := range entries {
			out = append(out, e.ID)
		}
		return strings.Join(out, " ")
	}

	for i := range 4 {
		logger.Log(LogEntry{BindingName: []string{"a", "b"}[i%2], Details: fmt.Sprint(i)})
	}
	entries, h := get("tail=1")
	if ids(entries) != "log-4" || h.Get("X-Gitops-Log-Last") != "log-4" {
		t.Fatalf("tail: %s, last %q", ids(entries), h.Get("X-Gitops-Log-Last"))
	}
	entries, h = get("after=log-1")
	if ids(entries) != "log-2 log-3 log-4" || h.Get("X-Gitops-Log-Missed") != "" {
		t.Fatalf("after: %s, missed %q", ids(entries), h.Get("X-Gitops-Log-Missed"))
	}
	if entries, _ = get("after=log-1&binding=a"); ids(entries) != "log-3" {
		t.Fatalf("after, one binding: %s", ids(entries))
	}

	// Six more: the ring of five has dropped log-2 to log-5.
	for i := range 6 {
		logger.Log(LogEntry{BindingName: "a", Details: fmt.Sprint(i)})
	}
	entries, h = get("after=log-1")
	if ids(entries) != "log-6 log-7 log-8 log-9 log-10" || h.Get("X-Gitops-Log-Missed") != "4" || h.Get("X-Gitops-Log-Last") != "log-10" {
		t.Fatalf("after a gap: %s, missed %q, last %q", ids(entries), h.Get("X-Gitops-Log-Missed"), h.Get("X-Gitops-Log-Last"))
	}
}

// A reader whose entry is newer than the newest of the daemon has a
// daemon that restarted (its numbers start again at log-1): it gets all
// the entries, flagged, not nothing until the numbers pass its entry
// (review of fix/review-2026-12-01, B10).
func TestDaemon_LogsAfterARestart(t *testing.T) {
	logger := NewRingLogger(10)
	d := NewDaemon(DaemonConfig{Client: &fakeNorca{}, Logger: logger, APIToken: "api"})
	defer d.reconciler.Close()
	for i := range 3 {
		logger.Log(LogEntry{BindingName: "a", Details: fmt.Sprint(i)})
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/gitops/logs?after=log-40", nil)
	req.Header.Set("Authorization", "Bearer api")
	d.server.Handler.ServeHTTP(rec, req)
	var entries []LogEntry
	if err := json.NewDecoder(rec.Body).Decode(&entries); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 || rec.Header().Get("X-Gitops-Log-Restarted") != "1" || rec.Header().Get("X-Gitops-Log-Last") != "log-3" {
		t.Fatalf("%d entries, restarted %q, last %q", len(entries), rec.Header().Get("X-Gitops-Log-Restarted"), rec.Header().Get("X-Gitops-Log-Last"))
	}
}

// The tail and the newest entry are read together: an entry logged
// between them would be printed twice by gitops logs -f, once in the tail
// and once after the older newest entry (review of fix/review-2026-12-01,
// B10).
func TestDaemon_LogsTailAndLastAgree(t *testing.T) {
	logger := NewRingLogger(1000)
	d := NewDaemon(DaemonConfig{Client: &fakeNorca{}, Logger: logger, APIToken: "api"})
	defer d.reconciler.Close()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				logger.Log(LogEntry{BindingName: "a"})
			}
		}
	})
	defer func() {
		close(stop)
		wg.Wait()
	}()
	for range 2000 {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/gitops/logs?tail=5", nil)
		req.Header.Set("Authorization", "Bearer api")
		d.server.Handler.ServeHTTP(rec, req)
		var entries []LogEntry
		if err := json.NewDecoder(rec.Body).Decode(&entries); err != nil {
			t.Fatal(err)
		}
		if n := len(entries); n > 0 && entries[n-1].ID != rec.Header().Get("X-Gitops-Log-Last") {
			t.Fatalf("the tail ends at %s, the newest entry is %q", entries[n-1].ID, rec.Header().Get("X-Gitops-Log-Last"))
		}
	}
}
