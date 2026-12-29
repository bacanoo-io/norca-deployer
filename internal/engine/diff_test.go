// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func diffText(lines []DiffLine) []string {
	res := make([]string, 0, len(lines))
	for _, l := range lines {
		res = append(res, l.Op+l.Text)
	}
	return res
}

func TestLineDiff(t *testing.T) {
	numbered := func(from, to int) string {
		var b strings.Builder
		for i := from; i < to; i++ {
			fmt.Fprintf(&b, "line %d\n", i)
		}
		return b.String()
	}
	for _, tt := range []struct {
		name, before, after string
		context, limit      int
		want                []string
		more                bool
	}{
		{"the same", "a\nb\n", "a\nb\n", 1, 0, nil, false},
		{"add", "a\nc\n", "a\nb\nc\n", 0, 0, []string{"+b"}, false},
		{"delete", "a\nb\nc\n", "a\nc\n", 0, 0, []string{"-b"}, false},
		{"change", "a\nb\nc\n", "a\nx\nc\n", 0, 0, []string{"-b", "+x"}, false},
		{"context", "a\nb\nc\nd\ne\nf\ng\n", "a\nb\nx\nd\ne\nf\nz\n", 1, 0, []string{" b", "-c", "+x", " d", " f", "-g", "+z"}, false},
		{"far apart", "a\nb\nc\nd\ne\n", "x\nb\nc\nd\ny\n", 0, 0, []string{"-a", "+x", "-e", "+y"}, false},
		{"moved", "a\nb\nc\n", "c\na\nb\n", 0, 0, []string{"+c", "-c"}, false},
		{"from nothing", "", "a\n", 1, 0, []string{"+a"}, false},
		{"to nothing", "a\n", "", 1, 0, []string{"-a"}, false},
		{"an empty line", "a\n\n", "a\n", 0, 0, []string{"-"}, false},
		{"no line break at the end", "a\nb", "a\nb\n", 0, 0, []string{"-b" + noLineBreak, "+b"}, false},
		{"at the limit", numbered(0, 40), "", 0, 40, slices.Collect(strings.SplitSeq("-"+strings.TrimSpace(strings.ReplaceAll(numbered(0, 40), "\n", "\n-")), "\n"))[:40], false},
		{"above the limit", numbered(0, 41), "", 0, 40, slices.Collect(strings.SplitSeq("-"+strings.TrimSpace(strings.ReplaceAll(numbered(0, 40), "\n", "\n-")), "\n"))[:40], true},
		{"another line break", "a\r\n", "a\n", 0, 0, []string{`-a\r`, "+a"}, false},
		{"an escape of a terminal", "a\n", "\x1b[2Ja\u202e\u009b\t\n", 0, 0, []string{"-a", `+\x1b[2Ja\u202e\x9b` + "\t"}, false},
		{"a long line", strings.Repeat("é", 1000) + "\n", "a\n", 0, 0, []string{"-" + strings.Repeat("é", maxDiffText) + " <cut>", "+a"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, more := lineDiff(tt.before, tt.after, tt.context, tt.limit)
			if text := diffText(got); !slices.Equal(text, tt.want) || more != tt.more {
				t.Errorf("got %q, more %t, want %q, %t", text, more, tt.want, tt.more)
			}
		})
	}
}

// The lines that stay and those that go are the old text, the lines that stay and
// those that come the new one.
func TestLineDiff_Rebuilds(t *testing.T) {
	letters := []string{"a", "b", "c"}
	for n := range 3 * 3 * 3 * 3 * 3 * 3 * 3 * 3 {
		var a, b []string
		for i, rest := 0, n; i < 8; i, rest = i+1, rest/3 {
			if i%2 == 0 {
				a = append(a, letters[rest%3])
			} else {
				b = append(b, letters[rest%3])
			}
		}
		b = b[:n%4+1]
		got, _ := lineDiff(strings.Join(a, "\n")+"\n", strings.Join(b, "\n")+"\n", 100, 0)
		var before, after []string
		for _, l := range got {
			if l.Op != lineComes {
				before = append(before, l.Text)
			}
			if l.Op != lineGoes {
				after = append(after, l.Text)
			}
		}
		if len(got) > 0 && (!slices.Equal(before, a) || !slices.Equal(after, b)) || len(got) == 0 && !slices.Equal(a, b) {
			t.Fatalf("%v to %v: %q", a, b, diffText(got))
		}
	}
}

// Large files take neither long nor much room.
func TestLineDiff_Large(t *testing.T) {
	many := func(s string) string {
		var b strings.Builder
		for i := range 100_000 {
			fmt.Fprintf(&b, "%s %d\n", s, i)
		}
		return b.String()
	}
	long := strings.Repeat("x", 1<<20)
	for name, texts := range map[string][2]string{
		"all lines":      {many("old"), many("new")},
		"half":           {many("old"), many("old")[:1<<19]},
		"one line":       {long + "a", long + "b"},
		"first, last":    {"a\n" + many("same") + "b\n", "c\n" + many("same") + "d\n"},
		"no line at all": {strings.Repeat("\n", 1<<20), "a\n"},
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			got, _ := lineDiff(texts[0], texts[1], 0, maxDiffLines)
			size := 0
			for _, l := range got {
				size += len(l.Text)
			}
			// 2.5 s with -race on a free machine, and the CI is slower. Comparing each line with
			// each one takes minutes.
			if d := time.Since(start); d > 30*time.Second || len(got) == 0 || len(got) > maxDiffLines || size > maxDiffLines*2*maxDiffText {
				t.Errorf("%d lines with %d bytes in %s", len(got), size, d)
			}
		})
	}
}
