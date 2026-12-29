// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand/v2"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A known secret goes whole, whatever stands beside it, below it or in it.
func TestRedactor_KnownSecretsFirst(t *testing.T) {
	const no = notShown
	file := "norcaops1\nS3cr3t!Passw0rd#2028"
	out := newRedactor([]string{"operator2027", "S3cr3t!Passw0rd#2027", file, "over-lap-one", "one-and-more", "p%41ss/word1", "ab1\ncd2\nef3", "crlf-1\r\ncrlf-2", "bob-secret", "9!ULTRA&%8", "plus+minus", "K9V6\n    RP"})
	for text, want := range map[string]string{
		"operator2027\nS3cr3t!Passw0rd#2027":            no + "\n" + no,
		"invalid value " + file + " for login":          "invalid value " + no + " for login",
		"a:\n  norcaops1\n  S3cr3t!Passw0rd#2028\nb: c": "a:\n  " + no + "\nb: c",
		"x over-lap-one-and-more y":                     "x " + no + " y",
		"ab1\r\n  cd2\r\n  ef3 y":                       no + " y",
		"x\nK9V6\n  RP\ny K9V6RP":                       "x\n" + no + "\ny K9V6RP",
		"100% plus minus, plus%2bminus":                 "100% plus minus, " + no,
		"9!ULTRA&%89%21ULTRA&%25%38 y":                  no + no + " y",
		"crlf-1\ncrlf-2 y":                              no + " y",
		"get p%41ss%2Fword1 y":                          "get " + no + " y",
		"get p%2541ss%2Fword1 y":                        "get " + no + " y",
		"curl -u bob:bob-secret https://a":              "curl -u " + no + " https://a",
		"password=bob-secret-and-more, x":               "password=" + no + ", x",
		"operator2027 " + no + " S3cr3t!Passw0rd#2027":  no + " " + no + " " + no,
	} {
		if got := out.text(text); got != want {
			t.Errorf("%q\n got %q\nwant %q", text, got, want)
		}
	}
	r := &Runner{plan: &config.DeploymentPlan{}, gossipKey: "over-lap-one", consulToken: "one-and-more"}
	if got := r.HideSecrets()("x over-lap-one-and-more\ny over-\nlap-one"); got != "x "+no+"\ny "+no {
		t.Errorf("HideSecrets: %q", got)
	}
	if got := out.path("/etc/over-lap-one-and-more/x"); got != "/etc/"+no+"/x" {
		t.Errorf("path: %q", got)
	}
}

// The lines of a file go through as one text, on each side of the difference: a secret can
// go over the end of a line, and one line of it can stay.
func TestShownDiff_SecretOverLines(t *testing.T) {
	const secret = "S3cr3t!Passw0rd#2027"
	b64 := base64.StdEncoding.EncodeToString([]byte(secret))
	diff := []DiffLine{
		{lineStays, "key: |"}, {lineStays, "  " + b64[:10]}, {lineGoes, "  " + b64[10:20]}, {lineGoes, "  " + b64[20:]}, {lineComes, "  AAAA"},
		{lineComes, "9!ULTRA&%89%21ULTRA&%25%38"}, {lineComes, "a: pw12"}, {lineComes, "c: over-"}, {lineStays, "  lap-one d"},
	}
	want := []DiffLine{
		{lineStays, "key: |"}, {lineStays, "  " + notShown}, {lineGoes, "  " + notShown}, {lineGoes, "  " + notShown}, {lineComes, "  AAAA"},
		{lineComes, notShown + notShown}, {lineComes, "a: " + notShown}, {lineComes, "c: " + notShown}, {lineStays, "  " + notShown + " d"},
	}
	if got := shownDiff(diff, newRedactor([]string{secret, "over-lap-one", "pw12", "9!ULTRA&%8"}), 0); !slices.Equal(got.lines, want) || !got.hidden {
		t.Errorf("got %q\nwant %q", got.lines, want)
	}
}

// After the name of a password a word of two parts is a value, unless Windows has a
// function of that name, and a flag has no sentence.
func TestRedactor_NoSentence(t *testing.T) {
	const no = notShown
	sameTexts(t, map[string]string{
		"password: SecretHunter and more":   "password: " + no + " and more",
		"--password HunterSecret --user b":  "--password " + no + " --user b",
		"--password hunter and more":        "--password " + no + " and more",
		"Bearer OpenHunter is bad":          "Bearer " + no + " is bad",
		"token: CreateFile a: Access is no": "token: CreateFile a: Access is no",
		"token: FindFirstFile a: not found": "token: FindFirstFile a: not found",
		"password: permission denied":       "password: permission denied",
	})
}

// A URL in a Variable gives its password, also when it is only a word in the text.
func TestPlanSecrets_URLOfAVariable(t *testing.T) {
	p := &config.DeploymentPlan{Secrets: &config.SecretsConfig{Bootstrap: []config.BootstrapSecret{
		{Type: config.SecretTypeVariable, Path: "a", Items: map[string]string{"dsn": "postgres://app:hunter2xy@db:5432/x"}},
	}}}
	if got, want := newRedactor(planSecrets(p)).text("login failed for app with hunter2xy"), "login failed for app with "+notShown; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

var (
	redactTexts = flag.Int("redact-texts", 400, "how many made-up texts TestRedactor_MadeUpTexts tries")
	redactSeed  = flag.Uint64("redact-seed", 27, "the seed of the made-up texts")
)

// secretMaker makes texts with known secrets in them.
type secretMaker struct {
	*rand.Rand
}

func (m secretMaker) of(letters string, n int) string {
	runes := []rune(letters)
	var b strings.Builder
	for range n {
		b.WriteRune(runes[m.IntN(len(runes))])
	}
	return b.String()
}

func (m secretMaker) one(of ...string) string { return of[m.IntN(len(of))] }

// The characters of the secrets are not those of the text around them, so that what is
// left of one can be seen: they are capitals and digits from 5 on.
const (
	secretLetters = "GHJKLMNPQRSTUVWXYZ"
	secretMixed   = secretLetters + "56789"
	secretOdd     = secretMixed + "%+/=&!#$'\"\\ {<>é"
)

// secret begins and ends with no space, as the redactor takes that off.
func (m secretMaker) secret() string {
	return m.of(secretMixed, 1) + m.anySecret() + m.of(secretMixed, 1)
}

func (m secretMaker) anySecret() string {
	n := 6 + m.IntN(20)
	switch m.IntN(8) {
	case 0:
		return m.of(secretLetters, n)
	case 1:
		return m.of(secretMixed, n)
	case 2: // several lines, also short ones
		lines := make([]string, 2+m.IntN(4))
		for i := range lines {
			lines[i] = m.of(m.one(secretMixed, secretOdd), 3+m.IntN(14))
		}
		return strings.Join(lines, m.one("\n", "\r\n", "\n  "))
	case 3:
		return "https://u:" + m.of(secretMixed, n) + "@h/" + m.of(secretMixed, 3)
	case 4:
		return base64.StdEncoding.EncodeToString([]byte(m.of(secretOdd, n)))
	case 5: // an escape of its own
		return m.of(secretMixed, 4) + "%" + m.one("41", "2F", "25", "zz") + m.of(secretMixed, 5)
	default:
		return m.of(secretOdd, n)
	}
}

// form is a secret as a file, a shell, an address or an API has it.
func (m secretMaker) form(s string) string {
	b64 := func(s string) string {
		return m.one(base64.StdEncoding.EncodeToString([]byte(s)), base64.RawURLEncoding.EncodeToString([]byte(s)))
	}
	wrap := func(s string) string {
		br, width := m.one("\n", "\r\n", "\n    ", "\r\n\t"), 1+m.IntN(40)
		var b strings.Builder
		for len(s) > width {
			b.WriteString(s[:width] + br)
			s = s[width:]
		}
		return b.String() + s
	}
	switch m.IntN(16) {
	case 0:
		return strconv.Quote(s)
	case 1:
		text, _ := json.Marshal(s)
		return string(text)
	case 2:
		return strings.ReplaceAll(s, "${", "$${")
	case 3:
		return connector.ShellQuote(s)
	case 4:
		return connector.PSQuote(s)
	case 5:
		return m.one(url.QueryEscape(s), url.PathEscape(s))
	case 6: // any of its characters escaped
		var b strings.Builder
		for i := range len(s) {
			if c := s[i]; c == '%' || c == '+' || c >= 0x80 || m.IntN(4) == 0 {
				fmt.Fprintf(&b, m.one("%%%02x", "%%%02X"), c)
				continue
			}
			b.WriteByte(s[i])
		}
		return b.String()
	case 7:
		return m.one(hex.EncodeToString([]byte(s)), strings.ToUpper(hex.EncodeToString([]byte(s))))
	case 8:
		return b64(m.of("abcd:", m.IntN(5)) + s + m.of("abc", m.IntN(4)))
	case 9, 10:
		return wrap(b64(m.of("abcd:", m.IntN(5)) + s))
	case 11:
		return strings.ReplaceAll(strings.ReplaceAll(s, "\r", ""), "\n", m.one("\r\n", "\n    ", "\n\t"))
	}
	return s
}

// around is a form that a pattern of the redactor looks for, with a secret in it.
func (m secretMaker) around(s string) string {
	return strings.Replace(m.one("@@", "@@", "@@", " @@ ", "password=@@", "token: @@", `"api_key": "@@"`, "--secret @@ -v", "Bearer @@", "https://bob:@@@a.b/c",
		"https://a.b/c?x=@@&y=1", "bob:@@@tcp(a:1)", "-u bob:@@", "<password>@@</password>", "machine a login b password @@", "a://b,c://@@@d",
		"-----BEGIN PRIVATE KEY-----\n@@\n-----END PRIVATE KEY-----", "X-Norca-Token: @@", "100% @@", "%41@@%2f", "@@+", "open @@: no", "ab_@@", "@@ab"), "@@", s, 1)
}

// left finds a piece of a secret with eight characters in what a redactor left.
func left(got string, secrets []string) string {
	seen := []string{got, strings.Join(strings.Fields(got), "")}
	if text, _ := url.PathUnescape(got); text != "" {
		seen = append(seen, text)
	}
	for _, s := range secrets {
		b64 := base64.RawStdEncoding.EncodeToString([]byte(s))
		for _, form := range []struct {
			text string
			n    int // so many characters are eight of the secret, or more
		}{
			{s, minSecretPart}, {hex.EncodeToString([]byte(s)), 2 * minSecretPart},
			{b64, 14}, {strings.NewReplacer("+", "-", "/", "_").Replace(b64), 14},
		} {
			runes := []rune(form.text)
			for i := 0; i+form.n <= len(runes); i++ {
				piece := string(runes[i : i+form.n])
				if strings.Contains(piece, "http") || strings.Contains("https://u:", piece) { // of a URL only the password is one
					continue
				}
				for _, text := range seen {
					if strings.Contains(text, piece) {
						return piece
					}
				}
			}
		}
	}
	return ""
}

// No known secret and no piece of one stays in a text that has it in any form, between the
// forms that the patterns look for. For a longer run: -redact-texts=1000000 -redact-seed=1.
func TestRedactor_MadeUpTexts(t *testing.T) {
	m := secretMaker{rand.New(rand.NewPCG(20, *redactSeed))}
	for n := range *redactTexts {
		secrets := make([]string, 1+m.IntN(4))
		for i := range secrets {
			secrets[i] = m.secret()
			if i == 0 {
				continue
			}
			switch before := []rune(secrets[i-1]); m.IntN(6) {
			case 0: // one inside the other
				secrets[i] = m.of(secretMixed, 1+m.IntN(5)) + secrets[i-1] + m.of(secretMixed, m.IntN(5))
			case 1: // one that begins with the end of the other
				secrets[i] = strings.TrimSpace(string(before[len(before)-1-m.IntN(6):])) + m.of(secretMixed, 8)
			}
		}
		var b strings.Builder
		for range 1 + m.IntN(5) {
			b.WriteString(m.one("", "", " ", "\n", "\r\n", "\n  ", ", ", "ab: ", "x\n", "error 100% of it\n", "a%2fb ", "https://a.b/x,", "'", `"`))
			s := secrets[m.IntN(len(secrets))]
			if m.IntN(8) == 0 { // two over each other
				if rest, ok := strings.CutPrefix(secrets[len(secrets)-1], s[len(s)-1:]); ok {
					s += rest
				}
			}
			b.WriteString(m.around(m.form(s)))
		}
		text := b.String()
		out := newRedactor(secrets)
		var diff []DiffLine
		for line := range strings.SplitSeq(text, "\n") {
			diff = append(diff, DiffLine{m.one(lineStays, lineComes), line})
		}
		var file strings.Builder
		for _, l := range shownDiff(diff, out, 0).lines {
			file.WriteString(l.Text + "\n")
		}
		r := &Runner{plan: &config.DeploymentPlan{}, reading: &reading{secrets: secrets}}
		for name, got := range map[string]string{"text": out.text(text), "line": out.line(text), "file": file.String(), "HideSecrets": r.HideSecrets()(text)} {
			if piece := left(got, secrets); piece != "" {
				t.Fatalf("text %d, %s: %q is left of the secrets %q\n in %q\nout %q", n, name, piece, secrets, text, got)
			}
		}
	}
}
