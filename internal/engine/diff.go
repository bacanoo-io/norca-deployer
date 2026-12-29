// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// DiffLine is a line of the difference between a file of a node and the one of
// the plan.
type DiffLine struct {
	// Op is "-" for a line that goes, "+" for one that comes, and " " for one
	// that stays.
	Op   string
	Text string
}

// The operations of a DiffLine.
const (
	lineGoes  = "-"
	lineComes = "+"
	lineStays = " "
)

const (
	// maxDiffLines is how many lines of a file are shown without FullDiff.
	maxDiffLines = 40
	// maxDiffText is how much of a line is shown, in characters.
	maxDiffText = 300
	// maxDiffCells bounds the table of diffLines. Files that differ in more lines
	// than that count as replaced between their first and their last difference.
	maxDiffCells = 4 << 20
	// noLineBreak marks a last line without a line break.
	noLineBreak = " <no line break at the end>"
)

// diffLines compares two texts by their lines: the changed ones with context lines
// around them.
func diffLines(before, after string, context int) []DiffLine {
	a, b := splitLines(before), splitLines(after)
	head := 0
	for head < len(a) && head < len(b) && a[head] == b[head] {
		head++
	}
	tail := 0
	for tail < len(a)-head && tail < len(b)-head && a[len(a)-1-tail] == b[len(b)-1-tail] {
		tail++
	}
	var all []DiffLine
	add := func(op string, lines ...string) {
		for _, l := range lines {
			all = append(all, DiffLine{op, l})
		}
	}
	add(lineStays, a[max(0, head-context):head]...)
	changedLines(a[head:len(a)-tail], b[head:len(b)-tail], add)
	add(lineStays, a[len(a)-tail:min(len(a), len(a)-tail+context)]...)

	var res []DiffLine
	for i, l := range all {
		if l.Op == lineStays && !changeWithin(all, i, context) {
			continue
		}
		res = append(res, l)
	}
	return res
}

// changeWithin says whether a line that changes is at most n lines from line i.
func changeWithin(all []DiffLine, i, n int) bool {
	for _, l := range all[max(0, i-n):min(len(all), i+n+1)] {
		if l.Op != lineStays {
			return true
		}
	}
	return false
}

// changedLines tells how a becomes b, with the longest common subsequence of
// both. Lines that go are before those that come in their place.
func changedLines(a, b []string, add func(op string, lines ...string)) {
	if len(a) == 0 || len(b) == 0 || len(a) > maxDiffCells/len(b) {
		add(lineGoes, a...)
		add(lineComes, b...)
		return
	}
	// common[i][j] is the length for a[i:] and b[j:].
	width := len(b) + 1
	common := make([]int32, (len(a)+1)*width)
	for i, lineA := range slices.Backward(a) {
		for j, lineB := range slices.Backward(b) {
			if lineA == lineB {
				common[i*width+j] = common[(i+1)*width+j+1] + 1
			} else {
				common[i*width+j] = max(common[(i+1)*width+j], common[i*width+j+1])
			}
		}
	}
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		from, to := i, j
		for i < len(a) && (j == len(b) || a[i] != b[j]) && common[(i+1)*width+j] == common[i*width+j] {
			i++
		}
		for j < len(b) && (i == len(a) || a[i] != b[j]) {
			j++
		}
		add(lineGoes, a[from:i]...)
		add(lineComes, b[to:j]...)
		for i < len(a) && j < len(b) && a[i] == b[j] {
			add(lineStays, a[i])
			i, j = i+1, j+1
		}
	}
}

// splitLines gives the lines of a text without their line breaks.
func splitLines(text string) []string {
	if text == "" {
		return nil
	}
	whole := strings.HasSuffix(text, "\n")
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if !whole {
		lines[len(lines)-1] += noLineBreak
	}
	return lines
}

// diffStart is where two lines are shown from, in characters: not far before their
// first difference, so that it is in what shownLine leaves of them.
func diffStart(a, b string) int {
	if utf8.RuneCountInString(a) <= maxDiffText && utf8.RuneCountInString(b) <= maxDiffText {
		return 0
	}
	same := 0
	for len(a) > 0 && len(b) > 0 {
		ra, size := utf8.DecodeRuneInString(a)
		rb, _ := utf8.DecodeRuneInString(b)
		if ra != rb || a[:size] != b[:min(size, len(b))] {
			break
		}
		a, b = a[size:], b[size:]
		same++
	}
	if same < maxDiffText*3/4 {
		return 0
	}
	return same - maxDiffText/4
}

// shownLine is a line for the terminal of a user: without control characters, from
// a character on, and not longer than anybody reads.
func shownLine(line string, from int) string {
	for range from {
		_, size := utf8.DecodeRuneInString(line)
		line = line[size:]
	}
	cut := false
	for i, n := 0, 0; i < len(line); n++ {
		if n == maxDiffText {
			line, cut = line[:i], true
			break
		}
		_, size := utf8.DecodeRuneInString(line[i:])
		i += size
	}
	line = printable(line, "\t")
	if from > 0 {
		line = "<cut> " + line
	}
	if cut {
		line += " <cut>"
	}
	return line
}

// printable writes the characters of a text as escapes that a terminal would act
// on, or that are not to be seen: a file of a node can have any. Those of keep
// stay.
func printable(text, keep string) string {
	safe := func(r rune) bool { return unicode.IsPrint(r) || strings.ContainsRune(keep, r) }
	if utf8.ValidString(text) && strings.IndexFunc(text, func(r rune) bool { return !safe(r) }) < 0 {
		return text
	}
	var b strings.Builder
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, `\x%02x`, text[i])
		case safe(r):
			b.WriteRune(r)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x100:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
		i += size
	}
	return b.String()
}

// isText says whether a file can be shown by its lines.
func isText(content []byte) bool {
	return utf8.Valid(content) && !strings.ContainsRune(string(content), 0)
}
