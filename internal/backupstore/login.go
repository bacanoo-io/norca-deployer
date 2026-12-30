// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package backupstore knows the S3 stores of the backups: their logins, the credentials
// file in which the agent reads them, and one request that says whether a store answers.
//
// No error of this package has a part of a login or of what a store answered but for its
// error code.
package backupstore

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Login is the login of a store. It does not show itself.
type Login struct {
	AccessKey    string
	SecretKey    string
	SessionToken string
}

// String implements fmt.Stringer.
func (Login) String() string { return "(a login that is not shown)" }

// GoString implements fmt.GoStringer.
func (l Login) GoString() string { return l.String() }

// Values are the values of the login that nobody may see.
func (l Login) Values() []string {
	var res []string
	for _, v := range []string{l.AccessKey, l.SecretKey, l.SessionToken} {
		if v != "" {
			res = append(res, v)
		}
	}
	return res
}

// expansionRe is what the reader of the agent replaces with another key of the file.
var expansionRe = regexp.MustCompile(`%\([^)]+\)s`)

// Check refuses a login that is not whole, or that the agent would not read as it is from the
// credentials file. The error names the key.
func (l Login) Check() error {
	for _, k := range []struct {
		name, value string
		needed      bool
	}{{"access key", l.AccessKey, true}, {"secret key", l.SecretKey, true}, {"session token", l.SessionToken, false}} {
		switch {
		case k.value == "" && k.needed:
			return fmt.Errorf("the %s is empty", k.name)
		case strings.ContainsAny(k.value, "\r\n"):
			return fmt.Errorf("the %s has a line break", k.name)
		case strings.ContainsFunc(k.value, unicode.IsControl):
			return fmt.Errorf("the %s has a control character", k.name)
		case strings.TrimSpace(k.value) != k.value:
			return fmt.Errorf("the %s begins or ends with a space", k.name)
		case expansionRe.MatchString(k.value):
			return fmt.Errorf("the %s has a %%(...)s, which Norca would replace in the credentials file", k.name)
		}
	}
	return nil
}

// Profile is a login under the name that norca.hcl has for it.
type Profile struct {
	Name string
	Login
}

// plainValueRe is a value that the credentials file can have without quotes.
var plainValueRe = regexp.MustCompile(`^[A-Za-z0-9/+=_.:@~-]*$`)

// Section is the text of the profile in the credentials file of a server.
func (p Profile) Section() string {
	value := func(s string) string {
		if plainValueRe.MatchString(s) {
			return s
		}
		return "`" + s + "`"
	}
	// The token is there without a value too: the reader of the agent takes a missing key of
	// the profile a.b from the profile a.
	return "[" + p.Name + "]\n" +
		"aws_access_key_id = " + value(p.AccessKey) + "\n" +
		"aws_secret_access_key = " + value(p.SecretKey) + "\n" +
		"aws_session_token = " + value(p.SessionToken) + "\n"
}

// WrittenMark is in the first line of each file for a backup store that the deployer writes, so that
// it can tell them from those of others.
const WrittenMark = "written by norca-deployer"

// CredentialsFile is an AWS credentials file with the profiles.
func CredentialsFile(profiles []Profile) []byte {
	var b strings.Builder
	b.WriteString("# The logins of the backup stores, " + WrittenMark + "\n")
	for _, p := range profiles {
		b.WriteString("\n" + p.Section())
	}
	return []byte(b.String())
}

// ErrNoProfile says that a credentials file does not have the profile.
var ErrNoProfile = errors.New("it does not have the profile")

// DefaultProfile is the profile of a credentials file that is meant without a name.
const DefaultProfile = "default"

// ProfileNames are the names of the profiles of a credentials file, each once.
func ProfileNames(file []byte) []string {
	var res []string
	for line := range strings.Lines(string(file)) {
		if name, ok := profileName(strings.TrimSpace(line)); ok && !slices.Contains(res, name) {
			res = append(res, name)
		}
	}
	return res
}

// profileName is the name in the first line of a profile.
func profileName(line string) (name string, ok bool) {
	if !strings.HasPrefix(line, "[") {
		return "", false
	}
	name, _, ok = strings.Cut(line[1:], "]")
	name = strings.TrimSpace(name)
	if rest, isConfig := strings.CutPrefix(name, "profile "); isConfig { // as in the file config
		name = strings.TrimSpace(rest)
	}
	return name, ok
}

// ReadProfile reads a profile of an AWS credentials file, DefaultProfile for "". A value that
// programs read differently is refused, because the check and the agents could then have two
// logins.
func ReadProfile(file []byte, profile string) (Login, error) {
	if profile == "" {
		profile = DefaultProfile
	}
	var (
		res   Login
		keys  = map[string]*string{"aws_access_key_id": &res.AccessKey, "aws_secret_access_key": &res.SecretKey, "aws_session_token": &res.SessionToken}
		here  bool // the lines are of the profile
		found bool
		other string // a key of the profile that gets a login from somewhere else
		nr    int
	)
	for line := range strings.Lines(string(bytes.TrimPrefix(file, []byte("\xef\xbb\xbf")))) {
		nr++
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			name, ok := profileName(line)
			if !ok {
				return Login{}, fmt.Errorf("line %d: the name of a profile has no end", nr)
			}
			here = name == profile
			found = found || here
			continue
		}
		if !here {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue // of a key that is not one of a login
		}
		key = strings.ToLower(strings.TrimSpace(key))
		switch key {
		case "credential_process", "sso_session", "sso_start_url", "role_arn", "source_profile", "web_identity_token_file":
			other = key
		}
		into := keys[key]
		if into == nil {
			continue
		}
		plain, err := iniValue(strings.TrimSpace(value))
		if err != nil {
			return Login{}, fmt.Errorf("line %d: %s %w", nr, key, err)
		}
		*into = plain
	}
	switch {
	case !found:
		return Login{}, ErrNoProfile
	case (res.AccessKey == "" || res.SecretKey == "") && other != "":
		return Login{}, fmt.Errorf("the profile has no aws_access_key_id and aws_secret_access_key, but %s, which works only on the machine that has it", other)
	}
	if err := res.Check(); err != nil {
		return Login{}, err
	}
	return res, nil
}

// iniValue is the value of a key.
func iniValue(v string) (string, error) {
	if len(v) >= 2 && strings.IndexByte("\"'`", v[0]) >= 0 && v[len(v)-1] == v[0] {
		if text := v[1 : len(v)-1]; v[0] == '`' || strings.IndexByte(text, v[0]) < 0 {
			return text, nil // the last ` ends the value for the agent too
		}
		return "", errors.New("has the quotes around it in the value too, which not all programs read alike: take another kind of quotes")
	}
	if strings.ContainsAny(v, "#;\"'`") || strings.HasSuffix(v, `\`) {
		return "", errors.New("has a sign that not all programs read alike: put the value into quotes, without a comment behind it")
	}
	return v, nil
}
