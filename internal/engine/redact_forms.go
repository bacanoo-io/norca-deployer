// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"regexp"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// The forms of a secret in a message that need more than a replacement.

// noSecretRe finds a value that says nothing, whatever the name of its setting is
// ("AUTH_ENABLED: true", "TOKEN_TTL: 3600"): it is in every text, and without it the
// output of a plan has gaps everywhere. Somebody whose password is such a word sees
// it.
var noSecretRe = regexp.MustCompile(`^(?i:true|false|yes|no|on|off|none|null|default|auto|enabled|disabled|required|optional|norca|rsa|ecdsa|ed25519|[0-9]{1,6}([smhd%]|ms|[KMGT]i?B?)?)$`)

// windowsCalls are the functions of Windows that an error of Go begins with.
const windowsCalls = `CreateFile|CreateProcess|DeleteFile|DeviceIoControl|DuplicateHandle|FindFirstFile|FindNextFile|FormatMessage|GetExitCodeProcess|` +
	`GetFileAttributesEx|GetFileInformationByHandle(?:Ex)?|GetFileType|GetFinalPathNameByHandle|MoveFileEx|OpenProcess|RemoveDirectory|SetFileInformationByHandle|TerminateProcess|WaitForSingleObject`

// maskedName is the name of a setting with a secret, as a message has it.
const maskedName = `(?:passw|passphrase|pass(?:\b|[\d_-])|pwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|credential|encrypt)[\w.-]*`

var (
	// namedValueRe finds the place before a value: after "NAME=", in $1 or
	// `"NAME":`, where any value counts, and in $2 after "NAME:", "--NAME" and
	// "Bearer", where a sentence can go on too.
	namedValueRe = regexp.MustCompile(`(?i)(` + maskedName + `(?:["']?\s*=|["']\s*:)\s*)|(` +
		maskedName + `:[ \t]*|(?:^|\s)--?[\w-]*` + maskedName + `[ \t]+|\b(?:bearer|basic)[ \t]+)`)
	// valueRe is a value; the end of a quoted one can be cut off.
	valueRe = regexp.MustCompile(`^(?:"(?:[^"\\]|\\.)*"|'[^']*'|"[^"\r\n]*|'[^'\r\n]*|[^\s"',;)]+)`)
	// sentenceRe is how a sentence goes on: "token: open /a: no such file",
	// "a bearer token is missing", "token: CreateFile a: Access is denied".
	sentenceRe = regexp.MustCompile(`^(?:[A-Z]?[a-z]+|` + windowsCalls + `|HTTP|EOF):?[ \t]+[^\s]`)
	// noValueRe is what an error has after "NAME:" that is no secret: the path of a
	// file, a status or a count. A password can begin with a slash too, so a path has
	// two parts, and small letters or a colon after it.
	noValueRe = regexp.MustCompile(`^(?:[0-9]{1,3}:?|[A-Za-z]:\\[\w.\\-]*:?|(?:\.\.?|\.[\w-]+)/[\w./-]+:?|(?:/[\w.-]+){2,}:|(?:/[a-z0-9_.-]+){2,})$`)
	// pathFlagRe is a flag that names a file.
	pathFlagRe = regexp.MustCompile(`(?i)-(?:file|path|dir)\s*$`)
	flagRe     = regexp.MustCompile(`^\s*-`)
)

// messageForms are more forms that only a message has. $1 and $2 stay.
var messageForms = []*regexp.Regexp{
	// The address of a database: user:password@tcp(host).
	regexp.MustCompile(`((?:^|[\s"'=(,;\[{]))[^\s"':@/=(,;]*:[^\s"']*(@[a-z][a-z0-9+]*\()`),
	regexp.MustCompile(`(?i)(<[\w.:-]*` + maskedName + `[^<>]*>)[^<]+(</)`),
	// The file .netrc. "password x" alone is in too many sentences.
	regexp.MustCompile(`(?i)(\b(?:machine\s+\S+|default)\s+login\s+\S+\s+password\s+)\S+()`),
}

var (
	// userFlagRe is the login of a program: curl -u user:password.
	userFlagRe = regexp.MustCompile(`((?:^|\s)(?:-u[ \t]*|--(?:proxy-)?user(?:[ \t]+|=)))("[^\s":/]+:[^"\r\n]+"|'[^\s':/]+:[^'\r\n]+'|[^\s"':/]+:/?[^\s"'/][^\s"']*)`)
	// idsRe are the numbers of a user and a group.
	idsRe = regexp.MustCompile(`^[0-9]{1,6}:[0-9]{1,6}$`)
)

func hideMessageForms(s string) string {
	for _, re := range messageForms {
		s = re.ReplaceAllString(s, "${1}"+mark+"${2}")
	}
	return userFlagRe.ReplaceAllStringFunc(s, func(found string) string {
		m := userFlagRe.FindStringSubmatch(found)
		if idsRe.MatchString(m[2]) {
			return found
		}
		return m[1] + mark
	})
}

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
			isFlag := flagRe.MatchString(name) // no sentence goes on after a flag
			afterColon := strings.HasSuffix(strings.TrimRight(name, " \t"), ":")
			if !isFlag && sentenceRe.MatchString(rest) || afterColon && noValueRe.MatchString(value) || isFlag && (strings.HasPrefix(value, "-") || pathFlagRe.MatchString(name)) {
				value = ""
			}
		}
		if value != "" {
			b.WriteString(mark)
		}
		s = rest[len(value):]
	}
}

var (
	// urlEndRe is a text up to the next space.
	urlEndRe = regexp.MustCompile(`^\S*`)
	portRe   = regexp.MustCompile(`^(?:\[[^\]]*\]|[^:]*)(?::[0-9]{0,5})?$`)
)

// hideLogins hides the login of each URL. A password can have an @ and, against the
// rules, a / in it; an @ in the path of a URL is no login. Several URLs can come
// without a space between them, so each "://" is looked at by itself. When nobody can
// say where a login ends, it is the last @ before the next space, although more than
// the login goes with that.
//
// A password like "1234/5" cannot be told from a port with a path, and stays.
func hideLogins(s string) string {
	var b strings.Builder
	from := 0         // what is not written yet
	end, last := 0, 0 // the next space, and the last @ before it
	for at := 0; ; {
		i := strings.Index(s[at:], "://")
		if i < 0 {
			return b.String() + s[from:]
		}
		start := at + i + len("://")
		at = start
		if start >= end {
			end = start + len(urlEndRe.FindString(s[start:]))
			last = start + strings.LastIndexByte(s[start:end], '@')
		}
		host := s[start:end]
		if i := strings.IndexAny(host, `/?#"'`); i >= 0 {
			host = host[:i]
		}
		login := start + strings.LastIndexByte(host, '@')
		if login < start && !portRe.MatchString(host) {
			login = last
		}
		if login < start {
			continue
		}
		b.WriteString(s[from:start] + mark)
		from, at = login, login
	}
}

// path is the name of a file. It says which file changes, so a short secret in it
// stays: it is a word of the paths of the deployer, or no secret.
func (r *redactor) path(s string) string { return printable(shown(r.known(s, false)), "") }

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
