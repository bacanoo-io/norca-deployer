// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// A write of a secret can come back in the answer: the servers answer a Variable with the Variable.
// When the call fails, the connector puts all of that into its error. So the text of such a call is
// shown only when it surely has no part of a secret, and an answer that was cut can have a part that
// nobody finds.

const textNotShown = "the text is not shown, as it can have a secret"

// secretWrite is a write whose request has secrets.
type secretWrite struct {
	label, path string
	body        []byte
	// secrets are the values that no text may have.
	secrets []string
	// look is the command that shows whether the object is there, without its values.
	look string
}

// writeSecret sends a write with secrets. text is the answer of the servers for the status 200, and
// what an error can say for any other one. No error has a part of a secret, and none wraps an error
// that has one.
func (c *remoteCLI) writeSecret(w secretWrite) (status int, text string, err error) {
	out, err := c.run(writes, []string{"operator", "api", "-verbose", "-X", http.MethodPut, w.path}, w.body)
	if m := httpStatusRe.FindStringSubmatch(out); m != nil {
		status, _ = strconv.Atoi(m[1])
	}
	answer, look := strings.TrimSpace(answerBody(out)), fmt.Sprintf(". `%s` says whether it is there", w.look)
	switch {
	case err != nil && out == "":
		return 0, "", fmt.Errorf("%s: %w", w.label, err) // there is no output that it can have
	case stopped(err) != nil:
		return 0, "", fmt.Errorf("%s: %w", w.label, stopped(err))
	case status == http.StatusOK && err == nil:
		return status, answer, nil
	case status == 0:
		return 0, "", errors.New(w.label + ": " + cmp.Or(requestError(out, w.secrets), "the servers gave no answer that can be read ("+textNotShown+")") + look)
	case status == http.StatusOK:
		return 0, "", errors.New(w.label + ": HTTP 200, but the answer broke off (" + textNotShown + ")" + look)
	case answer != "" && wholeAnswer(out) && !strings.Contains(answer, "{") && !hasSecret(answer, w.secrets):
		return status, fmt.Sprintf("HTTP %d: %s%s", status, answer, look), nil
	default:
		return status, fmt.Sprintf("HTTP %d (%s)%s", status, textNotShown, look), nil
	}
}

// stopped is an interrupt without the output that came until then, nil for another error.
func stopped(err error) error {
	for _, why := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, why) {
			return fmt.Errorf("the command was stopped: %w", why)
		}
	}
	return nil
}

var contentLengthRe = regexp.MustCompile(`(?mi)^< Content-Length: ([0-9]+)\r?$`)

// wholeAnswer says that the output of operator api has the whole answer. The command ends with an
// error for a status of 400 or above in any case, so only the length can tell.
func wholeAnswer(out string) bool {
	m := contentLengthRe.FindStringSubmatch(out)
	if m == nil {
		return false
	}
	want, err := strconv.Atoi(m[1])
	body := answerBody(out)
	return err == nil && (len(body) == want || len(strings.TrimRight(body, "\r\n")) == want)
}

var requestErrorRe = regexp.MustCompile(`(?m)^Error performing request: [^\r\n]+`)

// requestError is the line in which operator api says why it got no answer, as for a refused
// connection.
func requestError(out string, secrets []string) string {
	line := requestErrorRe.FindString(out)
	if hasSecret(line, secrets) {
		return ""
	}
	return line
}

// lookAtVariable is a command that finds a Variable and prints none of it.
func lookAtVariable(namespace, path string) string {
	return fmt.Sprintf("norca var get -namespace=%s -out=none %s", namespace, path)
}

// secretPart is the length from which a part of a secret counts.
const secretPart = 8

// hasSecret says that a text has a secret, a part of one, or one in another encoding.
func hasSecret(text string, secrets []string) bool {
	for _, s := range secrets {
		s = strings.TrimSpace(s)
		if s != "" && strings.Contains(text, s) {
			return true
		}
		for i := 0; i+secretPart <= len(s); i++ {
			if strings.Contains(text, s[i:i+secretPart]) {
				return true
			}
		}
	}
	return newRedactor(secrets).known(text, true) != text
}

// tokenHeaderRe finds the token among the headers of a request, also when the output ends in the
// middle of it.
var tokenHeaderRe = regexp.MustCompile(`(?i)(X-(?:Nomad|Norca)-Token: )[^\s)]+`)

func withoutTokenHeader(out string, err error) (string, error) {
	const hidden = "${1}" + redactedToken
	if err != nil {
		if msg := tokenHeaderRe.ReplaceAllString(err.Error(), hidden); msg != err.Error() {
			err = &redactedError{msg: msg, err: err}
		}
	}
	return tokenHeaderRe.ReplaceAllString(out, hidden), err
}

// withoutToken is the error of an acl command. Its output can have the token, and in an output that
// was cut nobody finds the rest of one.
func withoutToken(out, token string, err error) error {
	switch text := strings.TrimSpace(out); {
	case text == "":
		return err
	case stopped(err) != nil:
		return stopped(err)
	case !strings.HasPrefix(text, "Error") || strings.Contains(text, "{") || hasSecret(text, []string{token}):
		return errors.New("the output of the command is not shown, as it can have the token")
	default:
		return errors.New(text)
	}
}

// withoutAnswer is the error of a call whose request can have secrets, as a stack with its values. It
// does not have the output, in which the answer can be.
func withoutAnswer(out string, err error) error {
	switch {
	case err == nil || out == "":
		return err
	case stopped(err) != nil:
		return stopped(err)
	}
	return errors.New(cmp.Or(requestErrorRe.FindString(out), "the command on the server failed, and there is no whole answer ("+textNotShown+")"))
}
