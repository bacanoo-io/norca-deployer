// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// The forms of a secret in a message that need more than a replacement.

// noSecretRe finds a value that says nothing, whatever the name of its setting is
// ("AUTH_ENABLED: true", "TOKEN_TTL: 3600"): it is in every text, and without it the
// output of a plan has gaps everywhere. Somebody whose password is such a word sees
// it.
var noSecretRe = regexp.MustCompile(`^(?i:true|false|yes|no|on|off|none|null|default|auto|enabled|disabled|required|optional|norca|rsa|ecdsa|ed25519|[0-9]{1,6}([smhd%]|ms|[KMGT]i?B?)?)$`)

// secretName is the name of a setting with a secret, as a message has it.
const secretName = `(?:passw|passphrase|pass(?:\b|[\d_-])|pwd|secret|token|api_?key|access_?key|private_?key|credential|encrypt)[\w.-]*`

var (
	// namedValueRe finds the place before a value: after "NAME=", in $1 or
	// `"NAME":`, where any value counts, and in $2 after "NAME:", "--NAME" and
	// "Bearer", where a sentence can go on too.
	namedValueRe = regexp.MustCompile(`(?i)(` + secretName + `(?:["']?\s*=|["']\s*:)\s*)|(` +
		secretName + `:[ \t]*|(?:^|\s)--?[\w-]*` + secretName + `[ \t]+|\b(?:bearer|basic)[ \t]+)`)
	valueRe = regexp.MustCompile(`^(?:"(?:[^"\\]|\\.)*"|'[^']*'|(?:` + notShown + `|[^\s"',;)])+)`)
	// sentenceRe is how a sentence goes on: "token: open /a: no such file",
	// "a bearer token is missing".
	sentenceRe = regexp.MustCompile(`^(?:[A-Z]?[a-z]+|HTTP|EOF):?[ \t]+[^\s]`)
	// pathFlagRe is a flag that names a file.
	pathFlagRe = regexp.MustCompile(`(?i)-(?:file|path|dir)\s*$`)
	flagRe     = regexp.MustCompile(`^\s*-`)
)

// hideNamedValues hides the values that have the name of a secret.
func hideNamedValues(s string) string {
	var b strings.Builder
	for {
		m := namedValueRe.FindStringSubmatchIndex(s)
		if m == nil {
			b.WriteString(s)
			return b.String()
		}
		before, rest := s[:m[1]], s[m[1]:]
		b.WriteString(before)
		value := valueRe.FindString(rest)
		if m[2] < 0 { // no "="
			name := s[m[4]:m[5]]
			isFlag := flagRe.MatchString(name)
			if sentenceRe.MatchString(rest) || isFlag && (strings.HasPrefix(value, "-") || pathFlagRe.MatchString(name)) {
				value = ""
			}
		}
		if value != "" {
			b.WriteString(notShown)
		}
		s = rest[len(value):]
	}
}

var (
	urlRe  = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://((?:` + notShown + `|\S)*)`)
	portRe = regexp.MustCompile(`^(?:\[[^\]]*\]|[^:]*)(?::[0-9]{0,5})?$`)
)

// hideLogins hides the login of each URL. A password can have an @ and, against the
// rules, a / in it; an @ in the path of a URL is no login.
func hideLogins(s string) string {
	if !strings.Contains(s, "://") {
		return s
	}
	var b strings.Builder
	from := 0
	for _, m := range urlRe.FindAllStringSubmatchIndex(s, -1) {
		start, rest := m[2], s[m[2]:m[3]]
		host := rest
		if i := strings.IndexAny(rest, `/?#"'`); i >= 0 {
			host = rest[:i]
		}
		at := strings.LastIndexByte(host, '@')
		if at < 0 && !portRe.MatchString(host) {
			at = strings.LastIndexByte(rest, '@')
		}
		if at < 0 {
			continue
		}
		b.WriteString(s[from:start] + notShown)
		from = start + at
	}
	return b.String() + s[from:]
}

// maxEscaped is the length of the longest secret that is looked for in any mix of
// escapes: longer ones are no part of an address.
const maxEscaped = 256

// escapedForm finds a secret in which any character is escaped as in an address, in
// capitals or not; nil when it has no such form.
func escapedForm(s string) *regexp.Regexp {
	if len(s) > maxEscaped || !utf8.ValidString(s) || utf8.RuneCountInString(s) < minSecretWord {
		return nil
	}
	var b strings.Builder
	for _, r := range s {
		b.WriteString("(?:" + regexp.QuoteMeta(string(r)) + "|(?i:")
		for _, c := range []byte(string(r)) {
			fmt.Fprintf(&b, "%%%02x", c)
		}
		b.WriteString(")")
		if r == ' ' {
			b.WriteString(`|\+`)
		}
		b.WriteString(")")
	}
	re, err := regexp.Compile(b.String())
	if err != nil {
		return nil
	}
	return re
}

// hideEscaped hides the secrets that have an escape in them. The others are found
// without this.
func (r *redactor) hideEscaped(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	for _, re := range r.escaped() {
		s = re.ReplaceAllStringFunc(s, func(found string) string {
			if strings.Contains(found, "%") {
				return notShown
			}
			return found
		})
	}
	return s
}

// base64LinesRe is base64 in lines.
var base64LinesRe = regexp.MustCompile(`[A-Za-z0-9+/_=-]{16,}(?:\r?\n[ \t]*[A-Za-z0-9+/_=-]{4,})+`)

// hideBase64Lines hides base64 in lines that has a secret in it, which can be on two
// of them.
func (r *redactor) hideBase64Lines(s string) string {
	return base64LinesRe.ReplaceAllStringFunc(s, func(found string) string {
		one := strings.Join(strings.Fields(found), "")
		if r.long.Replace(one) != one {
			return notShown
		}
		return found
	})
}

// path is the name of a file. It says which file changes, so a short secret in it
// stays: it is a word of the paths of the deployer, or no secret.
func (r *redactor) path(s string) string { return printable(r.long.Replace(s), "") }

// onePathRe is a text that is only a path.
var onePathRe = regexp.MustCompile(`^(?:/|[A-Za-z]:\\)\S*$`)

// what is the What of a change: the path of a file, or what runs.
func (r *redactor) what(c connector.NodeChange) string {
	switch c.Kind {
	case connector.ChangeCreate, connector.ChangeUpdate, connector.ChangeDelete, connector.ChangeMode:
		return r.path(c.What)
	}
	return r.title(c.What)
}

// dependsOn is the What of an earlier change.
func (r *redactor) dependsOn(c connector.NodeChange) string {
	if onePathRe.MatchString(c.DependsOn) {
		return r.path(c.DependsOn)
	}
	return r.title(c.DependsOn)
}
