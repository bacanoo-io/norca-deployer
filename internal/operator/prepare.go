// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/bacanoo-io/norca/norca/controller"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/tree"
	"github.com/bacanoo-io/norca-deployer/internal/values"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The items of the secrets a Binding names, besides allowed_urls
// (AllowedURLsItem): a token of the Norca API (tokens), the HTTP token or the
// SSH key of a repository (repository.auth_secret), the URL of a
// notification (url_secret) and the master key of the !enc: values
// (key_secret). Every item of values_secret is a value.
const (
	TokenItem         = "token"
	SSHPrivateKeyItem = "ssh_private_key"
	URLItem           = "url"
	KeyItem           = "key"
)

// errFormUnavailable refuses the value forms of a workbook that read the
// files or the environment of the process: the operator has neither to
// give (design 6b, point 3).
var errFormUnavailable = errors.New("not available in the operator; use !enc: or values_secret")

// errNoKey refuses an encrypted value of a Binding without key_secret.
var errNoKey = errors.New("an encrypted value needs the master key: name its secret in key_secret")

// planTokenName names the token of tokens.plan among the scoped tokens of a
// workbook's configuration.
const planTokenName = "plan"

// Preparer reads the secrets of a binding for one run
// (gitops.RunPreparer, design 5.2 and 5.3): the token of its client, the
// credential of its repository, its values, the key of its !enc: values, the
// URLs of its notifications, and for a workbook binding the configuration of
// its tree with the scoped tokens. Every secret is read at every run and
// kept by no one: a rotated or revoked one counts from the next run. A
// credential goes only below a prefix of its secret's allowed_urls, and a
// run never applies with the operator's own identity.
type Preparer struct {
	// Secrets reads the secrets of a Binding's namespace.
	Secrets SecretReader
	// AgentAddr is the API of the local agent the tokens go to: an http(s)
	// URL or unix://<NORCA_SECRETS_DIR>/api.sock (gitops.AgentEndpoint).
	AgentAddr string
	// HTTP, when set, is the HTTP client of the agent's API in place of the
	// one AgentAddr makes.
	HTTP *http.Client
	// Specs gives the spec and the object of a binding by its name in the
	// reconciler; false for a binding without one.
	Specs func(bindingName string) (*BindingSpec, controller.ObjectKey, bool)
	// Self is the operator's own job: a workbook binding never applies,
	// heals or prunes it. Empty when the operator does not run as a job.
	Self tree.SelfJob
	// Deployer is the version of this program, for the version preflight of
	// a workbook.
	Deployer string
	// Fence, when set, is the fence of the client of each run
	// (gitops.HTTPClient.Fence): every request of the run that is not a GET
	// goes only while it returns nil.
	Fence func(ctx context.Context) error

	// The agent's API, made once from AgentAddr: its client keeps its
	// connections across runs.
	agentOnce sync.Once
	agentBase string
	agentHTTP *http.Client
	agentErr  error
}

// Prepare is the gitops.RunPreparer of the operator: the setup of one run of
// the binding b, its secrets read. An error fails the run; it names fields,
// secret paths and URLs (a notification's by its host only), never a value.
func (p *Preparer) Prepare(ctx context.Context, b config.GitOpsBinding) (*gitops.RunSetup, error) {
	spec, key, ok := p.Specs(b.Name)
	if !ok {
		return nil, fmt.Errorf("the binding %s has no Binding object", b.Name)
	}

	base, hc, err := p.agent()
	if err != nil {
		return nil, err
	}

	r := &runSecrets{reader: p.Secrets, key: key}

	// The token first: a binding without one runs nothing, and reads no other
	// secret. It is Degraded until its spec names a token.
	if spec.Workbook == nil && (spec.Tokens == nil || spec.Tokens.Default == "") {
		return nil, gitops.Degraded(fmt.Errorf("no token for stack %s: tokens.default names none, and the operator's own identity never applies", key))
	}

	var defaultToken string
	if spec.Tokens != nil && spec.Tokens.Default != "" {
		if defaultToken, err = r.token(ctx, "tokens.default", spec.Tokens.Default); err != nil {
			return nil, err
		}
	}

	if err := r.repository(ctx, spec, &b); err != nil {
		return nil, err
	}

	decrypt, err := r.decrypter(ctx, spec)
	if err != nil {
		return nil, err
	}

	if b.WrittenValues == nil && b.Values != nil {
		b.WrittenValues = b.Values
	}
	if b.Values, err = r.values(ctx, spec, decrypt); err != nil {
		return nil, err
	}

	notifications, err := r.notifications(ctx, spec)
	if err != nil {
		return nil, err
	}

	setup := &gitops.RunSetup{
		Binding:       b,
		Client:        &gitops.HTTPClient{BaseURL: base, Token: defaultToken, HTTP: hc, Fence: p.Fence},
		Notifications: notifications,
	}

	if spec.Workbook == nil {
		return setup, nil
	}

	cfg, err := r.workbookConfig(ctx, spec, &b, defaultToken, decrypt)
	if err != nil {
		return nil, err
	}

	setup.Tree = &tree.BindingApplier{Deployer: p.Deployer, Config: cfg, Self: p.self(), TokenRequired: true}

	return setup, nil
}

// agent returns the base URL and the HTTP client of the local agent's API.
func (p *Preparer) agent() (string, *http.Client, error) {
	p.agentOnce.Do(func() {
		p.agentBase, p.agentHTTP, p.agentErr = gitops.AgentEndpoint(p.AgentAddr)
		if p.HTTP != nil {
			p.agentHTTP = p.HTTP
		}
	})

	return p.agentBase, p.agentHTTP, p.agentErr
}

// self is the operator's own job, nil when it has none.
func (p *Preparer) self() *tree.SelfJob {
	if p.Self == (tree.SelfJob{}) {
		return nil
	}

	s := p.Self

	return &s
}

// runSecrets reads the secrets of one run of the Binding key.
type runSecrets struct {
	reader SecretReader
	key    controller.ObjectKey
}

// read reads the secret path a field of the spec names, in the namespace of
// the Binding, after checking that it lies below the Binding's own prefix or
// the shared one (validation checked it; a spec read later is checked
// again).
func (r *runSecrets) read(ctx context.Context, field, path string) (map[string]string, error) {
	if err := CheckSecretRef(r.key.Name, path); err != nil {
		return nil, fmt.Errorf("%s: %w", field, err)
	}

	items, err := r.reader.ReadSecret(ctx, r.key.Namespace, path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", field, err)
	}

	return items, nil
}

// token reads the token item of the secret path.
func (r *runSecrets) token(ctx context.Context, field, path string) (string, error) {
	items, err := r.read(ctx, field, path)
	if err != nil {
		return "", err
	}

	token := strings.TrimSpace(items[TokenItem])
	if token == "" {
		return "", fmt.Errorf("%s: the secret %s has no %s item", field, path, TokenItem)
	}

	return token, nil
}

// repository puts the credential of the repository into b, after checking
// that every URL it goes to lies below a prefix of its secret's
// allowed_urls: the repository URL (the clone, the head of a poll) and, for
// the HTTP token, the API of the forge the archive is asked for (as the fetch
// derives it, api.github.com for github.com included).
func (r *runSecrets) repository(ctx context.Context, spec *BindingSpec, b *config.GitOpsBinding) error {
	if spec.Repository == nil || spec.Repository.AuthSecret == "" {
		return nil
	}

	path := spec.Repository.AuthSecret

	block, repo := b.RepoBlock()
	if repo == nil {
		return fmt.Errorf("repository.auth_secret %s: the binding has no repository", path)
	}

	items, err := r.read(ctx, "repository.auth_secret", path)
	if err != nil {
		return err
	}

	token, sshKey := strings.TrimRight(items[TokenItem], "\r\n"), items[SSHPrivateKeyItem]
	if token == "" && sshKey == "" {
		return fmt.Errorf("repository.auth_secret: the secret %s has no %s or %s item", path, TokenItem, SSHPrivateKeyItem)
	}

	if err := AllowedURL(items, repo.URL); err != nil {
		return fmt.Errorf("repository.auth_secret %s: %w", path, err)
	}

	resolved := *repo
	resolved.AuthSecret, resolved.SSHPrivateKey = token, sshKey
	setRepository(b, block, resolved)

	if token == "" {
		return nil
	}

	root, ok, err := gitops.ArchiveRoot(b)
	switch {
	case err != nil:
		return fmt.Errorf("repository: the API of its forge: %w", err)
	case !ok:
		return nil
	}

	if err := AllowedURL(items, root); err != nil {
		return fmt.Errorf("repository.auth_secret %s: the API of the forge: %w", path, err)
	}

	return nil
}

// setRepository puts repo into a copy of the repository block of b: the
// block of the registered binding is not changed.
func setRepository(b *config.GitOpsBinding, block string, repo config.RepoConfig) {
	switch block {
	case "forgejo":
		b.Forgejo = &repo
	case "gitea":
		b.Gitea = &repo
	case "github":
		gh := *b.GitHub
		gh.RepoConfig = repo
		b.GitHub = &gh
	case "gitlab":
		gl := *b.GitLab
		gl.RepoConfig = repo
		b.GitLab = &gl
	}
}

// decrypter returns the decryption of the !enc: values with the master key
// of key_secret; without key_secret it refuses every encrypted value.
func (r *runSecrets) decrypter(ctx context.Context, spec *BindingSpec) (func(string) (string, error), error) {
	if spec.KeySecret == "" {
		return func(string) (string, error) { return "", errNoKey }, nil
	}

	items, err := r.read(ctx, "key_secret", spec.KeySecret)
	if err != nil {
		return nil, err
	}

	text := items[KeyItem]
	if strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("key_secret: the secret %s has no %s item", spec.KeySecret, KeyItem)
	}

	key, err := crypto.ParseKey(text)
	if err != nil {
		return nil, fmt.Errorf("key_secret: the %s item of the secret %s: %w", KeyItem, spec.KeySecret, err)
	}

	vault, err := crypto.NewVault(key)
	if err != nil {
		return nil, fmt.Errorf("key_secret: the %s item of the secret %s: %w", KeyItem, spec.KeySecret, err)
	}

	return vault.Decrypt, nil
}

// values are the values of the run: the plain ones of the spec and the items
// of values_secret, a name in both refused. A stack binding's !enc: values
// are decrypted here, as the daemon decrypts them at load; a workbook's
// value forms are resolved when its tree is built (workbookConfig).
func (r *runSecrets) values(ctx context.Context, spec *BindingSpec, decrypt func(string) (string, error)) (map[string]any, error) {
	var out map[string]any

	if spec.Values != nil {
		v := cloneValue(spec.Values)
		if spec.Workbook == nil {
			var err error
			if v, err = decryptValues(v, decrypt); err != nil {
				return nil, fmt.Errorf("values: %w", err)
			}
		}

		out, _ = v.(map[string]any) // a copy of a map is a map
	}

	if spec.ValuesSecret == "" {
		return out, nil
	}

	items, err := r.read(ctx, "values_secret", spec.ValuesSecret)
	if err != nil {
		return nil, err
	}

	if out == nil {
		out = make(map[string]any, len(items))
	}

	for _, name := range slices.Sorted(maps.Keys(items)) {
		if _, ok := out[name]; ok {
			return nil, fmt.Errorf("values_secret %s: the item %q is a plain value too: give it in one place", spec.ValuesSecret, name)
		}

		out[name] = items[name]
	}

	return out, nil
}

// decryptValues decrypts the encrypted strings of a copy of values decoded
// from JSON, in place; other strings stay as they are. An error names where
// the value is, never the value.
func decryptValues(v any, decrypt func(string) (string, error)) (any, error) {
	switch t := v.(type) {
	case string:
		if !strings.HasPrefix(strings.TrimSpace(t), crypto.EncryptedPrefix) {
			return t, nil
		}

		return decrypt(strings.TrimSpace(t))
	case map[string]any:
		for k, e := range t {
			x, err := decryptValues(e, decrypt)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}

			t[k] = x
		}
	case []any:
		for i, e := range t {
			x, err := decryptValues(e, decrypt)
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}

			t[i] = x
		}
	}

	return v, nil
}

// notifications are the targets of the binding's events, each URL read from
// its url_secret and sent only below a prefix of that secret's
// allowed_urls. A binding without any has none: the run's events go to no
// other binding's targets.
func (r *runSecrets) notifications(ctx context.Context, spec *BindingSpec) ([]config.GitOpsNotification, error) {
	out := make([]config.GitOpsNotification, 0, len(spec.Notifications))

	for _, n := range spec.Notifications {
		field := fmt.Sprintf("notification %q: url_secret", n.Name)

		items, err := r.read(ctx, field, n.URLSecret)
		if err != nil {
			return nil, err
		}

		target := strings.TrimSpace(items[URLItem])
		if target == "" {
			return nil, fmt.Errorf("%s: the secret %s has no %s item", field, n.URLSecret, URLItem)
		}

		if AllowedURL(items, target) != nil {
			return nil, notificationRefused(field, n.URLSecret, items, target)
		}

		out = append(out, config.GitOpsNotification{Name: n.Name, URL: target, Format: n.Format, Events: slices.Clone(n.Events)})
	}

	return out, nil
}

// notificationRefused is the error of a notification URL its secret does not
// allow. It names the secret and the host only, not the error of
// AllowedURL: the path of a chat webhook's URL holds its token.
func notificationRefused(field, path string, items map[string]string, target string) error {
	if strings.TrimSpace(items[AllowedURLsItem]) == "" {
		return fmt.Errorf("%s: the secret %s has no %s item: it is not used", field, path, AllowedURLsItem)
	}

	host := "unknown"
	if u, err := url.Parse(target); err == nil && u.Host != "" {
		host = u.Host
	}

	return fmt.Errorf("%s: the url of the secret %s (host %s) is not below a prefix of its %s: nothing is sent to it",
		field, path, host, AllowedURLsItem)
}

// workbookConfig is the startup configuration of a workbook binding's tree:
// one region, the binding's, with the default token and the scoped tokens
// read from their secrets (tokens.plan for the plans), the limits of the
// spec, and the value forms resolved with the key of key_secret only.
func (r *runSecrets) workbookConfig(ctx context.Context, spec *BindingSpec, b *config.GitOpsBinding, defaultToken string,
	decrypt func(string) (string, error),
) (*tree.Config, error) {
	limits, err := spec.TreeLimits()
	if err != nil {
		return nil, err
	}

	// The controller gave the binding the operator's region when it names
	// none: the tree is built for it.
	region := tree.RegionConfig{Name: b.Region, Token: defaultToken}

	if t := spec.Tokens; t != nil {
		for _, st := range t.Scoped {
			token, err := r.token(ctx, fmt.Sprintf("tokens.scoped %q", st.Name), st.Secret)
			if err != nil {
				return nil, err
			}

			region.ScopedTokens = append(region.ScopedTokens, tree.ScopedToken{Name: st.Name, Token: token, Stacks: slices.Clone(st.Stacks)})
		}

		if t.Plan != "" {
			token, err := r.token(ctx, "tokens.plan", t.Plan)
			if err != nil {
				return nil, err
			}

			region.ScopedTokens = append(region.ScopedTokens, tree.ScopedToken{Name: planTokenName, Token: token, For: []string{"plan"}})
		}
	}

	return &tree.Config{
		Regions:       []tree.RegionConfig{region},
		Limits:        limits,
		ValueResolver: &values.Resolver{Decrypt: decrypt, Unavailable: errFormUnavailable},
	}, nil
}
