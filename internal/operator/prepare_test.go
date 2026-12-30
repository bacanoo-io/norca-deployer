// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/bacanoo-io/norca/norca/controller"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/tree"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// fakeSecrets is the secret store of one namespace; it records the reads.
type fakeSecrets struct {
	mu        sync.Mutex
	namespace string
	items     map[string]map[string]string
	reads     []string
}

func (f *fakeSecrets) ReadSecret(_ context.Context, namespace, path string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.reads = append(f.reads, namespace+":"+path)

	items, ok := f.items[path]
	if namespace != f.namespace || !ok {
		return nil, fmt.Errorf("secret %s of %s: not found", path, namespace)
	}

	return maps.Clone(items), nil
}

func (f *fakeSecrets) set(path string, items map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items[path] = items
}

func (f *fakeSecrets) readPaths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.reads)
}

// agent is a fake of the local agent's API: it records the token of each
// request.
func agent(t *testing.T) (string, func() []string) {
	t.Helper()

	var (
		mu     sync.Mutex
		tokens []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tokens = append(tokens, r.Header.Get("X-Nomad-Token"))
		mu.Unlock()
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(srv.Close)

	return srv.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()

		return slices.Clone(tokens)
	}
}

// prepareFixture is a Preparer for the Binding namespace/name with spec
// doc, which must be valid, and the secrets of its namespace; it returns the
// binding the reconciler holds.
func prepareFixture(t *testing.T, namespace, name, doc string, secrets map[string]map[string]string) (*Preparer, config.GitOpsBinding, *fakeSecrets) {
	t.Helper()

	spec := decodeSpec(t, doc)
	if err := spec.Validate(namespace, name, "eu-1", "norca-system"); err != nil {
		t.Fatalf("the spec of the test is invalid: %v", err)
	}

	b, err := spec.GitOpsBinding(namespace, name)
	if err != nil {
		t.Fatal(err)
	}

	addr, _ := agent(t)
	fs := &fakeSecrets{namespace: namespace, items: secrets}
	key := controller.ObjectKey{Namespace: namespace, Name: name}

	p := &Preparer{Secrets: fs, AgentAddr: addr, Specs: func(binding string) (*BindingSpec, controller.ObjectKey, bool) {
		if binding != b.Name {
			return nil, controller.ObjectKey{}, false
		}

		return spec, key, true
	}}

	return p, b, fs
}

const stackSpec = `{
  "repository": {"url": "https://git.example.com/acme/web.git", "branch": "main", "subpath": "stack",
                 "auth_secret": "gitops/web/git"},
  "values": {"image": "web:1.2"},
  "tokens": {"default": "gitops/web/token"}
}`

func stackSecrets() map[string]map[string]string {
	return map[string]map[string]string{
		"gitops/web/git":   {"token": "git-pat\n", AllowedURLsItem: "https://git.example.com/\n"},
		"gitops/web/token": {"token": "norca-token"},
	}
}

func TestPrepare_StackBinding(t *testing.T) {
	t.Parallel()

	p, b, fs := prepareFixture(t, "team-a", "web", stackSpec, stackSecrets())

	addr, tokens := agent(t)
	p.AgentAddr = addr

	setup, err := p.Prepare(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}

	// The client of the run carries the token of tokens.default, to the
	// local agent.
	client, ok := setup.Client.(*gitops.HTTPClient)
	if !ok || client.Token != "norca-token" {
		t.Fatalf("client = %#v, want one with the binding's token", setup.Client)
	}

	if _, _, err := client.API(t.Context(), http.MethodGet, "/v1/agent/self", nil); err != nil {
		t.Fatal(err)
	}

	if got := tokens(); !slices.Equal(got, []string{"norca-token"}) {
		t.Errorf("the agent got the tokens %v", got)
	}

	// The credential of the repository is in the binding of the run only.
	if got := gitops.FetchOptionsFor(&setup.Binding).Auth.Token; got != "git-pat" {
		t.Errorf("fetch token = %q, want the item of gitops/web/git", got)
	}

	if b.Forgejo.AuthSecret != "gitops/web/git" {
		t.Errorf("the registered binding was changed: %+v", b.Forgejo)
	}

	if setup.Binding.Namespace != "team-a" || setup.Binding.Values["image"] != "web:1.2" || setup.Tree != nil {
		t.Errorf("setup = %+v", setup)
	}

	if setup.Notifications == nil || len(setup.Notifications) != 0 {
		t.Errorf("notifications = %#v, want none of its own (and not the shared ones)", setup.Notifications)
	}

	for _, r := range fs.readPaths() {
		if !strings.HasPrefix(r, "team-a:gitops/web/") {
			t.Errorf("read %s outside the Binding's namespace and prefix", r)
		}
	}
}

// The secrets are read at every run: a rotated token counts from the next
// one.
func TestPrepare_ReadsSecretsPerRun(t *testing.T) {
	t.Parallel()

	p, b, fs := prepareFixture(t, "team-a", "web", stackSpec, stackSecrets())

	if _, err := p.Prepare(t.Context(), b); err != nil {
		t.Fatal(err)
	}

	fs.set("gitops/web/token", map[string]string{"token": "rotated"})

	setup, err := p.Prepare(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}

	if c, _ := setup.Client.(*gitops.HTTPClient); c == nil || c.Token != "rotated" {
		t.Errorf("client = %#v, want the rotated token", setup.Client)
	}

	if n := len(fs.readPaths()); n != 4 {
		t.Errorf("%d reads, want the two secrets twice", n)
	}

	// A revoked one fails the next run, naming the path only.
	fs.set("gitops/web/token", nil)

	if _, err := p.Prepare(t.Context(), b); err == nil || !strings.Contains(err.Error(), "gitops/web/token") {
		t.Errorf("a revoked token: %v", err)
	}
}

// A credential goes only below a prefix of its secret's allowed_urls: a
// repository elsewhere fails the run before anything is sent there.
func TestPrepare_RefusesForeignURL(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32

	decoy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	t.Cleanup(decoy.Close)

	doc := strings.Replace(stackSpec, "https://git.example.com/acme/web.git", decoy.URL+"/acme/web.git", 1)
	p, b, _ := prepareFixture(t, "team-a", "web", doc, stackSecrets())

	_, err := p.Prepare(t.Context(), b)
	if err == nil || !strings.Contains(err.Error(), "gitops/web/git") || !strings.Contains(err.Error(), decoy.URL) {
		t.Fatalf("Prepare = %v, want the secret and the URL named", err)
	}

	if strings.Contains(err.Error(), "git-pat") || strings.Contains(err.Error(), "git.example.com") {
		t.Errorf("the error shows a value of the secret: %v", err)
	}

	if n := requests.Load(); n != 0 {
		t.Errorf("the other host got %d requests", n)
	}

	// A secret without allowed_urls is not used at all.
	secrets := stackSecrets()
	delete(secrets["gitops/web/git"], AllowedURLsItem)

	p, b, _ = prepareFixture(t, "team-a", "web", stackSpec, secrets)
	if _, err := p.Prepare(t.Context(), b); err == nil || !strings.Contains(err.Error(), AllowedURLsItem) {
		t.Errorf("a secret without allowed_urls: %v", err)
	}
}

// The token of a repository also goes to the API of its forge, as the fetch
// derives it: api.github.com for a github.com repository without api_url.
func TestPrepare_ChecksTheForgeAPIURL(t *testing.T) {
	t.Parallel()

	doc := `{
	  "repository": {"url": "https://github.com/acme/web.git", "auth_secret": "gitops/web/git"},
	  "tokens": {"default": "gitops/web/token"}
	}`

	secrets := stackSecrets()
	secrets["gitops/web/git"] = map[string]string{"token": "ghp", AllowedURLsItem: "https://github.com/acme/"}

	p, b, _ := prepareFixture(t, "team-a", "web", doc, secrets)
	if _, err := p.Prepare(t.Context(), b); err == nil || !strings.Contains(err.Error(), "https://api.github.com/repos/acme/web") {
		t.Fatalf("Prepare = %v, want the API URL refused", err)
	}

	secrets["gitops/web/git"][AllowedURLsItem] = "https://github.com/acme/\nhttps://api.github.com/repos/acme/"

	p, b, _ = prepareFixture(t, "team-a", "web", doc, secrets)
	if _, err := p.Prepare(t.Context(), b); err != nil {
		t.Fatalf("both URLs allowed: %v", err)
	}
}

// A stack binding without tokens.default does not run: the operator's own
// identity never applies.
func TestPrepare_NoToken(t *testing.T) {
	t.Parallel()

	doc := `{"repository": {"url": "https://git.example.com/acme/web.git"}}`

	p, b, _ := prepareFixture(t, "team-a", "web", doc, stackSecrets())

	setup, err := p.Prepare(t.Context(), b)
	if !errors.Is(err, gitops.ErrDegraded) || !strings.Contains(err.Error(), "no token for stack team-a/web") || setup != nil {
		t.Fatalf("Prepare = %+v, %v; want no token for stack team-a/web, Degraded", setup, err)
	}

	// A token secret without its item is no token either.
	secrets := stackSecrets()
	secrets["gitops/web/token"] = map[string]string{"other": "x"}

	p, b, _ = prepareFixture(t, "team-a", "web", stackSpec, secrets)
	if _, err := p.Prepare(t.Context(), b); err == nil || !strings.Contains(err.Error(), "gitops/web/token") {
		t.Fatalf("a token secret without a token item: %v", err)
	}
}

// workbookSpec is a workbook binding with every secret the spec can name.
const workbookSpec = `{
  "repository": {"provider": "forgejo", "url": "https://git.example.com/acme/platform.git", "branch": "main",
                 "auth_secret": "gitops/platform/git"},
  "workbook": {},
  "region": "eu-1",
  "values": {"replicas": 3},
  "values_secret": "gitops/platform/values",
  "key_secret": "gitops/shared/key",
  "tokens": {
    "default": "gitops/platform/token",
    "scoped": [{"name": "apps", "secret": "gitops/platform/token-apps", "stacks": ["workbook-ns-apps"]}],
    "plan": "gitops/platform/token-read"
  },
  "webhook": {"secret": "gitops/platform/webhook"},
  "limits": {"max_changes": 20, "on_failure": "stop"},
  "notifications": [{"name": "ops", "url_secret": "gitops/platform/chat", "format": "slack", "events": ["failed"]}]
}`

func workbookSecrets(t *testing.T) (map[string]map[string]string, *crypto.Vault) {
	t.Helper()

	hexKey, key, err := crypto.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}

	vault, err := crypto.NewVault(key)
	if err != nil {
		t.Fatal(err)
	}

	return map[string]map[string]string{
		"gitops/platform/git":        {"token": "git-pat", AllowedURLsItem: "https://git.example.com/"},
		"gitops/platform/values":     {"password": "s3cret"},
		"gitops/shared/key":          {"key": hexKey + "\n"},
		"gitops/platform/token":      {"token": "default-token"},
		"gitops/platform/token-apps": {"token": "apps-token"},
		"gitops/platform/token-read": {"token": "read-token"},
		"gitops/platform/chat": {
			"url":           "https://hooks.slack.com/services/T000/B000/XXXSECRET",
			AllowedURLsItem: "https://hooks.slack.com/services/",
		},
	}, vault
}

func TestPrepare_WorkbookScopedTokens(t *testing.T) {
	t.Parallel()

	secrets, _ := workbookSecrets(t)
	p, b, fs := prepareFixture(t, "norca-system", "platform", workbookSpec, secrets)
	p.Self = tree.SelfJob{Namespace: "norca-system", Job: "norca-gitops"}

	setup, err := p.Prepare(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}

	applier, ok := setup.Tree.(*tree.BindingApplier)
	if !ok || applier.Config == nil || !applier.TokenRequired {
		t.Fatalf("tree = %#v, want an applier that requires a token per stack", setup.Tree)
	}

	if applier.Self == nil || *applier.Self != p.Self {
		t.Errorf("self = %+v, want the operator's job", applier.Self)
	}

	cfg := applier.Config
	if len(cfg.Regions) != 1 {
		t.Fatalf("regions = %+v, want one", cfg.Regions)
	}

	region := cfg.Regions[0]
	if region.Name != "eu-1" || region.Token != "default-token" || region.Address != "" {
		t.Errorf("region = %+v", region)
	}

	want := []tree.ScopedToken{
		{Name: "apps", Token: "apps-token", Stacks: []string{"workbook-ns-apps"}},
		{Name: "plan", Token: "read-token", For: []string{"plan"}},
	}
	if fmt.Sprint(region.ScopedTokens) != fmt.Sprint(want) {
		t.Errorf("scoped tokens = %+v, want %+v", region.ScopedTokens, want)
	}

	if source, name := region.TokenFor("workbook-ns-apps", false); source.Value != "apps-token" || name != "apps" {
		t.Errorf("the apps stack applies with %q (%s)", source.Value, name)
	}

	if source, _ := region.TokenFor("workbook-ns-apps", true); source.Value != "read-token" {
		t.Errorf("the apps stack plans with %q, want the plan token", source.Value)
	}

	if cfg.MaxChanges() != 20 || cfg.Limits.OnFailure != "stop" {
		t.Errorf("limits = %+v", cfg.Limits)
	}

	if c, _ := setup.Client.(*gitops.HTTPClient); c == nil || c.Token != "default-token" {
		t.Errorf("client = %#v, want the default token", setup.Client)
	}

	// The values: the plain ones and the items of values_secret.
	if setup.Binding.Values["replicas"] != float64(3) || setup.Binding.Values["password"] != "s3cret" {
		t.Errorf("values = %v", setup.Binding.Values)
	}
	if got := fmt.Sprint(setup.Binding.WrittenValues); got != "map[values:map[replicas:3] values_secret:gitops/platform/values]" {
		t.Errorf("written values = %s", got)
	}

	if len(setup.Notifications) != 1 || setup.Notifications[0].URL != "https://hooks.slack.com/services/T000/B000/XXXSECRET" ||
		setup.Notifications[0].Format != "slack" || !slices.Equal(setup.Notifications[0].Events, []string{"failed"}) {
		t.Errorf("notifications = %+v", setup.Notifications)
	}

	// The webhook key is read per request, not per run.
	if slices.Contains(fs.readPaths(), "norca-system:gitops/platform/webhook") {
		t.Error("the webhook secret was read for a run")
	}

	if setup.Binding.Webhook == nil || setup.Binding.Webhook.SecretKey != "" {
		t.Errorf("webhook = %+v, want no key in the run's binding", setup.Binding.Webhook)
	}
}

// A workbook binding without tokens.default has a client without a token:
// a stack without a scoped one is blocked by the applier (TokenRequired),
// never applied with the operator's identity.
func TestPrepare_WorkbookWithoutDefaultToken(t *testing.T) {
	t.Parallel()

	secrets, _ := workbookSecrets(t)
	doc := strings.Replace(workbookSpec, `"default": "gitops/platform/token",`, "", 1)

	p, b, _ := prepareFixture(t, "norca-system", "platform", doc, secrets)

	setup, err := p.Prepare(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}

	applier, _ := setup.Tree.(*tree.BindingApplier)
	if c, _ := setup.Client.(*gitops.HTTPClient); c == nil || c.Token != "" || applier == nil || !applier.TokenRequired ||
		applier.Config.Regions[0].Token != "" {
		t.Errorf("client %#v, tree %#v", setup.Client, setup.Tree)
	}
}

// @file and !env: values read the files and the environment of the process:
// the operator has none to give, and refuses them with the way out.
func TestPrepare_RefusesFileAndEnvForms(t *testing.T) {
	t.Parallel()

	for _, form := range []string{"@config/app.yaml", "!env:HOME"} {
		secrets, _ := workbookSecrets(t)
		doc := strings.Replace(workbookSpec, `"values": {"replicas": 3}`, `"values": {"replicas": 3, "x": "`+form+`"}`, 1)

		p, b, _ := prepareFixture(t, "norca-system", "platform", doc, secrets)

		setup, err := p.Prepare(t.Context(), b)
		if err != nil {
			t.Fatal(err)
		}

		applier, _ := setup.Tree.(*tree.BindingApplier)

		r, done, err := applier.Config.Resolver(tree.ValueOverrides{})
		if err != nil {
			t.Fatal(err)
		}

		_, err = r.ResolveTree(setup.Binding.Values)

		done()

		if err == nil || !strings.Contains(err.Error(), "not available in the operator; use !enc: or values_secret") {
			t.Errorf("%s: %v, want the refusal", form, err)
		}
	}
}

// The master key of the !enc: values comes from key_secret: a workbook's
// resolver decrypts with it, and a stack binding's values are decrypted
// before the run as the daemon decrypts them at load.
func TestPrepare_KeySecret(t *testing.T) {
	t.Parallel()

	secrets, vault := workbookSecrets(t)

	enc, err := vault.Encrypt("db-pass")
	if err != nil {
		t.Fatal(err)
	}

	p, b, _ := prepareFixture(t, "norca-system", "platform", workbookSpec, secrets)

	setup, err := p.Prepare(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}

	applier, _ := setup.Tree.(*tree.BindingApplier)

	r, done, err := applier.Config.Resolver(tree.ValueOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	defer done()

	if got, err := r.Resolve(enc); err != nil || got != "db-pass" {
		t.Errorf("the workbook's resolver: %q, %v", got, err)
	}

	// A stack binding.
	stack := stackSecrets()
	stack["gitops/shared/key"] = secrets["gitops/shared/key"]
	doc := strings.Replace(stackSpec, `"values": {"image": "web:1.2"}`,
		`"key_secret": "gitops/shared/key", "values": {"image": "web:1.2", "db": {"pass": "`+enc+`"}}`, 1)

	p, b, _ = prepareFixture(t, "team-a", "web", doc, stack)

	setup, err = p.Prepare(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}

	if db, _ := setup.Binding.Values["db"].(map[string]any); db["pass"] != "db-pass" {
		t.Errorf("values = %v, want the value decrypted", setup.Binding.Values)
	}

	if db, _ := b.Values["db"].(map[string]any); db["pass"] != enc {
		t.Errorf("the registered binding was changed: %v", b.Values)
	}

	// Without key_secret an encrypted value of a stack binding fails the run.
	doc = strings.Replace(stackSpec, `"values": {"image": "web:1.2"}`, `"values": {"image": "`+enc+`"}`, 1)

	p, b, _ = prepareFixture(t, "team-a", "web", doc, stackSecrets())
	if _, err := p.Prepare(t.Context(), b); err == nil || !strings.Contains(err.Error(), "key_secret") || strings.Contains(err.Error(), enc) {
		t.Errorf("an encrypted value without key_secret: %v", err)
	}
}

// An item of values_secret that is a plain value too is refused: which one
// wins would be a guess.
func TestPrepare_ValuesSecretClash(t *testing.T) {
	t.Parallel()

	secrets, _ := workbookSecrets(t)
	secrets["gitops/platform/values"] = map[string]string{"replicas": "five-replicas"}

	p, b, _ := prepareFixture(t, "norca-system", "platform", workbookSpec, secrets)
	if _, err := p.Prepare(t.Context(), b); err == nil || !strings.Contains(err.Error(), `"replicas"`) || strings.Contains(err.Error(), "five-replicas") {
		t.Errorf("a value given twice: %v", err)
	}
}

// A notification URL goes only below a prefix of its secret's allowed_urls.
// The error names the secret and the host only: the path of a chat webhook
// URL holds its token.
func TestPrepare_NotificationURLRefused(t *testing.T) {
	t.Parallel()

	for name, allowed := range map[string]string{
		"other host": "https://chat.example.com/",
		"no item":    "",
	} {
		secrets, _ := workbookSecrets(t)
		secrets["gitops/platform/chat"][AllowedURLsItem] = allowed

		p, b, _ := prepareFixture(t, "norca-system", "platform", workbookSpec, secrets)

		_, err := p.Prepare(t.Context(), b)
		if err == nil || !strings.Contains(err.Error(), "gitops/platform/chat") || !strings.Contains(err.Error(), `"ops"`) {
			t.Fatalf("%s: %v, want the notification and its secret named", name, err)
		}

		for _, leak := range []string{"XXXSECRET", "/services", "T000"} {
			if strings.Contains(err.Error(), leak) {
				t.Errorf("%s: the error shows the URL's path: %v", name, err)
			}
		}

		if allowed != "" && !strings.Contains(err.Error(), "hooks.slack.com") {
			t.Errorf("%s: the error does not name the host: %v", name, err)
		}
	}
}

// A reference outside the Binding's own prefix is not read, even when a spec
// that skipped validation names it.
func TestPrepare_SecretBoundary(t *testing.T) {
	t.Parallel()

	secrets := stackSecrets()
	secrets["gitops/other/token"] = map[string]string{"token": "theirs"}

	p, b, fs := prepareFixture(t, "team-a", "web", stackSpec, secrets)

	spec, key, _ := p.Specs(b.Name)
	changed := *spec
	changed.Tokens = &TokensSpec{Default: "gitops/other/token"}
	p.Specs = func(string) (*BindingSpec, controller.ObjectKey, bool) { return &changed, key, true }

	if _, err := p.Prepare(t.Context(), b); err == nil || !strings.Contains(err.Error(), "gitops/other/token") {
		t.Fatalf("Prepare = %v, want the reference refused", err)
	}

	if slices.Contains(fs.readPaths(), "team-a:gitops/other/token") {
		t.Error("the secret outside the boundary was read")
	}

	// A binding without its object does not run.
	p.Specs = func(string) (*BindingSpec, controller.ObjectKey, bool) { return nil, controller.ObjectKey{}, false }
	if _, err := p.Prepare(t.Context(), b); err == nil {
		t.Error("a binding without its object ran")
	}
}
