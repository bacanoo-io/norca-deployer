// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/base64"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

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
		"base64, more after": b64[:76] + "\n" + base64.StdEncoding.EncodeToString([]byte("user:" + secret + ":and more"))[76:],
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

// Each URL of a line is looked at by itself, whatever is between two of them.
func TestRedactor_SeveralURLs(t *testing.T) {
	const no = notShown
	out := newRedactor(nil)
	for _, sep := range []string{",", `"`, `","`, "'", ";", "|", "", " ", "/", "\t"} {
		for _, tt := range [][2]string{
			{"https://a.example/x" + sep + "https://u:hunter2@b.example/y", "https://a.example/x" + sep + "https://" + no + "@b.example/y"},
			{"https://a.example" + sep + "https://u:hunter2@b.example", "https://a.example" + sep + "https://" + no + "@b.example"},
			{"https://a.example/x" + sep + "http://b.example/y" + sep + "https://u:hunter2@c.example/z", "https://a.example/x" + sep + "http://b.example/y" + sep + "https://" + no + "@c.example/z"},
			{"https://u:hunter1@a.example/x" + sep + "http://b.example/y" + sep + "https://u:hunter2@c.example/z", "https://" + no + "@a.example/x" + sep + "http://b.example/y" + sep + "https://" + no + "@c.example/z"},
			{"https://u:hunter1@a.example/x" + sep + "http://token@b.example/y" + sep + "https://u:hunt:er2@c.example", "https://" + no + "@a.example/x" + sep + "http://" + no + "@b.example/y" + sep + "https://" + no + "@c.example"},
		} {
			for name, got := range map[string]string{"line": out.line(tt[0]), "text": out.text(tt[0])} {
				if got != tt[1] {
					t.Errorf("%s of %q\n got %q\nwant %q", name, tt[0], got, tt[1])
				}
			}
		}
	}
	for text, want := range map[string]string{
		`["https://a.example/x","https://u:hunter2@b.example/y",`:             `["https://a.example/x","https://` + no + `@b.example/y",`,
		`{"mirrors":["https://a.example/x","https://u:hunter2@b.example/y"]}`: `{"mirrors":["https://a.example/x","https://` + no + `@b.example/y"]}`,
		"https://u:hunter2@b.example/y?sig=hunter3":                           "https://" + no + "@b.example/y?" + no,
		"https://a.example/x,https://u:hunter2@b.example/y?sig=hunter3":       "https://a.example/x,https://" + no + "@b.example/y?" + no,
		"https://a.example/x?sig=hunter3|https://b.example/y@v1.0.0/x":        "https://a.example/x?" + no,
		"http://10.0.0.1:4646,http://10.0.0.2:4646":                           "http://10.0.0.1:4646,http://10.0.0.2:4646",
		"https://a.example/x?a=<not shown>&sig=hunter3 b":                     "https://a.example/x?" + no + " b",
		"https://a:8080/m@v1/x;https://b:8080/n@v1/x":                         "https://a:8080/m@v1/x;https://b:8080/n@v1/x",
		// Nobody can say where this password ends, so more is hidden than has to be.
		"https://a:8080,https://u:hunter2@b.example": "https://" + no + "@b.example",
		"https://u:a/b,https://c@d/x":                "https://" + no + "@d/x",
	} {
		if got := out.text(text); got != want {
			t.Errorf("%q\n got %q\nwant %q", text, got, want)
		}
	}
}

// The whole way: the second URL of a list in the norca.hcl of a node.
func TestPlanChange_LoginOfTheSecondURL(t *testing.T) {
	const line = "server {\n  server_join {\n    retry_join = [\"https://a.example/x\",\"%s\"]\n  }\n}\n"
	got := changeOf(t, norcaHCL, strings.ReplaceAll(line, "%s", "https://u:hunter2@b.example/y"), strings.ReplaceAll(line, "%s", "https://c.example/y"))
	if text := fmt.Sprint(got); strings.Contains(text, "hunter2") || !strings.Contains(text, "https://"+notShown+"@b.example/y") || !got.Secret {
		t.Errorf("got %+v", got)
	}
}

// sameTexts compares what a redactor without a known secret leaves of texts.
func sameTexts(t *testing.T, texts map[string]string) {
	t.Helper()
	out := newRedactor(nil)
	for text, want := range texts {
		if got := out.text(text); got != want {
			t.Errorf("%q\n got %q\nwant %q", text, got, want)
		}
	}
}

// After the name of a secret and a colon an error goes on with the name of its file, a
// status, a count or a function of the system. The reader needs them.
func TestRedactor_NoValueAfterAColon(t *testing.T) {
	const no = notShown
	same := []string{
		"secret: /etc/norca/tls/server-key.pem: permission denied",
		"the management token: .norca-deployer/token: is a directory",
		"docker credentials: /root/.docker/config.json: no such file",
		`gossip secret: C:\Program Files\norca\key.pem: Access is denied.`,
		"token: ../ca/key.pem is empty",
		"the token: /etc/norca/token",
		"ACL token: 403 Permission denied",
		"secrets: 3 to write",
		"token: 404",
		"item api_token: GetFileAttributesEx C:\\gone: The system cannot find the file specified.",
	}
	texts := map[string]string{
		// These are values.
		"password: /aB3dEf9hXk2":          "password: " + no,
		"password: /aB3dEf9h/Xk2+a":       "password: " + no,
		"password: aB3d/Ef9h":             "password: " + no,
		"password: /hunter2":              "password: " + no,
		"password: 4711":                  "password: " + no,
		"password: 471x":                  "password: " + no,
		"password: HunterTwoXyz":          "password: " + no,
		"password: /etc/x1=a and so on":   "password: " + no + " and so on",
		"DB_PASSWORD=/etc/norca/key: bad": "DB_PASSWORD=" + no + " bad",
		`"password": "/etc/norca/key", 1`: `"password": ` + no + ", 1",
		"--password 471 b":                "--password " + no + " b",
		"Authorization: Bearer 471":       "Authorization: " + no,
		"token: 403: password: hunter2 b": "token: 403: password: " + no + " b",
	}
	for _, text := range same {
		texts[text] = text
	}
	sameTexts(t, texts)
}

// A login whose password begins with a secret that the run knows goes whole.
func TestRedactor_KnownSecretInALogin(t *testing.T) {
	out := newRedactor([]string{"aB3dEf9hXk2"})
	got, want := out.text("fetch https://bob:aB3dEf9hXk2rest@host/x failed"), "fetch https://"+notShown+"@host/x failed"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// More forms in which a message has a secret that nobody knows.
func TestRedactor_MoreForms(t *testing.T) {
	const no = notShown
	sameTexts(t, map[string]string{
		// The address of a database.
		"dial app:hunter2@tcp(db:3306)/x: refused": "dial " + no + "@tcp(db:3306)/x: refused",
		`dsn "app:hu@nt/er2@unix(/run/db.sock)/x"`: `dsn "` + no + `@unix(/run/db.sock)/x"`,
		"dsn=app:hunter2@tcp(db)":                  "dsn=" + no + "@tcp(db)",
		"mail to ops@tcp(1)":                       "mail to ops@tcp(1)",

		// The login of a program.
		"curl -u admin:hunter2 https://a": "curl -u " + no + " https://a",
		"curl --user 'admin:hunt er2' x":  "curl --user " + no + " x",
		"curl --user=admin:hunter2 x":     "curl --user=" + no + " x",
		"curl -uadmin:hunter2 x":          "curl -u" + no + " x",
		"curl --proxy-user admin:hunter2": "curl --proxy-user " + no,
		"docker run -u 1000:1000 x":       "docker run -u 1000:1000 x",
		"journalctl -u norca: no entries": "journalctl -u norca: no entries",
		"apt -u https://a.example/x":      "apt -u https://a.example/x",
		"sudo -u root cat a:b":            "sudo -u root cat a:b",

		// JSON that somebody cut, and XML.
		`{"password":"hunter2`:                      `{"password":` + no,
		`{"a": 1, "token": "hunter2 and mo` + "\nb": `{"a": 1, "token": ` + no + "\nb",
		`password: 'hunter2`:                        `password: ` + no,
		"<password>hunter2</password> b":            "<password>" + no + "</password> b",
		`<a><Api-Key kind="b">hunt er2</Api-Key>`:   `<a><Api-Key kind="b">` + no + "</Api-Key>",
		"norca login <token> and then <b>":          "norca login <token> and then <b>",
		"<password></password>":                     "<password></password>",

		// The file .netrc.
		"machine a.example login ops password hunter2":          "machine a.example login ops password " + no,
		"machine a.example\n  login ops\n  password hunter2\nb": "machine a.example\n  login ops\n  password " + no + "\nb",
		"the password hunter is wrong":                          "the password hunter is wrong",
		"login failed, password wrong":                          "login failed, password wrong",
	})
}

// Base64 whose first or last line is short.
func TestRedactor_Base64ShortLines(t *testing.T) {
	const secret = "a-secret-of-some-length-0123456789"
	out := newRedactor([]string{secret})
	b64 := base64.StdEncoding.EncodeToString([]byte("user:" + secret))
	for first := 1; first < len(b64); first++ {
		for _, br := range []string{"\n", "\r\n", "\n  "} {
			if got := out.text("x: " + b64[:first] + br + b64[first:] + "\nthe end"); strings.Contains(got, b64[first:]) && first < len(b64)/2 || strings.Contains(got, b64[:first]) && first > len(b64)/2 {
				t.Errorf("the first line has %d characters: %q", first, got)
			}
		}
	}
	const words = "error\nnorca\nis\nnot there"
	if got := out.text(words); got != words {
		t.Errorf("got %q", got)
	}
}

// A Variable has settings beside secrets. What says nothing there, or stands in the
// clear elsewhere in the plan, does not go from every other line. In a secret all is
// secret.
func TestPlanSecrets_ItemsOfAVariable(t *testing.T) {
	items := map[string]string{
		"config_dir": "/etc/norca", "windows": `C:\norca\Data`, "consul": "10.0.0.1:4647", "ip": "fd00::1", "net": "10.0.0.0/8", "host": "db.example:5432",
		"engine": "docker", "node": "opal-1",
		"password": "beryl", "dsn": "app:garnet@db", "url": "https://a.example/hook/x1", "odd": "/aB3dEf9h", "elsewhere": "topaz", "short": "onyx:1",
	}
	plan := func(kind string) *config.DeploymentPlan {
		p := &config.DeploymentPlan{Secrets: &config.SecretsConfig{Bootstrap: []config.BootstrapSecret{
			{Type: kind, Path: "a", Items: items},
			{Type: config.SecretTypeVariable, Path: "topaz/b", Items: map[string]string{"x": "beryl"}},
		}}}
		p.Inventory.Masters = []config.NodeConfig{{Hostname: "opal-1"}}
		p.Inventory.Clients = []config.NodeConfig{{ClientSettings: &config.ClientSettings{Drivers: []string{"docker"}}}}
		p.Scripts = []config.ScriptConfig{{Env: map[string]string{"A": "topaz", "API_TOKEN": "beryl"}}}
		return p
	}
	sorted := func(p *config.DeploymentPlan) []string {
		got := planSecrets(p)
		slices.Sort(got)
		return slices.Compact(got)
	}
	want := []string{"/aB3dEf9h", "app:garnet@db", "beryl", "https://a.example/hook/x1", "onyx:1", "topaz"}
	if got := sorted(plan(config.SecretTypeVariable)); !slices.Equal(got, want) {
		t.Errorf("a Variable\n got %q\nwant %q", got, want)
	}
	all := slices.Sorted(maps.Values(items))
	for _, kind := range []string{config.SecretTypeSecret, ""} {
		if got := sorted(plan(kind)); !slices.Equal(got, all) {
			t.Errorf("a secret\n got %q\nwant %q", got, all)
		}
	}
}

// A long text with escapes and a plan with many secrets cost no more than reading it,
// and neither do many URLs without a space between them. This asks line, which looks for
// the secrets: the expressions of a message in text cost a multiple of it, always the same
// for each character, and are slow under the race detector.
func TestRedactor_ManySecrets(t *testing.T) {
	secrets := make([]string, 400)
	for i := range secrets {
		secrets[i] = fmt.Sprintf("s3cret %03d/of+the=plan and more", i)
	}
	out := newRedactor(secrets)
	text := strings.Repeat("50% of it, a%20b%2Fc ", 25<<10)
	start := time.Now()
	got := out.line(text + "s3cret%20399%2fof%2Bthe=plan+and%20more" + text)
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("%d kB took %s", len(text)>>9, d)
	}
	if got != text+notShown+text {
		t.Errorf("%d characters of %d", len(got), 2*len(text)+len(notShown))
	}
	start = time.Now()
	out.line(strings.Repeat("a://b,", 15<<10) + "@")
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("many URLs took %s", d)
	}
}
