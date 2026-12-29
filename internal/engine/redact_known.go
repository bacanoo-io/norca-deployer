// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The known secrets go out of a text first, before a pattern looks at it. All places of
// all secrets are looked up in the text as it is, and only then they go, so that nothing
// is left of one that begins in another.

// mark is in the place of a secret until the text is done (shown). It is one character
// that no other text has a use for, so a pattern takes it whole.
const mark = "\ufdd0"

// shown writes the marks out.
func shown(s string) string { return strings.ReplaceAll(s, mark, notShown) }

// knownForm is a form of a known secret that a text can have.
type knownForm struct {
	text   string
	base64 bool
}

// finder finds all places of many secrets in one pass. A text without one costs the
// same with ten thousand of them.
type finder struct {
	// size is how many bytes at the beginning of a form find it in forms. first has
	// the first two of them, for the many places where no form begins.
	size  int
	first [1 << 16 / 64]uint64
	forms map[string][]knownForm
	count int
}

// newFinder takes forms of at least size bytes.
func newFinder(size int, forms []knownForm) *finder {
	forms = slices.Clone(forms)
	slices.SortFunc(forms, func(a, b knownForm) int {
		return cmp.Or(len(b.text)-len(a.text), strings.Compare(a.text, b.text), compareBool(b.base64, a.base64))
	})
	forms = slices.CompactFunc(forms, func(a, b knownForm) bool { return a.text == b.text })
	f := &finder{size: size, forms: make(map[string][]knownForm, len(forms)), count: len(forms)}
	for _, form := range forms {
		at := firstTwo(form.text)
		f.first[at/64] |= 1 << (at % 64)
		f.forms[form.text[:size]] = append(f.forms[form.text[:size]], form)
	}
	return f
}

func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

func firstTwo(s string) uint { return uint(s[0])<<8 | uint(s[1]) }

// each tells every place of a form in text, also one inside another.
func (f *finder) each(text string, found func(at span, base64 bool)) {
	if f.count == 0 {
		return
	}
	for i := 0; i+f.size <= len(text); i++ {
		at := firstTwo(text[i:])
		if f.first[at/64]&(1<<(at%64)) == 0 {
			continue
		}
		for _, form := range f.forms[text[i:i+f.size]] {
			if strings.HasPrefix(text[i:], form.text) {
				found(span{i, i + len(form.text)}, form.base64)
			}
		}
	}
}

// span is a part of a text, without its end.
type span struct{ start, end int }

// cutOut puts a mark in the place of each part. Those that lie over each other are one.
func cutOut(s string, parts []span) string {
	if len(parts) == 0 {
		return s
	}
	slices.SortFunc(parts, func(a, b span) int { return cmp.Or(a.start-b.start, b.end-a.end) })
	var b strings.Builder
	done := 0
	for _, p := range parts {
		if p.start >= done {
			b.WriteString(s[done:p.start] + mark)
		}
		done = max(done, p.end)
	}
	return b.String() + s[done:]
}

// known puts a mark in the place of each known secret: of the long ones in all their
// forms, and with words of the short ones that stand alone.
func (r *redactor) known(s string, words bool) string {
	s = strings.ReplaceAll(s, notShown, mark)
	// The second time is for an escaped secret right after one that ends as an escape
	// begins: the two have a wrong escape between them until the first one is gone.
	for range 2 {
		parts := r.places(s)
		if len(parts) == 0 {
			break
		}
		s = cutOut(s, parts)
	}
	if words {
		s = r.shortWords(s)
	}
	return s
}

// places are where the long secrets are, in all their forms.
func (r *redactor) places(s string) []span {
	var parts []span
	r.long.each(s, func(at span, _ bool) { parts = append(parts, at) })
	if r.long.count+r.joined.count > 0 && strings.Contains(s, "\n") {
		parts = append(parts, r.overLines(s)...)
	}
	if r.escaped.count > 0 && strings.Contains(s, "%") {
		parts = append(parts, r.withEscapes(s)...)
	}
	return parts
}

// shortWords puts a mark in the place of the short secrets that stand alone.
func (r *redactor) shortWords(s string) string {
	var parts []span
	r.words.each(s, func(at span, _ bool) {
		if standsAlone(s, at) {
			parts = append(parts, at)
		}
	})
	return cutOut(s, parts)
}

// lines are the lines of a difference as redactor.line gives them. Each side of it goes
// through as one text, for the secrets that go over the end of a line.
func (r *redactor) lines(diff []DiffLine) []string {
	res := make([]string, len(diff))
	for i, l := range diff {
		res[i] = strings.ReplaceAll(l.Text, notShown, mark)
	}
	parts := map[int][]span{} // by the line, few have one
	for _, side := range []string{lineGoes, lineComes} {
		var text strings.Builder
		var lines, starts []int // the lines of this side, and where they begin in text
		for i, l := range diff {
			if l.Op == side || l.Op == lineStays {
				lines, starts = append(lines, i), append(starts, text.Len())
				text.WriteString(res[i] + "\n")
			}
		}
		for _, p := range r.places(text.String()) {
			n := sort.Search(len(starts), func(i int) bool { return starts[i] > p.start }) - 1
			for ; n < len(starts) && starts[n] < p.end; n++ {
				line := res[lines[n]]
				at := span{max(p.start-starts[n], 0), min(p.end-starts[n], len(line))}
				if p.start < starts[n] {
					at.start = len(line) - len(strings.TrimLeft(line, " \t"))
				}
				if at.start < at.end {
					parts[lines[n]] = append(parts[lines[n]], at)
				}
			}
		}
	}
	for i, line := range res {
		if len(parts[i]) > 0 {
			line = r.known(cutOut(line, parts[i]), false)
		}
		res[i] = shown(hideForms(r.shortWords(line)))
	}
	return res
}

// overLines finds the secrets that go over the end of a line, whatever the indentation of
// the next one is. Base64 goes with all of it that is before and after the secret: these
// have bits of it too.
func (r *redactor) overLines(s string) []span {
	joined := joinLines(s)
	var parts []span
	done := 0
	take := func(at span, base64 bool) {
		// Base64 up to done is taken already. To go over it again only costs time.
		if at.end <= done || !joined.cutIn(at) {
			return
		}
		if base64 {
			for at.start > 0 && isBase64(joined.text[at.start-1]) {
				at.start--
			}
			for at.end < len(joined.text) && isBase64(joined.text[at.end]) {
				at.end++
			}
			done = at.end
		}
		parts = append(parts, span{joined.before(at.start, true), joined.before(at.end, false)})
	}
	r.long.each(joined.text, take)
	done = 0
	r.joined.each(joined.text, take)
	return parts
}

func isBase64(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("+/_=-", c) >= 0
}

// withEscapes finds the secrets in which any character is escaped as in an address, in
// capitals or not.
func (r *redactor) withEscapes(s string) []span {
	plain := unescape(s)
	var parts []span
	r.escaped.each(plusAsSpace(plain.text), func(at span, _ bool) {
		at = span{plain.before(at.start, true), plain.before(at.end, true)}
		if strings.Contains(s[at.start:at.end], "%") {
			parts = append(parts, at)
		}
	})
	return parts
}

// shorter is a text of which parts were taken out.
type shorter struct {
	text string
	cuts []gap
}

// gap says that gone bytes are missing in all before the byte at.
type gap struct{ at, gone int }

// before is where the place at was in the text before. The two differ at a cut: after is
// the place behind what is missing there.
func (s *shorter) before(at int, after bool) int {
	n := sort.Search(len(s.cuts), func(i int) bool { return s.cuts[i].at > at || !after && s.cuts[i].at == at })
	if n == 0 {
		return at
	}
	return at + s.cuts[n-1].gone
}

// cutIn says whether something is missing inside a part.
func (s *shorter) cutIn(p span) bool {
	n := sort.Search(len(s.cuts), func(i int) bool { return s.cuts[i].at > p.start })
	return n < len(s.cuts) && s.cuts[n].at < p.end
}

// joinLines takes out the ends of the lines, with the indentation of the next one.
func joinLines(s string) *shorter {
	res := &shorter{}
	var b strings.Builder
	for from, gone := 0, 0; ; {
		i := strings.IndexByte(s[from:], '\n')
		if i < 0 {
			b.WriteString(s[from:])
			res.text = b.String()
			return res
		}
		end, next := from+i, from+i+1
		if end > from && s[end-1] == '\r' {
			end--
		}
		for next < len(s) && (s[next] == ' ' || s[next] == '\t') {
			next++
		}
		b.WriteString(s[from:end])
		gone += next - end
		res.cuts = append(res.cuts, gap{b.Len(), gone})
		from = next
	}
}

// unescape puts the character in the place of each escape like %2F.
func unescape(s string) *shorter {
	res := &shorter{}
	var b strings.Builder
	for from, gone := 0, 0; ; {
		i := strings.IndexByte(s[from:], '%')
		if i < 0 {
			b.WriteString(s[from:])
			res.text = b.String()
			return res
		}
		b.WriteString(s[from : from+i])
		from += i
		c, ok := unescaped(s[from:])
		if !ok {
			b.WriteByte('%')
			from++
			continue
		}
		b.WriteByte(c)
		from += len("%41")
		gone += len("%41") - 1
		res.cuts = append(res.cuts, gap{b.Len(), gone})
	}
}

// unescaped is the byte of an escape at the beginning of s.
func unescaped(s string) (byte, bool) {
	if len(s) < 3 || s[0] != '%' {
		return 0, false
	}
	c, err := strconv.ParseUint(s[1:3], 16, 8)
	return byte(c), err == nil
}

// plusAsSpace makes the two the same: a space can be a plus in an address.
func plusAsSpace(s string) string { return strings.ReplaceAll(s, "+", " ") }

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' }

// standsAlone says whether a word goes on at neither side.
func standsAlone(text string, word span) bool {
	before, _ := utf8.DecodeLastRuneInString(text[:word.start])
	after, _ := utf8.DecodeRuneInString(text[word.end:])
	first, _ := utf8.DecodeRuneInString(text[word.start:])
	last, _ := utf8.DecodeLastRuneInString(text[:word.end])
	return (!isWordRune(before) || !isWordRune(first)) && (!isWordRune(after) || !isWordRune(last))
}
