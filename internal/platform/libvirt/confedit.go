// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Marker is the comment above the lines the deployer appends to a
// configuration file.
const Marker = "# managed by norca-deployer"

// Key is a configuration key with the value the deployer wants. Value is
// written verbatim: strings are already quoted (`"/etc/pki/qemu"`), lists
// too (`["O=prod,OU=libvirt-eu,CN=*"]`).
type Key struct{ Name, Value string }

// ConflictError is a key whose active value is neither the shipped default
// nor the deployer's: the operator's choice is never overwritten. With
// Lines (the 1-based numbers of every active line of the key) the key is
// set more than once.
type ConflictError struct {
	File, Key, Value string
	// Wanted is the value the deployer would set.
	Wanted string
	Lines  []int
}

func (e *ConflictError) Error() string {
	if risk := e.qemuUserRisk(); risk != "" {
		return fmt.Sprintf("%s: %s is set to %s: %s; take the active lines of user and group out of the file, and the deployer sets both to %s",
			e.File, e.Key, e.Value, risk, e.Wanted)
	}
	if len(e.Lines) > 1 {
		nums := make([]string, len(e.Lines))
		for i, n := range e.Lines {
			nums[i] = strconv.Itoa(n)
		}
		return fmt.Sprintf("%s: %s is set on lines %s and one of them is %s, neither the shipped default nor the deployer's; keep one line or set them all yourself to %s",
			e.File, e.Key, strings.Join(nums, ", "), e.Value, e.Wanted)
	}
	return fmt.Sprintf("%s: %s is set to %s, neither the shipped default nor the deployer's; remove it or set it yourself to %s",
		e.File, e.Key, e.Value, e.Wanted)
}

// activeLineRe is an active `key = value` line (a commented line does not
// match).
var activeLineRe = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)$`)

// parseActive returns the key and the raw value (without a trailing
// comment, trimmed) of an active line.
func parseActive(line string) (key, value string, ok bool) {
	m := activeLineRe.FindStringSubmatch(line)
	if m == nil {
		return "", "", false
	}
	return m[1], stripComment(m[2]), true
}

// stripComment cuts a `#` comment that is outside quotes and trims.
func stripComment(v string) string {
	var quote rune
	for i, r := range v {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '"' || r == '\'':
			quote = r
		case r == '#':
			return strings.TrimSpace(v[:i])
		}
	}
	return strings.TrimSpace(v)
}

// unquote drops one pair of matching quotes.
func unquote(v string) string {
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		return v[1 : len(v)-1]
	}
	return v
}

// sameValue compares two values after unquoting.
func sameValue(a, b string) bool { return unquote(a) == unquote(b) }

// doc is a file as lines. A line keeps a trailing "\r" (CRLF files); nl says
// the file ends with a newline.
type doc struct {
	lines []string
	nl    bool
}

func parseDoc(content []byte) *doc {
	s := string(content)
	if s == "" {
		return &doc{}
	}
	d := &doc{nl: strings.HasSuffix(s, "\n")}
	d.lines = strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	return d
}

func (d *doc) bytes() []byte {
	if len(d.lines) == 0 {
		return nil
	}
	s := strings.Join(d.lines, "\n")
	if d.nl {
		s += "\n"
	}
	return []byte(s)
}

// cr is the line ending the file uses besides "\n".
func (d *doc) cr() string {
	if len(d.lines) > 0 && strings.HasSuffix(d.lines[0], "\r") {
		return "\r"
	}
	return ""
}

func bare(line string) string { return strings.TrimSuffix(line, "\r") }

// active returns the indexes of the active lines of a key.
func (d *doc) active(name string) []int {
	var idx []int
	for i, l := range d.lines {
		if k, _, ok := parseActive(l); ok && k == name {
			idx = append(idx, i)
		}
	}
	return idx
}

// find returns the index of the first line that is exactly text, or -1.
func (d *doc) find(text string) int {
	return slices.IndexFunc(d.lines, func(l string) bool { return bare(l) == text })
}

func (d *doc) markerAt() int {
	return slices.IndexFunc(d.lines, func(l string) bool { return bare(l) == Marker })
}

// appendManaged adds a line under the marker at the end of the file.
func (d *doc) appendManaged(text string) {
	cr := d.cr()
	if len(d.lines) == 0 {
		d.nl = true
	}
	if d.markerAt() < 0 {
		if len(d.lines) > 0 {
			d.lines = append(d.lines, cr)
		}
		d.lines = append(d.lines, Marker+cr)
	}
	d.lines = append(d.lines, text+cr)
}

// remove deletes a line, and the marker with the blank line added before it
// when nothing follows the marker any more.
func (d *doc) remove(i int) {
	d.lines = slices.Delete(d.lines, i, i+1)
	m := d.markerAt()
	if m < 0 {
		return
	}
	for _, l := range d.lines[m+1:] {
		if strings.TrimSpace(l) != "" {
			return
		}
	}
	cut := m
	if m > 0 && bare(d.lines[m-1]) == "" {
		cut = m - 1
	}
	d.lines = d.lines[:cut]
}

// EditKeys sets the wanted keys in the content of a configuration file,
// changing only the deployer's own keys (section 7.3 of the design). A key
// that is absent, commented out or active with the shipped default is set:
// the active line replaced, or a line appended under the marker. A key that
// holds the wanted value is left alone. Any other value is a *ConflictError
// and nothing is edited. A key with several active lines is accepted only
// when every one holds the wanted value or the shipped default; each of the
// latter is replaced. A line that reads as a prior record entry wrote
// (File, Key, Written) is the deployer's own from an earlier apply, whatever
// its value, and is replaced too; its entry keeps the original Previous and
// HadActive of the prior entry. rec names every change with the original
// line; merge it into the stored record with MergeRecords.
func EditKeys(content []byte, file string, want []Key, defaults []Default, prior []RecordedKey) (out []byte, rec []RecordedKey, err error) {
	d := parseDoc(content)
	used := make([]bool, len(prior))
	// own finds the unused prior entry whose Written is the line.
	own := func(key, line string) int {
		for i, p := range prior {
			if !used[i] && p.File == file && p.Key == key && p.Written == line {
				return i
			}
		}
		return -1
	}
	for _, k := range want {
		idx := d.active(k.Name)
		if len(idx) == 0 {
			text := k.Name + " = " + k.Value
			d.appendManaged(text)
			rec = append(rec, RecordedKey{File: file, Key: k.Name, Written: text})
			continue
		}
		type change struct {
			line int
			prev *RecordedKey
		}
		var edit []change
		for _, i := range idx {
			_, cur, _ := parseActive(d.lines[i])
			switch {
			case sameValue(cur, k.Value):
			case own(k.Name, bare(d.lines[i])) >= 0:
				j := own(k.Name, bare(d.lines[i]))
				used[j] = true
				edit = append(edit, change{i, &prior[j]})
			case isShipped(defaults, file, k.Name, cur):
				edit = append(edit, change{i, nil})
			default:
				ce := &ConflictError{File: file, Key: k.Name, Value: cur, Wanted: k.Value}
				if len(idx) > 1 {
					for _, j := range idx {
						ce.Lines = append(ce.Lines, j+1)
					}
				}
				return nil, nil, ce
			}
		}
		for _, c := range edit {
			cr := ""
			if strings.HasSuffix(d.lines[c.line], "\r") {
				cr = "\r"
			}
			text := k.Name + " = " + k.Value
			r := RecordedKey{File: file, Key: k.Name, HadActive: true, Previous: bare(d.lines[c.line]), Written: text}
			if c.prev != nil {
				r.HadActive, r.Previous = c.prev.HadActive, c.prev.Previous
			}
			rec = append(rec, r)
			d.lines[c.line] = text + cr
		}
	}
	if len(rec) == 0 {
		return content, nil, nil
	}
	return d.bytes(), rec, nil
}

// isShipped reports whether the value is the shipped default of the key.
func isShipped(defaults []Default, file, name, value string) bool {
	for _, d := range defaults {
		if d.File == file && d.Key == name {
			return sameValue(d.Shipped, value)
		}
	}
	return false
}

// Limitation: restore takes the first line that reads Written, in record
// order. When a key has several active lines and the operator adds, after
// the edit, a line that reads exactly like Written before the recorded
// ones, that line is taken for the deployer's. The record has no line
// numbers (they would not survive the operator's edits either).
//
// RestoreKeys undoes EditKeys: a line the deployer replaced gets its
// original text back, a line it appended is removed. Only a line that still
// holds exactly what the deployer wrote is touched; one the operator
// changed since stays, and notes say so.
func RestoreKeys(content []byte, rec []RecordedKey) (out []byte, notes []string) {
	d := parseDoc(content)
	for _, r := range rec {
		i := d.find(r.Written)
		if i < 0 {
			if r.HadActive && d.find(r.Previous) >= 0 {
				continue // restored already
			}
			if len(d.active(r.Key)) > 0 {
				notes = append(notes, fmt.Sprintf("%s: %s was changed since the deployer set it; left as it is", r.File, r.Key))
			}
			continue
		}
		if r.HadActive {
			d.lines[i] = r.Previous + strings.TrimPrefix(d.lines[i], r.Written)
		} else {
			d.remove(i)
		}
	}
	return d.bytes(), notes
}

// tokenLineRe splits an assignment into the part up to the value and the
// rest.
var tokenLineRe = regexp.MustCompile(`^(\s*[A-Za-z_][A-Za-z0-9_]*\s*=\s*)(.*)$`)

// splitValue splits what follows the `=` into the quote ("" for a bare
// value), the inner text and the tail (spacing and comment).
func splitValue(rest string) (quote, inner, tail string) {
	if rest != "" && (rest[0] == '"' || rest[0] == '\'') {
		if end := strings.IndexByte(rest[1:], rest[0]); end >= 0 {
			return rest[:1], rest[1 : 1+end], rest[2+end:]
		}
	}
	end := strings.IndexFunc(rest, func(r rune) bool { return r == '#' || r == ' ' || r == '\t' })
	if end < 0 {
		end = len(rest)
	}
	return "", rest[:end], rest[end:]
}

// AddToken adds a token to the option string of a key (`KEY="a b"`) in
// place, keeping the other options, the quote style and the comment. The
// last active line counts, as in a shell. rec is nil when the string has the
// token already; the deployer then wrote nothing.
func AddToken(content []byte, file, key, token string) (out []byte, rec *RecordedToken) {
	d := parseDoc(content)
	idx := d.active(key)
	if len(idx) == 0 {
		text := key + `="` + token + `"`
		d.appendManaged(text)
		return d.bytes(), &RecordedToken{File: file, Key: key, Token: token, Written: text}
	}
	i := idx[len(idx)-1]
	line := bare(d.lines[i])
	m := tokenLineRe.FindStringSubmatch(line)
	quote, inner, tail := splitValue(m[2])
	if slices.Contains(strings.Fields(inner), token) {
		return content, nil
	}
	switch {
	case strings.TrimSpace(inner) == "":
		inner += token
	case strings.HasSuffix(inner, " "):
		inner += token
	default:
		inner += " " + token
	}
	if quote == "" {
		quote = `"`
	}
	text := m[1] + quote + inner + quote + tail
	cr := strings.TrimPrefix(d.lines[i], line)
	d.lines[i] = text + cr
	return d.bytes(), &RecordedToken{File: file, Key: key, Token: token, Previous: line, Written: text}
}

// RemoveToken undoes AddToken: the line the deployer appended is removed,
// the one it edited gets its original text back. A line the operator
// changed since stays, and note says so.
func RemoveToken(content []byte, rec RecordedToken) (out []byte, note string) {
	d := parseDoc(content)
	i := d.find(rec.Written)
	if i < 0 {
		if rec.Previous != "" && d.find(rec.Previous) >= 0 {
			return content, "" // removed already
		}
		if len(d.active(rec.Key)) > 0 {
			note = fmt.Sprintf("%s: %s was changed since the deployer added %s; left as it is", rec.File, rec.Key, rec.Token)
		}
		return content, note
	}
	if rec.Previous == "" {
		d.remove(i)
	} else {
		d.lines[i] = rec.Previous + strings.TrimPrefix(d.lines[i], rec.Written)
	}
	return d.bytes(), ""
}

// MergeRecords folds the entries one apply returned into the stored ones. An
// entry for a line the record knows keeps its Previous and HadActive and
// takes the new Written; a new line is added; nothing is ever dropped, so an
// apply that changed nothing leaves the record as it was. Lines match by
// (File, Key, HadActive, Previous); an entry without such a match is new
// and appended (EditKeys keeps the Previous of a line it edits again).
func MergeRecords(old, new []RecordedKey) []RecordedKey {
	out := slices.Clone(old)
	used := make([]bool, len(out))
	take := func(match func(o RecordedKey) bool) int {
		for i, o := range out {
			if !used[i] && match(o) {
				return i
			}
		}
		return -1
	}
	for _, n := range new {
		i := take(func(o RecordedKey) bool {
			return o.File == n.File && o.Key == n.Key && o.HadActive == n.HadActive && o.Previous == n.Previous
		})
		if i < 0 {
			out = append(out, n)
			used = append(used, true)
			continue
		}
		used[i] = true
		out[i].Written = n.Written
	}
	return out
}

// MergeTokens folds the token entries of an apply into the stored ones,
// keyed by (File, Key, Token). Unlike a key, a later entry takes the place
// of the stored one whole: AddToken records only a line without the token,
// which is the line as the operator left it, so its removal gives back the
// options the operator set since.
func MergeTokens(old, new []RecordedToken) []RecordedToken {
	out := slices.Clone(old)
	for _, n := range new {
		i := slices.IndexFunc(out, func(o RecordedToken) bool {
			return o.File == n.File && o.Key == n.Key && o.Token == n.Token
		})
		if i < 0 {
			out = append(out, n)
			continue
		}
		out[i] = n
	}
	return out
}
