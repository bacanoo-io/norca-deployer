// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/netip"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// redactor takes the known secrets out of what a run that only reads tells. It is
// the second line: of the files of a node only that is shown which cannot be a
// secret (secretfiles.go). What is left are the texts of errors, warnings and
// steps, with a secret in any place.
type redactor struct {
	long *strings.Replacer
	// words are the short ones. They count only where they stand alone, because
	// they can be a part of any other word.
	words []string
	// escaped are all of them, as hideEscaped compares them.
	escaped []string
	// anyWord and anyEscaped change a text that has one of them. They look for all at
	// once: a line without a secret costs the same with ten thousand of them.
	anyWord, anyEscaped *strings.Replacer
}

const (
	// minSecretPart is the length from which a secret counts everywhere in a
	// text, in each of its encodings.
	minSecretPart = 8
	// minSecretWord is the length from which it counts as a word. A shorter one
	// is in every second line, and each gap would tell what it is.
	minSecretWord = 4
)

func newRedactor(secrets []string) *redactor {
	res := &redactor{}
	var long []string
	add := func(s string) {
		if n := utf8.RuneCountInString(s); n >= minSecretPart {
			long = append(long, s)
		} else if n >= minSecretWord {
			res.words = append(res.words, s)
		}
	}
	seen := map[string]bool{} // each node can have the same login
	for _, s := range secrets {
		s = strings.TrimSpace(s)
		if seen[s] || noSecretRe.MatchString(s) {
			continue
		}
		seen[s] = true
		if utf8.RuneCountInString(s) >= minSecretWord {
			res.escaped = append(res.escaped, plusAsSpace(s))
		}
		add(s)
		for _, e := range encodings(s) {
			if len(e) >= minSecretPart {
				add(e)
			}
		}
		// A key or a file with credentials comes line by line too.
		if strings.Contains(s, "\n") {
			for line := range strings.Lines(s) {
				if line = strings.TrimSpace(line); len(line) >= minSecretPart && !strings.HasPrefix(line, "-----") && !noSecretRe.MatchString(line) {
					add(line)
				}
			}
		}
	}
	res.words, res.escaped = eachOnce(res.words), eachOnce(res.escaped)
	res.long, res.anyWord, res.anyEscaped = hider(eachOnce(long)), hider(res.words), hider(res.escaped)
	return res
}

// eachOnce sorts secrets with the longest first, so that one inside another leaves
// nothing of it, and drops those that are there twice.
func eachOnce(secrets []string) []string {
	slices.SortFunc(secrets, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
	return slices.Compact(secrets)
}

// hider replaces each of the secrets.
func hider(secrets []string) *strings.Replacer {
	pairs := make([]string, 0, 2*len(secrets))
	for _, s := range secrets {
		pairs = append(pairs, s, notShown)
	}
	return strings.NewReplacer(pairs...)
}

// encodings are the forms in which a node, a shell, an API or a file has a value.
func encodings(s string) []string {
	if s == "" {
		return nil
	}
	quoted := strconv.Quote(s)
	noHTML, _ := json.Marshal(s) // a string can always be encoded
	res := []string{
		quoted[1 : len(quoted)-1], string(noHTML[1 : len(noHTML)-1]),
		strings.ReplaceAll(s, "${", "$${"),
		strings.TrimSuffix(strings.TrimPrefix(connector.ShellQuote(s), "'"), "'"),
		strings.TrimSuffix(strings.TrimPrefix(connector.PSQuote(s), "'"), "'"),
		url.QueryEscape(s), url.PathEscape(s),
		hex.EncodeToString([]byte(s)), strings.ToUpper(hex.EncodeToString([]byte(s))),
	}
	// Base64 of the value alone, and of a longer text that has it in it
	// ("user:password"): three bytes are four characters, so there are three ways.
	// The characters at both ends have bits of the neighbours.
	for skip := range 3 {
		text := append(make([]byte, skip), s...)
		for _, enc := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
			full := enc.EncodeToString(text)
			res = append(res, full[(skip*8+5)/6:len(text)*8/6])
		}
	}
	return res
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' }

// replaceWord replaces word where neither side goes on with it.
func replaceWord(text, word string) string {
	var b strings.Builder
	for from := 0; ; {
		i := strings.Index(text[from:], word)
		if i < 0 {
			if from == 0 {
				return text
			}
			b.WriteString(text[from:])
			return b.String()
		}
		i += from
		end := i + len(word)
		before, _ := utf8.DecodeLastRuneInString(text[:i])
		after, _ := utf8.DecodeRuneInString(text[end:])
		first, _ := utf8.DecodeRuneInString(word)
		last, _ := utf8.DecodeLastRuneInString(word)
		if i > 0 && isWordRune(before) && isWordRune(first) || end < len(text) && isWordRune(after) && isWordRune(last) {
			_, size := utf8.DecodeRuneInString(text[i:])
			b.WriteString(text[from : i+size])
			from = i + size
			continue
		}
		b.WriteString(text[from:i] + notShown)
		from = end
	}
}

// secretForms are secrets that nobody has to know to find them. $1 stays, and no text
// without has is one.
var secretForms = []struct {
	has string
	re  *regexp.Regexp
}{
	// The query of a URL. hideLogins has its login.
	{"://", regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://(?:` + notShown + `|[^\s"'<>?])*\?)(?:` + notShown + `|[^\s"'<>])+`)},
	{"AGE-SECRET-KEY-", regexp.MustCompile(`()AGE-SECRET-KEY-[0-9A-Za-z]+`)},
}

// secretTexts are those that only a message can have.
var secretTexts = []*regexp.Regexp{
	regexp.MustCompile(`(-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----)[\s\S]*?(-----END [A-Z0-9 ]*-----|$)`),
	regexp.MustCompile(`(?i)(\b(?:authorization|x-[\w-]*(?:token|key|secret|auth)[\w-]*)["']?\s*[:=]\s*)[^\r\n]+()`),
}

// line is a line of a file.
func (r *redactor) line(s string) string {
	s = r.long.Replace(s)
	if r.anyWord.Replace(s) != s {
		for _, w := range r.words {
			s = replaceWord(s, w)
		}
	}
	s = hideLogins(r.hideEscaped(s))
	for _, f := range secretForms {
		if strings.Contains(s, f.has) { // a file can have a hundred thousand lines
			s = f.re.ReplaceAllString(s, "${1}"+notShown)
		}
	}
	return s
}

// text is a message: an error, a warning, what a step does. It is safe for a
// terminal.
func (r *redactor) text(s string) string {
	s = r.line(r.hideBase64Lines(strings.ReplaceAll(s, "\r\n", "\n")))
	for _, re := range secretTexts {
		s = re.ReplaceAllString(s, "${1}"+notShown+"${2}")
	}
	return printable(hideNamedValues(hideMessageForms(s)), "\n\t")
}

// title is a message of one line.
func (r *redactor) title(s string) string { return printable(r.text(s), "") }

// err is an error with the text without secrets. It still unwraps to the causes.
func (r *redactor) err(err error) error {
	if err == nil {
		return nil
	}
	if msg := r.text(err.Error()); msg != err.Error() {
		return &redactedError{msg: msg, err: err}
	}
	return err
}

// keepSecret notes a value that this run read or decrypted and that no output may
// have.
func (rd *reading) keepSecret(values ...string) {
	rd.mu.Lock()
	defer rd.mu.Unlock()
	for _, v := range values {
		if v != "" && !slices.Contains(rd.secrets, v) {
			rd.secrets = append(rd.secrets, v)
		}
	}
}

// redactor takes out every secret that the run has read until now.
func (r *Runner) redactor() *redactor { return newRedactor(r.knownSecrets()) }

// HideSecrets returns what takes the secrets that the run knows out of a text about the
// plan: at the start those that the plan has in plain text. The names of settings stay.
// It goes line by line, as a text about ten thousand nodes is long.
func (r *Runner) HideSecrets() func(text string) string {
	out := r.redactor()
	return func(text string) string {
		if !strings.Contains(text, "\n") {
			return out.line(text)
		}
		var b strings.Builder
		for line := range strings.Lines(out.long.Replace(text)) { // a key has several lines
			b.WriteString(out.line(line))
		}
		return b.String()
	}
}

func (r *Runner) knownSecrets() []string {
	secrets := planSecrets(r.plan)
	if r.installed != nil {
		secrets = append(secrets, planSecrets(r.installed.Nodes)...)
	}
	secrets = append(secrets, planSecrets(r.decom)...)
	if r.gossipKey != firstApply {
		secrets = append(secrets, r.gossipKey)
	}
	secrets = append(secrets, r.consulToken, string(r.backupSigning.key))
	for _, f := range r.admissionFiles {
		if onlyOwner(f.mode) {
			secrets = append(secrets, string(f.content))
		}
	}
	for _, auth := range r.dockerAuth {
		secrets = append(secrets, dockerSecrets(auth)...)
	}
	if rd := r.reading; rd != nil {
		rd.mu.Lock()
		secrets = append(secrets, rd.secrets...)
		rd.mu.Unlock()
	}
	return secrets
}

// dockerSecrets are the credentials in a config.json of Docker.
func dockerSecrets(file []byte) []string {
	var content struct {
		Auths map[string]map[string]any `json:"auths"`
	}
	if json.Unmarshal(file, &content) != nil {
		return []string{string(file)}
	}
	var res []string
	for _, auth := range content.Auths {
		for name, v := range auth {
			text, ok := v.(string)
			if !ok || name == "username" || name == "email" {
				continue
			}
			res = append(res, text)
			if login, err := base64.StdEncoding.DecodeString(text); name == "auth" && err == nil {
				_, password, _ := strings.Cut(string(login), ":")
				res = append(res, password)
			}
		}
	}
	return res
}

// secretFieldRe finds the fields of the plan that hold a secret itself, by their
// key.
var secretFieldRe = regexp.MustCompile(`(password|passphrase|private_key|secret_key|encryption_key|auth_secret|token)$`)

// planSecrets are the secrets that the plan has in plain text. An encrypted one is
// known when it is decrypted (keepSecret).
func planSecrets(v any) []string {
	var res []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		switch {
		case s == "", s == config.GossipAutoGenerate, strings.HasPrefix(s, crypto.EncryptedPrefix),
			strings.HasPrefix(s, config.GeneratePrefix), strings.HasPrefix(s, config.NKeySeedPrefix), strings.HasPrefix(s, config.NKeyPublicPrefix):
		default:
			res = append(res, s)
		}
	}
	clear := sync.OnceValue(func() map[string]bool { return clearWords(v) })
	var walk func(v reflect.Value, key string)
	walk = func(v reflect.Value, key string) {
		switch v.Kind() {
		case reflect.String:
			if secretFieldRe.MatchString(key) {
				add(v.String())
			}
			if strings.Contains(v.String(), "://") {
				if u, err := url.Parse(v.String()); err == nil && u.User != nil {
					password, _ := u.User.Password()
					add(password)
				}
			}
		case reflect.Pointer, reflect.Interface:
			if !v.IsNil() {
				walk(v.Elem(), key)
			}
		case reflect.Slice, reflect.Array:
			for i := range v.Len() {
				walk(v.Index(i), key)
			}
		case reflect.Map:
			for it := v.MapRange(); it.Next(); {
				// The items of a secret are secrets (of a Variable: below). The environment of a script has
				// names that the user gives.
				if key == "items" || key == "env" && secretNameRe.MatchString(it.Key().String()) {
					add(it.Value().String())
				}
				walk(it.Value(), "")
			}
		case reflect.Struct:
			if b, ok := reflect.TypeAssert[config.BootstrapSecret](v); ok && b.Type == config.SecretTypeVariable {
				for _, item := range b.Items {
					if !harmlessItem(item) && !clear()[item] {
						add(item)
					}
				}
				return
			}
			for i := range v.NumField() {
				if f := v.Type().Field(i); f.IsExported() {
					walk(v.Field(i), yamlKey(f))
				}
			}
		}
	}
	walk(reflect.ValueOf(v), "")
	return res
}

// harmlessItem says whether the value of an item of a Variable is an address or a
// path. A Variable has settings too, and without them the output of a plan has gaps
// everywhere.
func harmlessItem(s string) bool {
	_, errPort := netip.ParseAddrPort(s)
	return errPort == nil || harmlessWord(s) || hostPortRe.MatchString(s) || itemPathRe.MatchString(s)
}

var (
	hostPortRe = regexp.MustCompile(`^[a-z0-9-]+(?:\.[a-z0-9-]+)+:[0-9]{1,5}$`)
	itemPathRe = regexp.MustCompile(`^(?:[A-Za-z]:\\[\w.\\-]*|(?:/[a-z0-9_.-]+){2,}/?)$`)
	clearRe    = regexp.MustCompile(`^[A-Za-z][\w.-]*$`)
)

// clearWords are the words that a plan has in the clear: the values of its settings
// that are no secret by their name. What a user names himself (the keys of a map) can
// be one, so no value of a map is here.
func clearWords(v any) map[string]bool {
	res := map[string]bool{}
	var walk func(v reflect.Value, key string)
	walk = func(v reflect.Value, key string) {
		switch v.Kind() {
		case reflect.String:
			if s := v.String(); clearRe.MatchString(s) && !secretNameRe.MatchString(key) {
				res[s] = true
			}
		case reflect.Pointer:
			if !v.IsNil() {
				walk(v.Elem(), key)
			}
		case reflect.Slice, reflect.Array:
			for i := range v.Len() {
				walk(v.Index(i), key)
			}
		case reflect.Struct:
			for i := range v.NumField() {
				if f := v.Type().Field(i); f.IsExported() {
					walk(v.Field(i), yamlKey(f))
				}
			}
		}
	}
	walk(reflect.ValueOf(v), "")
	return res
}

func yamlKey(f reflect.StructField) string {
	key, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
	return key
}
