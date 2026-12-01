// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// secretValue is a secret value: quoted, to its quote; else everything to a
// space, a quote or one of ",;&" (which end a value in a list or a query).
const secretValue = `(?:"[^"]*"|'[^']*'|[^\s,;&"']+)` //nolint:gosec // G101: a pattern that finds secrets, not a credential

var (
	// tokenRegex is a credential written as name: value or name=value. A
	// space alone does not make one: "ACL token not found" is a message.
	tokenRegex = regexp.MustCompile(`(?i)(token|password|secret|key)\s*[:=]\s*` + secretValue)
	// jsonKeyRegex is a credential as a key of a JSON object.
	jsonKeyRegex = regexp.MustCompile(`(?i)(token|password|secret|key)"\s*:\s*"[^"]*"`)
	// headerRegex is a secret header of the providers, also written as
	// "name value".
	headerRegex = regexp.MustCompile(`(?i)\b(X-Gitlab-Token|Private-Token|X-Hub-Signature-256|X-Hub-Signature|` +
		`X-Gitea-Signature|X-Forgejo-Signature|X-Gogs-Signature)(?:\s*:\s*|\s+)` + secretValue)
	// bearerRegex is the value of a bearer token, which follows a space.
	bearerRegex   = regexp.MustCompile(`(?i)\b(bearer)\s+` + secretValue)
	authHeadRegex = regexp.MustCompile(`(?i)Authorization:\s*(Basic|Bearer|token)\s+` + secretValue)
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

	// Redact sensitive patterns in details and messages
	entry.Details = redact(entry.Details)
	entry.Message = redact(entry.Message)
	if entry.Error != "" {
		entry.Error = redact(entry.Error)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	// The number is taken under the lock: the ring holds the entries in
	// the order of their numbers, which a reader of Since relies on.
	entry.seq = r.seq.Add(1)
	if entry.ID == "" {
		entry.ID = fmt.Sprintf("log-%d", entry.seq)
	}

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

	return r.tailLocked(n, bindingFilter)
}

// tailLocked is Tail with the lock held.
func (r *RingLogger) tailLocked(n int, bindingFilter string) []LogEntry {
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

// TailAndLast returns Tail and the number of the newest entry (of any
// binding; 0 without one), read together: an entry logged between two
// reads would be in the tail but newer than the number, and a reader that
// goes on after the number would get it twice.
func (r *RingLogger) TailAndLast(n int, bindingFilter string) (entries []LogEntry, last uint64) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return r.tailLocked(n, bindingFilter), r.seq.Load()
}

// Since returns the entries logged after the one numbered after (the n of
// its ID log-n), optionally of one binding, all that the ring still has. It
// also returns the number of the newest entry, and how many entries after
// after, of any binding, were dropped from the ring before this read. An
// after newer than the newest entry is of a daemon that restarted, whose
// numbers start again at 1: then all the entries come, and restarted is
// true.
func (r *RingLogger) Since(after uint64, bindingFilter string) (entries []LogEntry, last, missed uint64, restarted bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if after > r.seq.Load() {
		after, restarted = 0, true
	}
	start := (r.cursor - r.count + r.capacity) % r.capacity
	for i := range r.count {
		e := r.entries[(start+i)%r.capacity]
		if i == 0 && e.seq > after+1 {
			missed = e.seq - after - 1
		}
		last = e.seq
		if e.seq > after && (bindingFilter == "" || e.BindingName == bindingFilter) {
			entries = append(entries, e)
		}
	}
	return entries, last, missed, restarted
}

// LogSeq is the number of a log ID (log-n); false for another ID.
func LogSeq(id string) (uint64, bool) {
	n, ok := strings.CutPrefix(id, "log-")
	if !ok {
		return 0, false
	}
	seq, err := strconv.ParseUint(n, 10, 64)
	return seq, err == nil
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
	s = headerRegex.ReplaceAllString(s, "${1}: [REDACTED]")
	s = jsonKeyRegex.ReplaceAllString(s, `${1}":"[REDACTED]"`)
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
