// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/base64"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Forms of a secret that nobody has to know to find them, and texts that look like
// one and have to stay readable.
func TestRedactor_Forms(t *testing.T) {
	const no = notShown
	out := newRedactor(nil)
	for text, want := range map[string]string{
		// The names of a password.
		"DB_PWD=x1 b":                         "DB_PWD=" + no + " b",
		"PASS=x1 b":                           "PASS=" + no + " b",
		"password: x1, b":                     "password: " + no + ", b",
		"password:x1":                         "password:" + no,
		"db_passwd: 'a b' c":                  "db_passwd: " + no + " c",
		"the password: hunter":                "the password: " + no,
		"password: Hunter! is wrong":          "password: " + no + " is wrong",
		"token: a1: password: b2":             "token: " + no + " password: " + no,
		"wrong password: permission denied":   "wrong password: permission denied",
		"consul token: HTTP 403: denied":      "consul token: HTTP 403: denied",
		"consul token: open /a: no such file": "consul token: open /a: no such file",

		// A flag.
		"norca --password x1 -v":      "norca --password " + no + " -v",
		"norca -token x1 -v":          "norca -token " + no + " -v",
		"norca --db-password=x1 -v":   "norca --db-password=" + no + " -v",
		"use --secret-key-file or -k": "use --secret-key-file or -k",
		"--secret-key-file a1.key":    "--secret-key-file a1.key",
		"--password --verbose":        "--password --verbose",
		"--password hunter":           "--password " + no,

		// The headers of a request.
		"Bearer eyJh.x-1 b":              "Bearer " + no + " b",
		"a bearer token is missing":      "a bearer token is missing",
		"X-Norca-Token: x y\nb":          "X-Norca-Token: " + no + "\nb",
		`"X-Norca-Token": ["x"], "b": 1`: `"X-Norca-Token": ` + no,

		// The login of a URL.
		"get https://u:a@b@host/x: 1":                          "get https://" + no + "@host/x: 1",
		"https://u:a/b?c#d@host/x":                             "https://" + no + "@host/x",
		"https://u:a@host/norca/mod@v1.0.0/x":                  "https://" + no + "@host/norca/mod@v1.0.0/x",
		"https://mirror.example:8080/norca/mod@v1.0.0/x: 1":    "https://mirror.example:8080/norca/mod@v1.0.0/x: 1",
		"https://mirror.example/norca/mod@v1.0.0/x: 1":         "https://mirror.example/norca/mod@v1.0.0/x: 1",
		"https://[::1]:8080/norca/mod@v1.0.0/x":                "https://[::1]:8080/norca/mod@v1.0.0/x",
		`"https://a.example/x", "user@b.example" https://b:80`: `"https://a.example/x", "user@b.example" https://b:80`,
	} {
		if got := out.text(text); got != want {
			t.Errorf("%q\n got %q\nwant %q", text, got, want)
		}
	}
}

// An address and a mail can have a secret in any mix of escapes, and base64 comes
// in lines.
func TestRedactor_MixedForms(t *testing.T) {
	secret := "s3 cr/et+k=y~long and longer than one line of a mail is, with many a word in it"
	out := newRedactor([]string{secret, "a b/c"})
	b64 := base64.StdEncoding.EncodeToString([]byte("user:" + secret))
	for name, text := range map[string]string{
		"capitals":           "s3%20cr%2Fet%2Bk%3Dy~long%20and%20longer%20than%20one%20line%20of%20a%20mail%20is%2C%20with%20many%20a%20word%20in%20it",
		"small letters":      strings.ReplaceAll(strings.ReplaceAll(secret, "/", "%2f"), " ", "%20"),
		"a plus for a space": strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(secret, "+", "%2b"), "/", "%2f"), " ", "+"),
		"only some":          strings.Replace(secret, "/", "%2F", 1),
		"more than needed":   strings.Replace(secret, "s3", "%733", 1),
		"a short one":        "a+b%2fc",
		"base64 in lines":    b64[:76] + "\n" + b64[76:],
		"base64 in a YAML":   b64[:40] + "\r\n    " + b64[40:80] + "\r\n    " + b64[80:],
	} {
		if got := out.text("x " + text + " y"); got != "x "+notShown+" y" {
			t.Errorf("%s: %q", name, got)
		}
	}
	const other = "x aGVsbG8gd29ybGQsIGhlbGxvIHdvcmxk\naGVsbG8gd29ybGQsIGhlbGxvIHdvcmxk 100% y"
	if got := out.text(other); got != other {
		t.Errorf("another text: %q", got)
	}
}

// A word that is in every text is no secret, whatever the name of its setting says.
func TestRedactor_NoSecrets(t *testing.T) {
	plan := &config.DeploymentPlan{Scripts: []config.ScriptConfig{{Env: map[string]string{
		"AUTH_ENABLED": "true", "KEY_TYPE": "norca", "KEY_BITS": "4096", "TOKEN_TTL": "3600", "KEY_TTL": "720h", "AUTH_MODE": "Disabled",
		"DB_PASSWORD": "opal", "API_TOKEN": "4938172",
	}}}}
	r := &Runner{plan: plan, reading: &reading{}}
	r.reading.keepSecret("false", "3600", "required", "beryl")
	out := r.redactor()
	const text = "true false norca 4096 3600 720h disabled Disabled required 74727565"
	if got := out.text(text); got != text {
		t.Errorf("got %q", got)
	}
	if got := out.text("opal 4938172 beryl"); got != notShown+" "+notShown+" "+notShown {
		t.Errorf("the secrets: %q", got)
	}
}

// The path of a file says which file it is, also when a part of it is a short
// secret.
func TestPlanChange_PathOfAFile(t *testing.T) {
	r := &Runner{plan: loadPlan(t, agreePlan(machinePlan(officialRelease, joinMachine)))}
	node := &r.plan.Inventory.Masters[0]
	tg := &target{node: node}
	out := newRedactor([]string{"opal", "opal-long-secret"})
	for _, tt := range []struct {
		kind                 connector.ChangeKind
		what, on, want, onOK string
	}{
		{connector.ChangeCreate, "/etc/opal/a.pem", "/etc/opal/b", "/etc/opal/a.pem", "/etc/opal/b"},
		{connector.ChangeDelete, `C:\opal dir\password=a1\` + "\x1b", "", `C:\opal dir\password=a1\\x1b`, ""},
		{connector.ChangeMode, "/etc/opal-long-secret/a", "", "/etc/" + notShown + "/a", ""},
		{connector.ChangeRun, "opal /etc/opal", "script opal", notShown + " /etc/" + notShown, "script " + notShown},
		{connector.ChangeRun, "/bin/x --password a1", "", "/bin/x --password " + notShown, ""},
	} {
		got := r.planChange(tg, connector.NodeChange{Kind: tt.kind, What: tt.what, DependsOn: tt.on}, out)
		if got.What != tt.want || got.DependsOn != tt.onOK {
			t.Errorf("%s: %q, depends on %q", tt.what, got.What, got.DependsOn)
		}
	}
}

// Whatever is in a secret of the plan is one, also under a name that says nothing.
func TestPlanSecrets_BootstrapItems(t *testing.T) {
	plan := &config.DeploymentPlan{Secrets: &config.SecretsConfig{}}
	plan.Secrets.Bootstrap = []config.BootstrapSecret{{Path: "db", Items: map[string]string{"dsn": "app:opal@db", "user": "beryl", "tls": "true"}}}
	got := planSecrets(plan)
	slices.Sort(got)
	if want := []string{"app:opal@db", "beryl", "true"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
