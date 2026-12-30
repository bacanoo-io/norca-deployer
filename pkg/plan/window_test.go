// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"strings"
	"testing"
	"time"
)

func TestParseChangeWindow_Refused(t *testing.T) {
	t.Parallel()

	for spec, want := range map[string]string{
		"Mon-Fri":                       "a span is",
		"Mon-Fri 07:00-19:00 UTC extra": "a span is",
		"Mo-Fri 07:00-19:00":            `"Mo" is no day`,
		"Mon-Fry 07:00-19:00":           `"Fry" is no day`,
		"Mon 7:00-19:00":                `"7:00" is no time`,
		"Mon 07:00-24:30":               `"24:30" is no time`,
		"Mon 24:00-07:00":               `"24:00" is no time`,
		"Mon 07:60-08:00":               `"07:60" is no time`,
		"Mon 07:00":                     "no time range",
		"Mon 07:00-07:00":               "is empty",
		"Mon 07:00-08:00 Mars/Olympus":  `the zone "Mars/Olympus"`,
		"Mon 07:00-08:00; Tue":          "a span is",
	} {
		if _, err := ParseChangeWindow(spec); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want an error with %q", spec, err, want)
		}
	}
	if w, err := ParseChangeWindow("  "); w != nil || err != nil {
		t.Errorf("an empty window: %v, %v", w, err)
	}
}

// 2026-11-30 is a Monday.
func at(day int, hh, mm int) time.Time {
	return time.Date(2026, 11, 30+day, hh, mm, 0, 0, time.UTC)
}

func TestChangeWindow_OpenAndNext(t *testing.T) {
	t.Parallel()

	tests := []struct {
		spec string
		t    time.Time
		open bool
		next time.Time
	}{
		{"Mon-Fri 07:00-19:00 UTC", at(0, 7, 0), true, at(0, 7, 0)},
		{"Mon-Fri 07:00-19:00 UTC", at(0, 18, 59), true, at(0, 18, 59)},
		{"Mon-Fri 07:00-19:00 UTC", at(0, 19, 0), false, at(1, 7, 0)},
		{"Mon-Fri 07:00-19:00 UTC", at(0, 6, 59), false, at(0, 7, 0)},
		{"Mon-Fri 07:00-19:00 UTC", at(4, 20, 0), false, at(7, 7, 0)}, // Friday evening: next Monday
		{"Mon-Fri 07:00-19:00 UTC", at(5, 12, 0), false, at(7, 7, 0)}, // Saturday
		// Over midnight: Friday 22:00 to Saturday 02:00.
		{"Fri 22:00-02:00 UTC", at(4, 23, 0), true, at(4, 23, 0)},
		{"Fri 22:00-02:00 UTC", at(5, 1, 59), true, at(5, 1, 59)},
		{"Fri 22:00-02:00 UTC", at(5, 2, 0), false, at(11, 22, 0)},
		{"Fri 22:00-02:00 UTC", at(3, 23, 0), false, at(4, 22, 0)}, // Thursday night is not Friday's
		// Days wrap; a whole day; several spans.
		{"Sat-Mon 00:00-24:00 UTC", at(6, 23, 59), true, at(6, 23, 59)},
		{"Sat-Mon 00:00-24:00 UTC", at(1, 0, 0), false, at(5, 0, 0)},
		{"Mon 07:00-08:00 UTC; Wed,Thu 12:00-13:00 UTC", at(0, 9, 0), false, at(2, 12, 0)},
		{"Mon 07:00-08:00 UTC; Wed,Thu 12:00-13:00 UTC", at(3, 12, 30), true, at(3, 12, 30)},
		{"* 22:00-06:00 UTC", at(2, 5, 0), true, at(2, 5, 0)},
		{"* 22:00-06:00 UTC", at(2, 12, 0), false, at(2, 22, 0)},
		// A zone: 07:00 in Budapest (UTC+1 in winter) is 06:00 UTC.
		{"Mon 07:00-08:00 Europe/Budapest", at(0, 6, 30), true, at(0, 6, 30)},
		{"Mon 07:00-08:00 Europe/Budapest", at(0, 5, 0), false, at(0, 6, 0)},
	}
	for _, tt := range tests {
		w, err := ParseChangeWindow(tt.spec)
		if err != nil {
			t.Fatalf("%q: %v", tt.spec, err)
		}
		if got := w.Open(tt.t); got != tt.open {
			t.Errorf("%q at %s: open %v, want %v", tt.spec, tt.t.Format(time.RFC3339), got, tt.open)
		}
		if got := w.Next(tt.t); !got.Equal(tt.next) {
			t.Errorf("%q at %s: next %s, want %s", tt.spec, tt.t.Format(time.RFC3339), got.UTC().Format(time.RFC3339), tt.next.Format(time.RFC3339))
		}
	}

	var none *ChangeWindow
	if !none.Open(at(0, 3, 0)) || !none.Next(at(0, 3, 0)).Equal(at(0, 3, 0)) {
		t.Error("no window is not always open")
	}
}

func TestChangeWindow_OfABinding(t *testing.T) {
	t.Parallel()

	b := &GitOpsBinding{Name: "a", Forgejo: &RepoConfig{URL: "https://f/o/r.git"}, Policy: &GitOpsPolicy{Mode: GitOpsModePlanOnly, PollInterval: GitOpsPollOff, Window: "Mon 25:00-26:00"}}
	if err := ValidateGitOpsBinding(b); err == nil || !strings.Contains(err.Error(), "policy window") {
		t.Fatalf("a bad window: %v", err)
	}
	b.Policy.Window = "Mon-Fri 07:00-19:00 UTC"
	if err := ValidateGitOpsBinding(b); err != nil {
		t.Fatal(err)
	}
	if w := b.ChangeWindow(); w == nil || w.Open(at(5, 12, 0)) {
		t.Fatalf("window %v", w)
	}
	if c := b.WithMode(GitOpsModeApply); c.PlanOnly() || !b.PlanOnly() || c.Policy.Window != b.Policy.Window {
		t.Fatalf("WithMode: %+v, %+v", c.Policy, b.Policy)
	}
}

// A window without a zone is in the local time of the machine, so a message about it
// says which zone that is.
func TestGitOpsBinding_WindowText(t *testing.T) {
	was := time.Local
	time.Local = time.FixedZone("CET", 3600)
	t.Cleanup(func() { time.Local = was })
	const local = " (in the local time of this machine, CET +01:00)"
	for window, want := range map[string]string{
		"":                        "",
		"Mon-Fri 07:00-19:00 UTC": "Mon-Fri 07:00-19:00 UTC",
		"Mon-Fri 07:00-19:00":     "Mon-Fri 07:00-19:00" + local,
		"Mon-Fri 07:00-19:00 UTC; Sat 10:00-12:00": "Mon-Fri 07:00-19:00 UTC; Sat 10:00-12:00" + local,
	} {
		b := &GitOpsBinding{Policy: &GitOpsPolicy{Window: window}}
		if got := b.WindowText(time.Date(2026, 12, 5, 6, 30, 0, 0, time.UTC)); got != want {
			t.Errorf("%q: %q, want %q", window, got, want)
		}
	}
	if got := (&GitOpsBinding{}).WindowText(time.Now()); got != "" {
		t.Errorf("no policy: %q", got)
	}
}
