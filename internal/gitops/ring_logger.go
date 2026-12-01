// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// secretChars are the characters of a secret value: those of tokens,
// base64 (+, /, =) and URL-safe base64.
const secretChars = `[a-zA-Z0-9_\-\.!~+/=]+`

var (
	// tokenRegex is a credential written as name: value or name=value. A
	// space alone does not make one: "ACL token not found" is a message.
	tokenRegex = regexp.MustCompile(`(?i)(token|password|secret|key)\s*[:=]\s*` + secretChars)
	// bearerRegex is the value of a bearer token, which follows a space.
	bearerRegex   = regexp.MustCompile(`(?i)\b(bearer)\s+` + secretChars)
	authHeadRegex = regexp.MustCompile(`(?i)Authorization:\s*(Basic|Bearer|token)\s+` + secretChars)
	// urlUserRegex runs to the "@": a password may hold a "/".
	urlUserRegex = regexp.MustCompile(`://[^@\s]+@`)
)

// RingLogger is an in-memory, fixed-capacity circular buffer for execution and audit logs.
type RingLogger struct {
	mu       sync.RWMutex
	capacity int
	entries  []LogEntry
	cursor   int
	count    int
	seq      atomic.Uint64
}

// NewRingLogger creates a new RingLogger with the specified maximum capacity.
func NewRingLogger(capacity int) *RingLogger {
	if capacity <= 0 {
		capacity = 200
	}
	return &RingLogger{
		capacity: capacity,
		entries:  make([]LogEntry, capacity),
	}
}

// Log records a new log entry, redacting any sensitive token or password strings.
func (r *RingLogger) Log(entry LogEntry) {
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now().UTC()
	}
	if entry.ID == "" {
		id := r.seq.Add(1)
		entry.ID = fmt.Sprintf("log-%d", id)
	}

	// Redact sensitive patterns in details and messages
	entry.Details = redact(entry.Details)
	entry.Message = redact(entry.Message)
	if entry.Error != "" {
		entry.Error = redact(entry.Error)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.entries[r.cursor] = entry
	r.cursor = (r.cursor + 1) % r.capacity
	if r.count < r.capacity {
		r.count++
	}
}

// Tail returns the latest n entries, optionally filtered by binding name.
func (r *RingLogger) Tail(n int, bindingFilter string) []LogEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if n <= 0 || n > r.count {
		n = r.count
	}

	var all []LogEntry
	// Reconstruct chronological order
	start := (r.cursor - r.count + r.capacity) % r.capacity
	for i := range r.count {
		idx := (start + i) % r.capacity
		e := r.entries[idx]
		if bindingFilter == "" || e.BindingName == bindingFilter {
			all = append(all, e)
		}
	}

	if len(all) > n {
		return all[len(all)-n:]
	}
	return all
}

// All returns all recorded entries in chronological order.
func (r *RingLogger) All() []LogEntry {
	return r.Tail(r.capacity, "")
}

func redact(s string) string {
	if s == "" {
		return ""
	}
	s = authHeadRegex.ReplaceAllString(s, "Authorization: ${1} [REDACTED]")
	s = bearerRegex.ReplaceAllStringFunc(s, func(m string) string {
		if strings.HasSuffix(m, "[REDACTED]") {
			return m
		}
		name, _, _ := strings.Cut(m, " ")
		return name + " [REDACTED]"
	})
	s = tokenRegex.ReplaceAllString(s, "${1}: [REDACTED]")
	s = urlUserRegex.ReplaceAllString(s, "://[REDACTED]@")
	return s
}

// safeError is the text of an error for what is kept or sent beyond this
// process (the binding status, notifications): credentials taken out as in
// the log, and clipped.
func safeError(err error) string {
	return clip(redact(err.Error()), maxMessageBytes)
}
