// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package operator is norca-gitops, the GitOps controller of the deployer run
// in the cluster as an operator of gitops.norca.io/Binding objects
// (design/gitops-operator-design.md). A Binding is a binding of the GitOps
// daemon in snake case, with references to secrets of its namespace in place
// of its credentials; this package maps it onto the daemon's binding, so
// the existing reconciler runs it.
//
// Only cmd/norca-gitops imports this package: it brings in the controller SDK,
// which the norca-deployer binary must not carry.
package operator

import (
	_ "embed" // the schema of the kind
	"errors"
	"fmt"
	"maps"
	"math"
	"path"
	"reflect"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/controller"
	riggersign "github.com/bacanoo-io/norca/rigger/sign"
	"github.com/go-git/go-git/v6/plumbing/transport"
	"gopkg.in/yaml.v3"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/tree"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Kind is the kind of the Binding objects (namespaced, version 1, registered
// by the norca-gitops module: kind/binding.kind.hcl).
var Kind = controller.Kind{Group: "gitops.norca.io", Kind: "Binding"}

// SchemaJSON is the JSON Schema of the kind, kind/binding.schema.json.
//
//go:embed kind/binding.schema.json
var SchemaJSON []byte

// BindingSpec is the spec of a Binding object (design 5.1). Every field that
// names a secret holds a path of the secret store in the Binding's
// namespace, below gitops/<name>/ or gitops/shared/ (CheckSecretRef); the
// values are read per run, never kept in the spec.
type BindingSpec struct {
	// Repository, Published and Federation are the source of the binding,
	// exactly one of them.
	Repository *RepositorySpec `json:"repository,omitempty"`
	Published  *PublishedSpec  `json:"published,omitempty"`
	Federation *FederationSpec `json:"federation,omitempty"`

	// Workbook, present (as {}), makes the binding a workbook binding: its
	// subpath is the root of a workbook, and the binding writes into the
	// namespaces of its stacks. Absent, the binding applies one stack into
	// the namespace of the Binding.
	Workbook *struct{} `json:"workbook,omitempty"`

	// Region is the region the binding applies to: empty or the region of
	// the operator, which serves its own region only.
	Region string `json:"region,omitempty"`

	// Values are plain values of the variables. ValuesSecret names a secret
	// whose items are values too (sensitive ones), and KeySecret the secret
	// with the master key of the !enc: values (design 6b, point 3).
	Values       map[string]any `json:"values,omitempty"`
	ValuesSecret string         `json:"values_secret,omitempty"`
	KeySecret    string         `json:"key_secret,omitempty"`

	// Tokens name the secrets with the Norca tokens a run applies with; the
	// operator's own identity never applies.
	Tokens *TokensSpec `json:"tokens,omitempty"`

	Verify  *VerifySpec  `json:"verify,omitempty"`
	Webhook *WebhookSpec `json:"webhook,omitempty"`

	// Policy is the policy block of the daemon's binding (mode,
	// poll_interval, ...), and Limits the limits block of a workbook's
	// startup configuration (max_changes, prune, kinds, on_failure,
	// rollback_scope, test). A key either does not have is refused.
	Policy map[string]any `json:"policy,omitempty"`
	Limits map[string]any `json:"limits,omitempty"`

	// SyncRegistries are the registries the servers sync before the plan,
	// in this order.
	SyncRegistries []string `json:"sync_registries,omitempty"`

	Notifications []NotificationSpec `json:"notifications,omitempty"`

	// Paused stops the runs of the binding; PauseReason says why.
	Paused      bool   `json:"paused,omitempty"`
	PauseReason string `json:"pause_reason,omitempty"`

	// A new value of SyncRequest runs the binding once; a new value of
	// ResumeRequest clears its failures, so a binding stopped by
	// max_failures runs again (design 6b, point 2).
	SyncRequest   string `json:"sync_request,omitempty"`
	ResumeRequest string `json:"resume_request,omitempty"`
	// A new value of PruneGuardedRequest runs a federation Binding once with
	// PruneGuarded: the servers delete and change the resources its runs
	// hold (gitops sync --prune-guarded).
	PruneGuardedRequest string `json:"prune_guarded_request,omitempty"`
}

// RepositorySpec is the Git repository of a binding.
type RepositorySpec struct {
	// Provider is the forge API: forgejo, gitea, github or gitlab; empty
	// guesses it from the host of URL (gitops.DetectProvider).
	Provider string `json:"provider,omitempty"`
	URL      string `json:"url"`
	// Branch follows a branch; Ref pins one revision.
	Branch  string `json:"branch,omitempty"`
	Ref     string `json:"ref,omitempty"`
	Subpath string `json:"subpath,omitempty"`
	// APIURL is the API of a GitHub Enterprise or a GitLab that does not
	// serve it at the root; ProjectPath the project of a GitLab.
	APIURL      string `json:"api_url,omitempty"`
	ProjectPath string `json:"project_path,omitempty"`
	// AuthSecret names the secret with the credential of the repository; its
	// allowed_urls item says where it may be sent.
	AuthSecret string `json:"auth_secret,omitempty"`
	// KnownHosts and CACertPEM are public data, given as they are.
	KnownHosts string `json:"known_hosts,omitempty"`
	CACertPEM  string `json:"ca_cert_pem,omitempty"`
}

// errLocalRepository refuses a repository on the operator's host: the
// author of a Binding would read the Git repositories of the host's
// filesystem (all of it under raw_exec).
var errLocalRepository = errors.New("the repository is on the operator's host (a file:// URL or a local path): norca-gitops reads such repositories only with -allow-file-urls")

// Local reports whether the repository is on the host that fetches it: a
// file:// URL or a local path, which the Git client opens from the
// filesystem. A URL the Git client can't parse is fetched by no one.
func (r *RepositorySpec) Local() bool {
	u, err := transport.ParseURL(r.URL)
	return err == nil && strings.EqualFold(u.Scheme, "file")
}

// PublishedSpec is a published stack of a registry as the source.
type PublishedSpec struct {
	// Source is <namespace>/<name> in the global registry, <name> in
	// another one; Version a constraint (default the newest), Registry the
	// registry (default global).
	Source   string `json:"source"`
	Version  string `json:"version,omitempty"`
	Registry string `json:"registry,omitempty"`
}

// FederationSpec makes the binding the configuration binding of the region:
// it applies the configuration package of the federation, which the servers
// of the region mirror. Only the Binding federation of norca-system takes
// it; the package brings the values of each region.
type FederationSpec struct {
	// TrustedKeys are PEM public keys, public data: the package must be
	// signed for its pair by one of them.
	TrustedKeys []string `json:"trusted_keys"`
	// Adopt lets the package take over resources of the region that no
	// release owns.
	Adopt bool `json:"adopt,omitempty"`
}

// TokensSpec names the secrets of the Norca tokens of the runs.
type TokensSpec struct {
	// Default is the token of every stack without a scoped one.
	Default string `json:"default,omitempty"`
	// Scoped are tokens of the stacks they name (a workbook binding).
	Scoped []ScopedTokenSpec `json:"scoped,omitempty"`
	// Plan is the token of the plans and reads (for = ["plan"] of a
	// workbook's startup configuration).
	Plan string `json:"plan,omitempty"`
}

// ScopedTokenSpec is a token used only for the stacks it names: names or
// patterns of the stacks of the workbook.
type ScopedTokenSpec struct {
	Name   string   `json:"name"`
	Secret string   `json:"secret"`
	Stacks []string `json:"stacks"`
}

// VerifySpec requires a signed commit or tag.
type VerifySpec struct {
	// PublicKeys are armored PGP public keys, public data.
	PublicKeys []string `json:"public_keys"`
}

// WebhookSpec is the webhook of the forge that runs the binding.
type WebhookSpec struct {
	// Secret names the secret whose item KeyItem ("key") is the key of the
	// signatures; the webhook handler reads it per request.
	Secret         string   `json:"secret"`
	Events         []string `json:"events,omitempty"`
	FilterBranches []string `json:"filter_branches,omitempty"`
	FilterTags     []string `json:"filter_tags,omitempty"`
}

// NotificationSpec is an outgoing webhook of the binding's events.
type NotificationSpec struct {
	Name string `json:"name"`
	// URLSecret names the secret whose url item is the URL (it holds the
	// token of a chat webhook); its allowed_urls item says where it may go.
	URLSecret string `json:"url_secret"`
	// Format is json (default), slack or mattermost; Events the events
	// sent (default all).
	Format string   `json:"format,omitempty"`
	Events []string `json:"events,omitempty"`
}

// BindingName is the name of the binding of the object namespace/name in the
// reconciler. Namespace names have no dots, so it is unique.
func BindingName(namespace, name string) string {
	return namespace + "." + name
}

// Validate checks the spec of the Binding namespace/name for an operator of
// localRegion whose workbook bindings live in workbookNamespace: exactly one
// source, a workbook only in workbookNamespace, the region empty or local,
// a federation source only as the Binding federation of norca-system
// (checkFederation), prune_guarded_request only with it, every secret
// below the Binding's own prefix or the shared one, the keys of policy and
// limits known, and the mapped binding as the daemon checks its bindings
// (config.ValidateGitOpsBinding).
func (s *BindingSpec) Validate(namespace, name, localRegion, workbookNamespace string) error {
	sources := 0
	for _, set := range []bool{s.Repository != nil, s.Published != nil, s.Federation != nil} {
		if set {
			sources++
		}
	}

	switch {
	case sources != 1:
		return errors.New("a Binding has exactly one source: repository, published or federation")
	case s.Published != nil && s.Published.Source == "":
		return errors.New("published.source is required: <namespace>/<name> or <name> of a registry")
	case s.Workbook != nil && namespace != workbookNamespace:
		return fmt.Errorf("workbook bindings only in %s: a workbook binding writes into many namespaces", workbookNamespace)
	case s.Region != "" && s.Region != localRegion:
		return fmt.Errorf("region %q is not the local region %q: norca-gitops serves its own region", s.Region, localRegion)
	case s.PruneGuardedRequest != "" && s.Federation == nil:
		return errors.New("prune_guarded_request is a request of a federation Binding: only its runs hold resources")
	}

	if s.Federation != nil {
		if err := s.checkFederation(namespace, name); err != nil {
			return err
		}
	}

	if err := s.checkSecretRefs(name); err != nil {
		return err
	}

	if err := s.checkTokens(); err != nil {
		return err
	}

	if err := s.checkNotifications(); err != nil {
		return err
	}

	if s.Workbook == nil && s.Limits != nil {
		return errors.New("limits is a key of a workbook binding: a stack binding has its policy")
	}

	if _, err := s.TreeLimits(); err != nil {
		return err
	}

	b, err := s.GitOpsBinding(namespace, name)
	if err != nil {
		return err
	}

	// The daemon checks that a webhook has a key; the mapped binding never
	// holds one (GitOpsBinding), so the reference stands in for it here.
	if b.Webhook != nil {
		w := *b.Webhook
		w.SecretKey = s.Webhook.Secret
		b.Webhook = &w
	}

	return config.ValidateGitOpsBinding(&b)
}

// checkFederation checks a federation source: it is the configuration
// binding of the region, the Binding federation of norca-system, whose
// token secret the deployer writes, so tokens.default is required. The
// package brings the values of each region and applies in the region of the
// servers, so the Binding sets no values and no region (the controller puts
// in none for it). Each trusted key is a PEM public key.
func (s *BindingSpec) checkFederation(namespace, name string) error {
	switch {
	case namespace != config.SystemNamespace || name != config.FederationBinding:
		return fmt.Errorf("a federation Binding is named %s in %s, the configuration binding of the region; this one is %s/%s",
			config.FederationBinding, config.SystemNamespace, namespace, name)
	case s.Region != "":
		return errors.New("region: a federation Binding takes no region: the package applies in the region of the servers")
	case s.Values != nil:
		return errors.New("values: a federation Binding takes no values: the package has the values file of each region")
	case s.ValuesSecret != "":
		return errors.New("values_secret: a federation Binding takes no values: the package has the values file of each region")
	case s.KeySecret != "":
		return errors.New("key_secret: a federation Binding takes no values: the package has the values file of each region")
	case s.Tokens == nil || s.Tokens.Default == "":
		return errors.New("tokens.default is required: a federation Binding applies with a management token (the deployer stores one in gitops/federation/token)")
	case len(s.Federation.TrustedKeys) == 0:
		return errors.New("federation.trusted_keys needs at least one PEM public key")
	}

	for i, key := range s.Federation.TrustedKeys {
		if _, err := riggersign.ParsePublicKey([]byte(key)); err != nil {
			return fmt.Errorf("federation.trusted_keys[%d]: %w", i, err)
		}
	}

	return nil
}

// secretRef is a secret reference of the spec and the key it is given at.
type secretRef struct {
	field, path string
	required    bool
}

// secretRefs are the secret references of the spec.
func (s *BindingSpec) secretRefs() []secretRef {
	refs := []secretRef{
		{field: "values_secret", path: s.ValuesSecret},
		{field: "key_secret", path: s.KeySecret},
	}

	if r := s.Repository; r != nil {
		refs = append(refs, secretRef{field: "repository.auth_secret", path: r.AuthSecret})
	}

	if t := s.Tokens; t != nil {
		refs = append(refs, secretRef{field: "tokens.default", path: t.Default}, secretRef{field: "tokens.plan", path: t.Plan})
		for _, st := range t.Scoped {
			refs = append(refs, secretRef{field: fmt.Sprintf("tokens.scoped %q.secret", st.Name), path: st.Secret, required: true})
		}
	}

	if w := s.Webhook; w != nil {
		refs = append(refs, secretRef{field: "webhook.secret", path: w.Secret, required: true})
	}

	for _, n := range s.Notifications {
		refs = append(refs, secretRef{field: fmt.Sprintf("notification %q: url_secret", n.Name), path: n.URLSecret, required: true})
	}

	return refs
}

// checkSecretRefs refuses a secret reference outside the Binding's own
// prefix or the shared one, and a missing one that is required.
func (s *BindingSpec) checkSecretRefs(name string) error {
	for _, ref := range s.secretRefs() {
		switch {
		case ref.path == "" && ref.required:
			return fmt.Errorf("%s is required", ref.field)
		case ref.path == "":
		default:
			if err := CheckSecretRef(name, ref.path); err != nil {
				return fmt.Errorf("%s: %w", ref.field, err)
			}
		}
	}

	return nil
}

// checkTokens checks the scoped tokens as a workbook's startup configuration
// checks its scoped_token blocks; a stack binding has one stack and takes
// the default token only.
func (s *BindingSpec) checkTokens() error {
	t := s.Tokens
	if t == nil {
		return nil
	}

	if s.Workbook == nil {
		switch {
		case len(t.Scoped) > 0:
			return errors.New("tokens.scoped is a key of a workbook binding: a stack binding applies with tokens.default")
		case t.Plan != "":
			return errors.New("tokens.plan is a key of a workbook binding: a stack binding applies with tokens.default")
		}
	}

	seen := map[string]bool{}

	for _, st := range t.Scoped {
		switch {
		case st.Name == "":
			return errors.New("tokens.scoped: a token has a name")
		case seen[st.Name]:
			return fmt.Errorf("tokens.scoped %q: the name is given twice", st.Name)
		case len(st.Stacks) == 0:
			return fmt.Errorf("tokens.scoped %q names the stacks it is used for", st.Name)
		}

		seen[st.Name] = true

		for _, pattern := range st.Stacks {
			if _, err := path.Match(pattern, ""); err != nil {
				return fmt.Errorf("tokens.scoped %q: %q is no pattern", st.Name, pattern)
			}
		}
	}

	return nil
}

// checkNotifications checks the notifications as the daemon checks its own.
func (s *BindingSpec) checkNotifications() error {
	seen := map[string]bool{}

	for _, n := range s.Notifications {
		switch {
		case n.Name == "":
			return errors.New("notification: a name is required")
		case seen[n.Name]:
			return fmt.Errorf("notification %q: the name is given twice", n.Name)
		}

		seen[n.Name] = true

		switch n.Format {
		case "", config.NotificationFormatJSON, config.NotificationFormatSlack, config.NotificationFormatMattermost:
		default:
			return fmt.Errorf("notification %q: format %q is not %s, %s or %s", n.Name, n.Format,
				config.NotificationFormatJSON, config.NotificationFormatSlack, config.NotificationFormatMattermost)
		}

		for _, e := range n.Events {
			if !slices.Contains(config.NotificationEvents, e) {
				return fmt.Errorf("notification %q: event %q is not one of %s", n.Name, e, strings.Join(config.NotificationEvents, ", "))
			}
		}
	}

	return nil
}

// GitOpsBinding maps the spec of the Binding namespace/name onto a binding of
// the reconciler, named BindingName(namespace, name). A stack binding goes
// into namespace; a workbook binding has none. The repository's auth_secret
// keeps its reference: the per-run preparer reads the secret. The webhook has
// no key at all: the daemon's webhook reads Webhook.SecretKey as the key of
// the signatures, and a reference there would be a key anyone who can read
// the Binding knows; the webhook of the operator reads the secret the spec
// names per request. The spec is not changed, and the binding shares no map
// or slice with it.
func (s *BindingSpec) GitOpsBinding(namespace, name string) (config.GitOpsBinding, error) {
	b := config.GitOpsBinding{
		Name:           BindingName(namespace, name),
		Region:         s.Region,
		SyncRegistries: slices.Clone(s.SyncRegistries),
	}

	if s.Values != nil {
		values, _ := cloneValue(s.Values).(map[string]any) // a clone of a map is a map
		b.Values = values
	}

	if s.Workbook != nil {
		b.Tree = &config.GitOpsTree{}
	} else {
		b.Namespace = namespace
	}

	if p := s.Published; p != nil {
		b.Source, b.Version, b.Registry = p.Source, p.Version, p.Registry
	}

	if f := s.Federation; f != nil {
		b.Federation = &config.GitOpsFederation{TrustedKeys: slices.Clone(f.TrustedKeys), Adopt: f.Adopt}
	}

	if r := s.Repository; r != nil {
		if err := r.mapInto(&b); err != nil {
			return config.GitOpsBinding{}, err
		}
	}

	if v := s.Verify; v != nil {
		b.Verify = &config.VerifyConfig{PublicKeys: slices.Clone(v.PublicKeys)}
	}

	if w := s.Webhook; w != nil {
		b.Webhook = &config.WebhookConfig{
			Events:         slices.Clone(w.Events),
			FilterBranches: slices.Clone(w.FilterBranches),
			FilterTags:     slices.Clone(w.FilterTags),
		}
	}

	if s.Policy != nil {
		var p config.GitOpsPolicy
		if err := decodeKnown("policy", s.Policy, &p); err != nil {
			return config.GitOpsBinding{}, err
		}

		b.Policy = &p
	}

	return b, nil
}

// mapInto puts the repository into the block of its provider.
func (r *RepositorySpec) mapInto(b *config.GitOpsBinding) error {
	block := r.Provider
	if block == "" {
		block = gitops.DetectProvider(r.URL)
	}

	repo := config.RepoConfig{
		URL:        r.URL,
		Branch:     r.Branch,
		Ref:        r.Ref,
		Subpath:    r.Subpath,
		AuthSecret: r.AuthSecret,
		KnownHosts: r.KnownHosts,
		CACertPEM:  r.CACertPEM,
	}

	switch {
	case block != "github" && block != "gitlab" && r.APIURL != "":
		return fmt.Errorf("repository.api_url is a key of a github or gitlab repository, not of %s", block)
	case block != "gitlab" && r.ProjectPath != "":
		return fmt.Errorf("repository.project_path is a key of a gitlab repository, not of %s", block)
	}

	switch block {
	case "forgejo":
		b.Forgejo = &repo
	case "gitea":
		b.Gitea = &repo
	case "github":
		b.GitHub = &config.GitHubConfig{RepoConfig: repo, APIURL: r.APIURL}
	case "gitlab":
		b.GitLab = &config.GitLabConfig{RepoConfig: repo, ProjectPath: r.ProjectPath, APIURL: r.APIURL}
	default:
		return fmt.Errorf("repository: unknown provider %q: forgejo, gitea, github or gitlab", r.Provider)
	}

	b.Provider = r.Provider

	return nil
}

// TreeLimits returns the limits of a workbook binding as the limits block of
// a workbook's startup configuration, checked as that block is.
func (s *BindingSpec) TreeLimits() (tree.LimitsConfig, error) {
	var l tree.LimitsConfig
	if s.Limits == nil {
		return l, nil
	}

	if err := decodeKnown("limits", s.Limits, &l); err != nil {
		return tree.LimitsConfig{}, err
	}

	if err := l.Check(); err != nil {
		return tree.LimitsConfig{}, err
	}

	return l, nil
}

// decodeKnown decodes m, a block of the spec, into out, a pointer to a struct
// with yaml tags, as the daemon decodes the block from its configuration;
// a key out has no field for is refused.
func decodeKnown(what string, m map[string]any, out any) error {
	known := map[string]bool{}

	t := reflect.TypeOf(out).Elem()
	for f := range t.Fields() {
		if name, _, _ := strings.Cut(f.Tag.Get("yaml"), ","); name != "" && name != "-" {
			known[name] = true
		}
	}

	for _, key := range slices.Sorted(maps.Keys(m)) {
		if !known[key] {
			return fmt.Errorf("%s: unknown key %q", what, key)
		}

		// Neither block has a setting with a fraction, and the YAML decoder
		// would cut one off without a word (2.5 failures become 2).
		if f, ok := m[key].(float64); ok && f != math.Trunc(f) {
			return fmt.Errorf("%s.%s: %v is no whole number", what, key, f)
		}
	}

	data, err := yaml.Marshal(m)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}

	if err := yaml.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}

	return nil
}

// cloneValue is a deep copy of a value decoded from JSON: maps and lists are
// copied, scalars shared.
func cloneValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		res := make(map[string]any, len(t))
		for k, e := range t {
			res[k] = cloneValue(e)
		}

		return res
	case []any:
		res := make([]any, len(t))
		for i, e := range t {
			res[i] = cloneValue(e)
		}

		return res
	}

	return v
}
