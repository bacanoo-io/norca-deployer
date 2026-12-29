// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	hclparser "github.com/hashicorp/hcl/hcl/parser"
	"github.com/hashicorp/hcl/hcl/token"
	"gopkg.in/yaml.v3"
)

// The parsers put the text of the file into some of their errors, and a text
// beside a missing sign is often a password. So no message of a parser comes
// out as it is: a reason is shown when it is one of the lists below, whose
// entries have no text of a file, and every other one becomes unknownReason. A
// new version of a library can have new reasons, which then are not shown
// until they are in the list.

// unknownReason is the reason of a parser that is in no list.
const unknownReason = "the file has a mistake here"

// hclReasons are reasons of HCL v1 and of its parser of JSON.
var hclReasons = []string{
	"EOF token found", "comment not terminated", "expected '/' for comment", "heredoc expected second '<', didn't see it",
	"heredoc not terminated", "illegal", "illegal UTF-8 encoding", "illegal char", "illegal char escape", "illegal character",
	"illegal hexadecimal number", "illegal octal number", "invalid characters in heredoc anchor", "literal not terminated",
	"no object keys found!", "numbers cannot start with 0", "unexpected null character (0x00)",
	"unicode code point U+E123 reserved for internal use", "zero-length heredoc anchor",
}

var (
	// hclKindRe are the ones that end with the kind of a token.
	hclKindRe = regexp.MustCompile(`^(?:nested object expected: LBRACE got|expected: (?:STRING|IDENT \| STRING|IDENT \| STRING \| ASSIGN \| LBRACE) got|` +
		`object expected closing RBRACE got|error parsing list, expected comma or list end, got|unexpected token while parsing list): [A-Z]+$`)
	// hclTokenRe are the ones with a token: its place, its kind and its text.
	hclTokenRe = regexp.MustCompile(`^(?:Unknown token|Expected object(?: value)?, got unknown token): \S+ ([A-Z]+) `)
	// hclKeyRe is the one of a key without a value. It has the texts after the
	// key too, up to the end of the line.
	hclKeyRe = regexp.MustCompile(`(?s)^key '.*' expected start of object \('\{'\) or assignment \('='\)$`)
	// hclInListRe is before the error of a value in a list.
	hclInListRe = regexp.MustCompile(`^error while trying to parse (?:object|list) within list: `)
	// hclPlaceRe is the place before a reason, as the parser of JSON has it and
	// the errors in a list.
	hclPlaceRe = regexp.MustCompile(`^(?:At )?(\d+):(\d+): `)
)

// hclError is an error of HCL v1 without a text of the file. advise is true
// where missing quotes are the likely reason of a word that HCL does not know.
func hclError(err error, advise bool) error {
	var (
		pos token.Pos
		msg = err.Error()
	)

	if at, ok := errors.AsType[*hclparser.PosError](err); ok {
		pos, msg = at.Pos, at.Err.Error()
	}

	// The place that counts is the innermost one.
	for {
		if rest := hclInListRe.ReplaceAllString(msg, ""); rest != msg {
			msg = rest
		} else if at := hclPlaceRe.FindStringSubmatch(msg); at != nil {
			pos.Line, _ = strconv.Atoi(at[1])
			pos.Column, _ = strconv.Atoi(at[2])
			msg = msg[len(at[0]):]
		} else {
			break
		}
	}

	reason := errors.New(hclReason(msg, advise))
	if !pos.IsValid() {
		return reason
	}

	return &hclparser.PosError{Pos: pos, Err: reason}
}

func hclReason(msg string, advise bool) string {
	if at := hclTokenRe.FindStringSubmatch(msg); at != nil {
		msg = "unknown token: " + at[1]
	} else if strings.HasPrefix(msg, "illegal char: ") { // of JSON, with the sign
		msg = "illegal char"
	} else if hclKeyRe.MatchString(msg) {
		msg = "a key without = or { after it"
	} else if !slices.Contains(hclReasons, msg) && !hclKindRe.MatchString(msg) {
		msg = unknownReason
	}

	if advise && (msg == "unknown token: IDENT" || msg == "unexpected token while parsing list: IDENT") {
		return missingQuotes
	}

	return msg
}

// hcl2Details are the summaries of HCL2 whose details have no text of the file.
var hcl2Details = []string{
	"Argument or block definition required", "Extra characters after expression", "Extra characters after interpolation expression",
	"Invalid 'for' directive", "Invalid 'for' expression", "Invalid argument name", "Invalid attribute name", "Invalid block definition",
	"Invalid character", "Invalid character encoding", "Invalid expression", "Invalid multi-line string", "Invalid number literal",
	"Invalid single-argument block definition", "Invalid template directive", "Missing argument separator", "Missing attribute separator",
	"Missing attribute value", "Missing close bracket on index", "Missing close bracket on splat index", "Missing closing parenthesis",
	"Missing expression", "Missing false expression in conditional", "Missing function name", "Missing item separator",
	"Missing key/value separator", "Missing newline after argument", "Missing newline after block definition", "Missing open parenthesis",
	"Nested splat expression not allowed", "Unbalanced parentheses", "Unclosed configuration block", "Unclosed configuration body",
	"Unclosed template interpolation sequence", "Unexpected comma after argument", "Unterminated function call",
	"Unterminated object constructor expression", "Unterminated string literal", "Unterminated template string",
	"Unterminated tuple constructor expression",
}

// Error has the reason of HCL2 without a text of the file: the summaries never
// have one.
func (e *hcl2Error) Error() string {
	msg := fmt.Sprintf("%s: %s", e.first.Subject, e.first.Summary)
	if slices.Contains(hcl2Details, e.first.Summary) {
		msg += "; " + e.first.Detail
	}

	return msg
}

// yamlReasons are the beginnings of the reasons of YAML, which go on without a
// text of the file.
var yamlReasons = []string{
	"!!binary value contains", "attempted to go past the end", "block sequence entries are not", "control characters are not",
	"could not find", "did not find", "document contains excessive aliasing", "exceeded max depth", "expected low surrogate",
	"found ", "incomplete UTF-", "invalid Unicode", "invalid leading UTF-8", "invalid length of", "invalid trailing UTF-8",
	"map merge requires", "mapping keys are not", "mapping values are not", "unexpected low surrogate",
}

// yamlTags are the tags that YAML has. Another one is a text of the file.
var yamlTags = []string{"!!binary", "!!bool", "!!float", "!!int", "!!map", "!!merge", "!!null", "!!seq", "!!str", "!!timestamp"}

var (
	yamlLineRe   = regexp.MustCompile(`^line \d+: `)
	yamlAnchorRe = regexp.MustCompile(`(?s)^unknown anchor '(.*)' referenced$`)
	yamlTagRe    = regexp.MustCompile("(?s)^cannot decode .*` as a (" + strings.Join(yamlTags, "|") + ")$")
	// The value is before the last "into", with up to ten signs. The tag can be
	// one of the file too.
	yamlTypeRe  = regexp.MustCompile(`(?s)^cannot unmarshal (?:(` + strings.Join(yamlTags, "|") + `) )?.*into ([\w.\[\]*{} ]+)$`)
	yamlTwiceRe = regexp.MustCompile(`(?s)^mapping key (.*) already defined at (line \d+)$`)
)

// yamlError is an error of YAML without a text of the file. data is the file,
// nil after its parsing. An error of our own code, which reads some of the
// blocks, stays as it is.
func yamlError(err error, data []byte) error {
	if err == nil {
		return nil
	}

	if types, ok := errors.AsType[*yaml.TypeError](err); ok {
		reasons := make([]string, len(types.Errors))
		for i, msg := range types.Errors {
			reasons[i] = yamlReason(msg, nil)
		}

		return &yaml.TypeError{Errors: reasons}
	}

	msg, ok := strings.CutPrefix(err.Error(), "yaml: ")
	if !ok {
		return err
	}

	return errors.New("yaml: " + yamlReason(msg, data))
}

// withoutLines takes the lines out of an error of yamlError. A file of HCL is
// written as YAML and then decoded, so they are lines of a text that nobody has.
func withoutLines(err error) error {
	types, ok := errors.AsType[*yaml.TypeError](err)
	if !ok {
		return err
	}

	reasons := make([]string, len(types.Errors))
	for i, msg := range types.Errors {
		reasons[i] = yamlLineRe.ReplaceAllString(msg, "")
	}

	return &yaml.TypeError{Errors: reasons}
}

func yamlReason(msg string, data []byte) string {
	line := yamlLineRe.FindString(msg)
	msg = msg[len(line):]

	if at := yamlAnchorRe.FindStringSubmatch(msg); at != nil {
		// The library does not say where. One place in the file is the one.
		star := []byte("*" + at[1])
		if bytes.Count(data, star) == 1 {
			line = fmt.Sprintf("line %d: ", bytes.Count(data[:bytes.Index(data, star)], []byte("\n"))+1)
		}

		msg = "a value begins with * and has no quotes, or its anchor is missing"
	} else if strings.HasPrefix(msg, "anchor '") {
		msg = "an anchor contains itself"
	} else if at := yamlTagRe.FindStringSubmatch(msg); at != nil {
		msg = "cannot decode a value as " + at[1]
	} else if at := yamlTypeRe.FindStringSubmatch(msg); at != nil {
		if at[1] == "" {
			at[1] = "a value"
		}

		msg = fmt.Sprintf("cannot unmarshal %s into %s", at[1], at[2])
	} else if at := yamlTwiceRe.FindStringSubmatch(msg); at != nil {
		shown := notShown
		if name, err := strconv.Unquote(at[1]); err == nil {
			shown = shownName(name)
		}

		msg = fmt.Sprintf("mapping key %s already defined at %s", shown, at[2])
	} else if !slices.ContainsFunc(yamlReasons, func(reason string) bool { return strings.HasPrefix(msg, reason) }) {
		msg = unknownReason
	}

	return line + msg
}

// mergeKey is the key of YAML that merges another mapping.
const mergeKey = "<<"

// notShown is in an error in place of a name that the user gave.
const notShown = "(not shown: it can have a value in it)"

// isPlainName reports whether a name that the user gave has only the signs that
// a name has. When a sign is missing after a key, the parser takes the key with
// its value for a name.
func isPlainName(name string) bool {
	if name == mergeKey {
		return true
	}

	for _, c := range []byte(name) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("_-./", c) >= 0) {
			return false
		}
	}

	return name != "" && len(name) <= 64
}

// shownName is a name that the user gave, for an error: a key, or the value of a
// key that has a text of many lines beside it (phase and inline). Without the
// line of the second key, YAML reads its text as a part of the value.
func shownName(name string) string {
	if name != "" && !isPlainName(name) {
		return notShown
	}

	return strconv.Quote(name)
}

// shownKey is a key of a map, for an error. A key without a value can be the
// value of the key before it (keyPair.leftOut).
func shownKey(key, value string) string {
	if value == "" {
		return notShown
	}

	return shownName(key)
}

// withName is a place of the plan with the name of what is there, for an error.
func withName(place, name string) string {
	if !isPlainName(name) {
		return place
	}

	return place + " (" + name + ")"
}

// plainURLRe is a URL, or what somebody wrote for one, without a sign that a
// login, a query or an escape needs.
var plainURLRe = regexp.MustCompile(`^([A-Za-z]+:/{1,3})?[A-Za-z0-9._~{}-]*(:[0-9]+)?(/[A-Za-z0-9._~+{}/-]*)?$`)

// shownURL is a URL that the user gave, for an error. The check that refuses a
// login in a URL comes later than the one that the URL can be read.
func shownURL(raw string) string {
	if !plainURLRe.MatchString(raw) {
		return "(not shown: it can have a login in it)"
	}

	return strconv.Quote(raw)
}
