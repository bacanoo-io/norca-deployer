// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/backupstore"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

func isRedacted(err error) bool { _, ok := errors.AsType[*redactedError](err); return ok }

// A secret is found in each form that a file, a shell or an API has it in.
func TestRedactor_Encodings(t *testing.T) {
	secret := "pä$${s}\"s'w\\o&rd <1>/+"
	jsonText, _ := json.Marshal(secret)
	var plainJSON strings.Builder
	enc := json.NewEncoder(&plainJSON)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(secret); err != nil {
		t.Fatal(err)
	}
	b64 := base64.StdEncoding
	forms := map[string]string{
		"as it is": secret, "HCL": strconv.Quote(secret), "HCL2": strings.ReplaceAll(secret, "${", "$${"), "JSON": string(jsonText), "JSON without HTML": plainJSON.String(),
		"shell": connector.ShellQuote(secret), "PowerShell": connector.PSQuote(secret), "a query": url.QueryEscape(secret), "a path": url.PathEscape(secret),
		"base64": b64.EncodeToString([]byte(secret)), "base64 for URLs": base64.RawURLEncoding.EncodeToString([]byte(secret)), "hex": hex.EncodeToString([]byte(secret)),
	}
	for _, user := range []string{"a", "ab", "abc", "abcd"} {
		forms["login of "+user] = b64.EncodeToString([]byte(user + ":" + secret + "\n"))
	}
	out := newRedactor([]string{secret})
	for name, form := range forms {
		got := out.text("before " + form + " after")
		if !strings.HasPrefix(got, "before ") || !strings.HasSuffix(got, " after") {
			t.Errorf("%s: %q", name, got)
		}
		got = strings.TrimSuffix(strings.TrimPrefix(got, "before "), " after")
		// The first and the last character of base64 have bits of the neighbours.
		if left := strings.ReplaceAll(got, notShown, ""); len(left) > 10 || !strings.Contains(got, notShown) {
			t.Errorf("%s: %q is left", name, left)
		}
	}
}

// An API can send a request back in its error. A value is in JSON there, or in JSON in JSON, and a
// key has line breaks.
func TestRedact_JSON(t *testing.T) {
	key := "-----BEGIN PRIVATE KEY-----\nMC4CAQAwBQYDK2Vw\nBCIEIFq+<x>&\"y\"\n-----END PRIVATE KEY-----\n"
	const token = `Qz<7wX"1`
	items := map[string]string{"a": key, "c": token}
	body, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	var plain bytes.Buffer
	enc := json.NewEncoder(&plain)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(items); err != nil {
		t.Fatal(err)
	}
	inJSON, err := json.Marshal(map[string]string{"error": "bad request: " + string(body)})
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"as it is": key + token, "JSON": string(body), "JSON of Norca": plain.String(), "in JSON": string(inJSON)} {
		got := withoutValue(withoutValue("HTTP 500 "+text, key), token)
		for _, part := range []string{"MC4C", "BCIE", "PRIVATE", "7wX"} {
			if strings.Contains(got, part) {
				t.Errorf("%s: %q has %q", name, got, part)
			}
		}
		if !strings.HasPrefix(got, "HTTP 500 ") {
			t.Errorf("%s: %q", name, got)
		}
		out, err := redactToken(token, text, errors.New(text))
		if strings.Contains(out+err.Error(), "7wX") {
			t.Errorf("%s: the token is in %q or %q", name, out, err)
		}
	}
	var changed *redactedError
	if _, got := redactToken(token, "", errors.New("other")); errors.As(got, &changed) {
		t.Errorf("an error without the token is another one now: %v", got)
	}
}

func TestRedactor(t *testing.T) {
	const no = notShown
	key := "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBg\nkqhkiG9w0BAQEF\n-----END PRIVATE KEY-----"
	out := newRedactor([]string{"hunter2-long-one", "hunter2-long", "abcd", "ab", "1", "", " spaced-secret \n", key, "eagle"})
	for text, want := range map[string]string{
		"x hunter2-long-one hunter2-long y":    "x " + no + " " + no + " y",
		"abcd, abcde \"abcd\" x_abcd abcd":     no + ", abcde \"" + no + "\" x_abcd " + no,
		"ab 1 a":                               "ab 1 a",
		"spaced-secret":                        no,
		"line kqhkiG9w0BAQEF of a key":         "line " + no + " of a key",
		"-----BEGIN PRIVATE KEY-----":          "-----BEGIN PRIVATE KEY-----" + no,
		"eagle-deployer and eagled":            no + "-deployer and eagled",
		"https://user:pw@host/a":               "https://" + no + "@host/a",
		"https://token@host/a":                 "https://" + no + "@host/a",
		"https://user:p/w@host/a":              "https://" + no + "@host/a",
		"get https://host/a?sig=xyz: 403":      "get https://host/a?" + no + " 403",
		"password=xyz, user=u":                 "password=" + no + ", user=u",
		`{"SecretID": "a-b", "Name":"n"}`:      `{"SecretID": ` + no + `, "Name":"n"}`,
		`export DB_PASSWORD='x y' z`:           `export DB_PASSWORD=` + no + ` z`,
		"consul token: open /a: not found":     "consul token: open /a: not found",
		"Authorization: Bearer xyz":            "Authorization: " + no,
		"AGE-SECRET-KEY-1QQQ":                  no,
		"a\x1b[31mb\u202ec\u009bd\r\ne\tf\xff": `a\x1b[31mb\u202ec\x9bd` + "\ne\tf" + `\xff`,
	} {
		if got := out.text(text); got != want {
			t.Errorf("%q: got %q, want %q", text, got, want)
		}
	}
	if got := out.title("a\nb"); got != `a\x0ab` {
		t.Errorf("title: %q", got)
	}
	err := out.err(fmt.Errorf("hunter2-long: %w", fs.ErrNotExist))
	if err.Error() != no+": file does not exist" || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error %q", err)
	}
	if out.err(nil) != nil || isRedacted(out.err(fs.ErrNotExist)) {
		t.Error("an error without a secret changed")
	}
}

// Every text of the plan whose name sounds like a secret is one that is taken out
// of the output, or is named here.
func TestPlanSecrets_Fields(t *testing.T) {
	notSecret := regexp.MustCompile(`(_file|_path|_paths|_output|_name|_ref)$|^(key|keys|keyring|key_url|kms_key|public_keys|trusted_keys|access_key|host_key_checking|allow_credential_specs|secret|secrets|secret_store)$`)
	sounds := regexp.MustCompile(`(?i)pass|pwd|secret|token|cred|key|auth`)
	seen := map[reflect.Type]bool{}
	var found []string
	var walk func(typ reflect.Type)
	walk = func(typ reflect.Type) {
		switch typ.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Map, reflect.Array:
			walk(typ.Elem())
		case reflect.Struct:
			if seen[typ] {
				return
			}
			seen[typ] = true
			for f := range typ.Fields() {
				key := yamlKey(f)
				kind := f.Type
				for kind.Kind() == reflect.Slice || kind.Kind() == reflect.Pointer {
					kind = kind.Elem()
				}
				if kind.Kind() == reflect.String && sounds.MatchString(key) && !notSecret.MatchString(key) {
					found = append(found, typ.Name()+"."+key)
					if !secretFieldRe.MatchString(key) {
						t.Errorf("%s.%s: add it to secretFieldRe if it can hold a secret, else to this test", typ.Name(), key)
					}
				}
				walk(f.Type)
			}
		}
	}
	walk(reflect.TypeFor[config.DeploymentPlan]())
	if len(found) < 8 || !slices.Contains(found, "ConnectionConfig.ssh_password") {
		t.Errorf("found only %q", found)
	}

	var plan config.DeploymentPlan
	plan.Inventory.Masters = []config.NodeConfig{{Connection: config.ConnectionConfig{SSHPassword: "ssh-pw", BecomePassword: "!enc:v1:aes-gcm:x"}}}
	plan.Scripts = []config.ScriptConfig{{Env: map[string]string{"DB_PASSWORD": "env-pw", "LEVEL": "info"}}}
	plan.Release.DownloadBaseURL = "https://u:url-pw@host/"
	plan.Security.GossipEncryptionKey = config.GossipAutoGenerate
	got := planSecrets(&plan)
	slices.Sort(got)
	if want := []string{"env-pw", "ssh-pw", "url-pw"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestDockerSecrets(t *testing.T) {
	got := dockerSecrets([]byte(`{"auths": {"r": {"auth": "` + base64.StdEncoding.EncodeToString([]byte("user:the-pw")) + `", "username": "u", "password": "pw2", "identitytoken": "tok"}}}`))
	slices.Sort(got)
	if want := []string{base64.StdEncoding.EncodeToString([]byte("user:the-pw")), "pw2", "the-pw", "tok"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A text about the plan has the names in it, and none of its secrets.
func TestRunner_HideSecrets(t *testing.T) {
	var plan config.DeploymentPlan
	plan.Inventory.Masters = []config.NodeConfig{{Connection: config.ConnectionConfig{SSHPassword: "hunter2-ssh"}}}
	plan.Release.DownloadBaseURL = "https://u:hunter2-url@host/"
	plan.Security.GossipEncryptionKey = "line-one\nx3"
	const text = "line-one\nx3\nGossip Encrypt:  true\n  - web: https://u:hunter2-url@host/a [password, user]\n  - s1 hunter2-ssh\n"
	const want = notShown + "\nGossip Encrypt:  true\n  - web: https://" + notShown + "@host/a [password, user]\n  - s1 " + notShown + "\n"
	if got := NewRunner(&plan, nil).HideSecrets()(text); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A plan can have a login for each of its nodes, and one text about them all. The time
// must not be that of all logins times all nodes. The limit is far above the tenths of a second
// that it takes, for a slow machine and the race detector.
func TestRunner_HideSecretsOfManyNodes(t *testing.T) {
	for _, tt := range []struct {
		name     string
		password func(i int) string
	}{
		{"one login", func(int) string { return "hunter2-login" }},
		{"a login for each node", func(i int) string { return fmt.Sprintf("Pw%08dxyz", i*7919) }},
		{"a short login for each node", func(i int) string { return fmt.Sprintf("x%05dy", i) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const nodes = 10000
			var plan config.DeploymentPlan
			var text, want strings.Builder
			for i := range nodes {
				plan.Inventory.Clients = append(plan.Inventory.Clients, config.NodeConfig{Connection: config.ConnectionConfig{SSHPassword: tt.password(i)}})
				fmt.Fprintf(&text, "  - client-%05d (10.1.%d.%d) 100%% GPU, a%%2Fb\n", i, i/250, i%250)
				fmt.Fprintf(&want, "  - client-%05d (10.1.%d.%d) 100%% GPU, a%%2Fb\n", i, i/250, i%250)
			}
			fmt.Fprintf(&text, "last %s %s\n", tt.password(nodes-1), "%"+fmt.Sprintf("%X", tt.password(0)[0])+tt.password(0)[1:])
			fmt.Fprintf(&want, "last %s %s\n", notShown, notShown)
			start := time.Now()
			hide := NewRunner(&plan, nil).HideSecrets()
			got := hide(text.String())
			if d := time.Since(start); d > 30*time.Second {
				t.Errorf("it took %s", d)
			}
			if got != want.String() {
				t.Errorf("the end is %q", got[max(0, len(got)-100):])
			}
		})
	}
}

// A secret counts once, however often the plan has it.
func TestNewRedactor_Once(t *testing.T) {
	r := newRedactor([]string{"abcde", "hunter2-login", " abcde", "hunter2-login", "abcde\n", "a+b/c", "a+b/c"})
	if r.words.count != 2 || r.escaped.count != 3 {
		t.Errorf("words %v, with escapes %v", r.words.forms, r.escaped.forms)
	}
}

// The login of a backup store that a run decrypted, or read from a file, is hidden in each text.
func TestRedactor_BackupStores(t *testing.T) {
	r := NewRunner(&config.DeploymentPlan{}, nil)
	r.backupStores = backupStores{{name: "a", login: &loginOfKeys}, {name: "b"}, {name: "c", login: &loginOfFile}}
	for _, login := range []backupstore.Login{loginOfKeys, loginOfFile} {
		for _, v := range login.Values() {
			for name, out := range map[string]*redactor{"a run": r.redactor(), "the API": (&clusterRead{Runner: r}).api("x").(rightAPI).out()} {
				if got := out.text("it says " + v + " here"); got != "it says "+notShown+" here" {
					t.Errorf("%s: a value of a login is shown", name)
				}
			}
		}
	}
}

// The name of a login is hidden where it stands alone. As a part of another name it stays, because
// the text would be useless.
func TestRedactor_Names(t *testing.T) {
	out := newRedactor([]string{"hunter2-long-one"}, "norca-backup", "ab", "")
	const text = `norca-backup may not use the bucket "norca-backups" with hunter2-long-one, ab`
	if got, want := out.text(text), notShown+` may not use the bucket "norca-backups" with `+notShown+", ab"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
