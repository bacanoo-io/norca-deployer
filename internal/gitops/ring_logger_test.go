// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"errors"
	"fmt"
	"strings"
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

// The errors of a verification and of a deploy key read as they were
// written, not as a redacted credential.
func TestRedact_ErrorsOfTheFetch(t *testing.T) {
	_, err := sshAuth(&AuthCredentials{SSHPrivateKey: "not a key"}, "ssh://git@h/o/r.git")
	if err == nil || strings.Contains(redact(err.Error()), "REDACTED") {
		t.Fatalf("got %v, redacted %q", err, redact(fmt.Sprint(err)))
	}
}
