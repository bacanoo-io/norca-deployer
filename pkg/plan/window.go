// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ChangeWindow is when a GitOps binding may apply (policy.window): one or
// more spans separated by ";", each "DAYS HH:MM-HH:MM [ZONE]".
//
//	Mon-Fri 07:00-19:00
//	Mon-Fri 07:00-19:00 Europe/Budapest; Sat 10:00-12:00 Europe/Budapest
//	* 22:00-06:00 UTC
//
// DAYS is "*" or a list of days and ranges of days (Mon, Tue, ..., Sun;
// Fri-Mon wraps). A span whose end is not after its start runs over
// midnight and belongs to the day it starts on; 24:00 is the end of a day.
// Without a ZONE the time is the local time of the machine: of the daemon, or of the
// one that apply and gitops run run on (WindowText).
type ChangeWindow struct {
	spans []windowSpan
}

type windowSpan struct {
	days       [7]bool // by time.Weekday
	start, end int     // minutes of the day; end may be 1440
	loc        *time.Location
	local      bool // the span names no zone
}

var weekdays = map[string]time.Weekday{
	"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday,
	"thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday,
}

// ParseChangeWindow reads a change window; "" is none (nil).
func ParseChangeWindow(s string) (*ChangeWindow, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	w := &ChangeWindow{}
	for part := range strings.SplitSeq(s, ";") {
		span, err := parseSpan(strings.Fields(part))
		if err != nil {
			return nil, fmt.Errorf("%q: %w", strings.TrimSpace(part), err)
		}
		w.spans = append(w.spans, span)
	}
	return w, nil
}

func parseSpan(fields []string) (windowSpan, error) {
	var span windowSpan
	if len(fields) < 2 || len(fields) > 3 {
		return span, errors.New(`a span is "DAYS HH:MM-HH:MM [ZONE]", e.g. "Mon-Fri 07:00-19:00"`)
	}
	if err := span.parseDays(fields[0]); err != nil {
		return span, err
	}
	from, to, ok := strings.Cut(fields[1], "-")
	if !ok {
		return span, fmt.Errorf("%q is no time range HH:MM-HH:MM", fields[1])
	}
	var err error
	if span.start, err = minuteOf(from, false); err != nil {
		return span, err
	}
	if span.end, err = minuteOf(to, true); err != nil {
		return span, err
	}
	if span.start == span.end {
		return span, fmt.Errorf("%q is empty", fields[1])
	}
	span.loc, span.local = time.Local, true
	if len(fields) == 3 {
		span.local = false
		if span.loc, err = time.LoadLocation(fields[2]); err != nil {
			return span, fmt.Errorf("the zone %q: %w", fields[2], err)
		}
	}
	return span, nil
}

func (s *windowSpan) parseDays(spec string) error {
	if spec == "*" {
		for i := range s.days {
			s.days[i] = true
		}
		return nil
	}
	for item := range strings.SplitSeq(spec, ",") {
		from, to, isRange := strings.Cut(item, "-")
		first, ok := weekdays[strings.ToLower(from)]
		if !ok {
			return fmt.Errorf("%q is no day (Mon, Tue, Wed, Thu, Fri, Sat, Sun or *)", from)
		}
		last := first
		if isRange {
			if last, ok = weekdays[strings.ToLower(to)]; !ok {
				return fmt.Errorf("%q is no day (Mon, Tue, Wed, Thu, Fri, Sat, Sun or *)", to)
			}
		}
		for d := first; ; d = (d + 1) % 7 {
			s.days[d] = true
			if d == last {
				break
			}
		}
	}
	return nil
}

// minuteOf reads HH:MM; 24:00 only as the end of a span.
func minuteOf(s string, end bool) (int, error) {
	hh, mm, ok := strings.Cut(s, ":")
	h, herr := strconv.Atoi(hh)
	m, merr := strconv.Atoi(mm)
	switch {
	case !ok || herr != nil || merr != nil || len(hh) != 2 || len(mm) != 2 || m < 0 || m > 59 || h < 0:
		return 0, fmt.Errorf("%q is no time HH:MM", s)
	case h == 24 && m == 0 && end:
		return 24 * 60, nil
	case h > 23:
		return 0, fmt.Errorf("%q is no time HH:MM", s)
	}
	return h*60 + m, nil
}

// Open reports whether t is inside the window.
func (w *ChangeWindow) Open(t time.Time) bool {
	if w == nil {
		return true
	}
	for _, s := range w.spans {
		if s.open(t) {
			return true
		}
	}
	return false
}

func (s windowSpan) open(t time.Time) bool {
	t = t.In(s.loc)
	m := t.Hour()*60 + t.Minute()
	d := t.Weekday()
	if s.start < s.end {
		return s.days[d] && m >= s.start && m < s.end
	}
	prev := (d + 6) % 7
	return (s.days[d] && m >= s.start) || (s.days[prev] && m < s.end)
}

// Next is the first moment at or after t when the window is open: t itself
// when it is open. A window always opens within eight days.
func (w *ChangeWindow) Next(t time.Time) time.Time {
	if w.Open(t) {
		return t
	}
	var best time.Time
	for _, s := range w.spans {
		lt := t.In(s.loc)
		for i := range 9 {
			at := time.Date(lt.Year(), lt.Month(), lt.Day()+i, s.start/60, s.start%60, 0, 0, s.loc)
			if !s.days[at.Weekday()] {
				continue
			}
			if at.After(t) {
				if best.IsZero() || at.Before(best) {
					best = at
				}
				break
			}
		}
	}
	return best
}

// WindowText is the change window of the binding for a message. A span without a zone
// is in the local time of the machine that asks, so the text says which zone that is
// now: the daemon and a person at another machine may see the window differently.
func (b *GitOpsBinding) WindowText(now time.Time) string {
	w := b.ChangeWindow()
	if w == nil {
		return ""
	}
	for _, s := range w.spans {
		if s.local {
			return b.Policy.Window + " (in the local time of this machine, " + now.In(s.loc).Format("MST -07:00") + ")"
		}
	}
	return b.Policy.Window
}

// ChangeWindow is the window of the binding's policy; nil when it has none
// or it is invalid (the plan's validation refuses that).
func (b *GitOpsBinding) ChangeWindow() *ChangeWindow {
	if b.Policy == nil {
		return nil
	}
	w, _ := ParseChangeWindow(b.Policy.Window)
	return w
}
