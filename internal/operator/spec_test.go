// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/tree"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// designExample is the Binding of design 5.1 as the spec of its object.
const designExample = `{
  "repository": {
    "provider": "forgejo",
    "url": "https://git.example.com/acme/platform.git",
    "branch": "main",
    "subpath": "cluster-config",
    "auth_secret": "gitops/platform/git",
    "known_hosts": "git.example.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample",
    "ca_cert_pem": ""
  },
  "workbook": {},
  "region": "eu-1",
  "values": {"replicas": 3},
  "values_secret": "gitops/platform/values",
  "key_secret": "gitops/platform/key",
  "tokens": {
    "default": "gitops/platform/token",
    "scoped": [{"name": "apps", "secret": "gitops/platform/token-apps", "stacks": ["workbook-ns-apps"]}],
    "plan": "gitops/platform/token-read"
  },
  "verify": {"public_keys": ["-----BEGIN PGP PUBLIC KEY BLOCK-----..."]},
  "webhook": {"secret": "gitops/platform/webhook", "filter_branches": ["main"]},
  "policy": {"mode": "plan-only", "poll_interval": "60s", "auto_apply": ["job"], "heal": ["variable"],
             "drift_interval": "5m", "prune": false, "max_failures": 3, "window": "Mon-Fri 07:00-19:00 UTC"},
  "limits": {"max_changes": 50, "prune": false, "on_failure": "rollback"},
  "sync_registries": ["global"],
  "notifications": [{"name": "ops", "url_secret": "gitops/platform/chat", "format": "slack",
                     "events": ["failed", "degraded", "drifted"]}],
  "paused": false,
  "pause_reason": "",
  "sync_request": ""
}`

// stackExample is a stack binding of a team's namespace.
const stackExample = `{
  "repository": {"url": "https://github.com/acme/web.git", "branch": "main", "subpath": "stack",
                 "api_url": "https://api.github.com", "auth_secret": "gitops/web/git"},
  "values": {"image": "web:1.2"},
  "tokens": {"default": "gitops/web/token"},
  "policy": {"drift": "heal", "test": "after-apply"}
}`

func decodeSpec(t *testing.T, doc string) *BindingSpec {
	t.Helper()
	var s BindingSpec
	if err := json.Unmarshal([]byte(doc), &s); err != nil {
		t.Fatalf("decoding the spec: %v", err)
	}
	return &s
}

func TestKind(t *testing.T) {
	if got := Kind.String(); got != "gitops.norca.io/Binding" {
		t.Fatalf("Kind = %q, want gitops.norca.io/Binding", got)
	}
}

func TestBindingName(t *testing.T) {
	if got := BindingName("norca-system", "platform"); got != "norca-system.platform" {
		t.Fatalf("BindingName = %q, want norca-system.platform", got)
	}
}

func TestSpec_MapsToGitOpsBinding(t *testing.T) {
	s := decodeSpec(t, designExample)

	b, err := s.GitOpsBinding("norca-system", "platform")
	if err != nil {
		t.Fatalf("GitOpsBinding: %v", err)
	}

	if b.Name != "norca-system.platform" {
		t.Errorf("Name = %q, want norca-system.platform", b.Name)
	}
	if !b.IsTree() {
		t.Errorf("Tree is not set: a workbook binding")
	}
	if b.Namespace != "" {
		t.Errorf("Namespace = %q, want none for a workbook binding", b.Namespace)
	}
	if b.Region != "eu-1" {
		t.Errorf("Region = %q, want eu-1", b.Region)
	}
	if b.Forgejo == nil {
		t.Fatalf("no forgejo block: %+v", b)
	}
	if b.EffectiveProvider() != "forgejo" {
		t.Errorf("provider = %q, want forgejo", b.EffectiveProvider())
	}
	repo := b.Forgejo
	if repo.URL != "https://git.example.com/acme/platform.git" || repo.Branch != "main" || repo.Subpath != "cluster-config" {
		t.Errorf("repository = %+v", repo)
	}
	if repo.AuthSecret != "gitops/platform/git" {
		t.Errorf("auth_secret = %q, want the reference gitops/platform/git", repo.AuthSecret)
	}
	if !strings.HasPrefix(repo.KnownHosts, "git.example.com ssh-ed25519") {
		t.Errorf("known_hosts = %q", repo.KnownHosts)
	}
	if b.Policy == nil || b.Policy.Mode != "plan-only" {
		t.Fatalf("policy = %+v, want mode plan-only", b.Policy)
	}
	if got := b.PollInterval(); got != 60*time.Second {
		t.Errorf("poll interval = %s, want 60s", got)
	}
	if got := b.MaxFailures(); got != 3 {
		t.Errorf("max_failures = %d, want 3", got)
	}
	if b.Policy.AutoApply == nil || len(*b.Policy.AutoApply) != 1 || (*b.Policy.AutoApply)[0] != "job" || len(b.Policy.Heal) != 1 || b.Policy.Heal[0] != "variable" {
		t.Errorf("auto_apply %v, heal %v", b.Policy.AutoApply, b.Policy.Heal)
	}
	if b.Webhook == nil || len(b.Webhook.FilterBranches) != 1 {
		t.Errorf("webhook = %+v, want filter main", b.Webhook)
	}
	if b.Verify == nil || len(b.Verify.PublicKeys) != 1 {
		t.Errorf("verify = %+v", b.Verify)
	}
	if b.Values["replicas"] != float64(3) {
		t.Errorf("values = %v", b.Values)
	}
	if len(b.SyncRegistries) != 1 || b.SyncRegistries[0] != "global" {
		t.Errorf("sync_registries = %v", b.SyncRegistries)
	}

	if err := s.Validate("norca-system", "platform", "eu-1", "norca-system"); err != nil {
		t.Fatalf("Validate of the design example: %v", err)
	}
}

// The binding registered with the reconciler never carries the webhook's
// secret reference where the daemon reads the key of the signatures
// (Webhook.SecretKey): a signature made with the reference as the key would
// verify. The reference stays in the spec, read per request (Task 6).
func TestSpec_WebhookKeyNotInBinding(t *testing.T) {
	s := decodeSpec(t, designExample)

	b, err := s.GitOpsBinding("norca-system", "platform")
	if err != nil {
		t.Fatal(err)
	}

	if b.Webhook == nil || b.Webhook.SecretKey != "" {
		t.Fatalf("webhook = %+v, want one without a key", b.Webhook)
	}

	if s.Webhook.Secret != "gitops/platform/webhook" {
		t.Errorf("the spec lost the reference: %+v", s.Webhook)
	}

	// The binding with a webhook still validates as the daemon's do.
	if err := s.Validate("norca-system", "platform", "eu-1", "norca-system"); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestSpec_MapsStackBinding(t *testing.T) {
	s := decodeSpec(t, stackExample)

	b, err := s.GitOpsBinding("team-a", "web")
	if err != nil {
		t.Fatalf("GitOpsBinding: %v", err)
	}

	if b.Name != "team-a.web" || b.Namespace != "team-a" || b.IsTree() {
		t.Errorf("name %q, namespace %q, tree %v: want team-a.web, team-a, a stack binding", b.Name, b.Namespace, b.IsTree())
	}
	// No provider: the host decides, as for the daemon.
	if b.GitHub == nil || b.EffectiveProvider() != "github" {
		t.Fatalf("want a github block, got %+v", b)
	}
	if b.GitHub.APIURL != "https://api.github.com" || b.GitHub.AuthSecret != "gitops/web/git" {
		t.Errorf("github = %+v", b.GitHub)
	}
	if !b.Heals() || !b.TestsAfterApply() {
		t.Errorf("policy = %+v, want drift heal and test after-apply", b.Policy)
	}

	if err := s.Validate("team-a", "web", "eu-1", "norca-system"); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

// A Binding takes values_files as the daemon's binding does: ${region} and a
// trailing ? are accepted, by the schema and by Validate, and another
// placeholder is refused by both.
func TestSpec_ValuesFilesPlaceholder(t *testing.T) {
	t.Parallel()

	var doc schemaNode
	if err := json.Unmarshal(SchemaJSON, &doc); err != nil {
		t.Fatalf("the schema is no JSON: %v", err)
	}
	item := doc.Properties["spec"].Properties["values_files"].Items
	if item == nil || item.Pattern == "" {
		t.Fatal("the schema has no pattern of values_files")
	}
	pattern := regexp.MustCompile(item.Pattern)

	for _, tc := range []struct {
		entry string
		ok    bool
	}{
		{"regions/${region}.vars.hcl?", true},
		{"regions/${region}.vars.hcl", true},
		{"values/prod.vars.hcl", true},
		{"values/prod.vars.hcl?", true},
		{"regions/${zone}.vars.hcl", false},
		{"regions/$region.vars.hcl", false},
		{"values/prod.yaml", false},
		{"values/prod.vars.hcl??", false},
		{"./values/prod.vars.hcl", true},
		{"values/./prod.vars.hcl", true},
		{"values/prod.vars.hcl/.", false},
		{"values/prod.vars.hcl/.?", false},
		{"values/prod.vars.hcl/./.", false},
		{".values/.prod.vars.hcl", true},
		{".../prod.vars.hcl", true},
		{"../prod.vars.hcl", false},
		{"/etc/prod.vars.hcl", false},
		{"values/../../prod.vars.hcl", false},
		{"values/../prod.vars.hcl", false},
		{"${region}/../prod.vars.hcl", false},
		{"values/..", false},
		{"values//prod.vars.hcl", false},
		{"values/${region}/prod.vars.hcl?", true},
	} {
		t.Run(tc.entry, func(t *testing.T) {
			t.Parallel()

			if got := pattern.MatchString(tc.entry); got != tc.ok {
				t.Errorf("the schema matches it: %t, want %t", got, tc.ok)
			}

			s := decodeSpec(t, stackExample)
			s.ValuesFiles = []string{"values/base.vars.hcl", tc.entry}
			err := s.Validate("team-a", "web", "eu-1", "norca-system")
			if (err == nil) != tc.ok {
				t.Fatalf("Validate: %v, want ok %t", err, tc.ok)
			}
			if err != nil && !strings.Contains(err.Error(), fmt.Sprintf("gitops binding team-a.web: values file %q", tc.entry)) {
				t.Fatalf("Validate: %v, want the binding and the entry named", err)
			}
			if !tc.ok {
				return
			}

			b, err := s.GitOpsBinding("team-a", "web")
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(b.ValuesFiles, s.ValuesFiles) {
				t.Fatalf("values_files %q, want %q", b.ValuesFiles, s.ValuesFiles)
			}
			b.ValuesFiles[0] = "changed.vars.hcl"
			if s.ValuesFiles[0] != "values/base.vars.hcl" {
				t.Fatal("the binding shares values_files with the spec")
			}
		})
	}
}

// The pattern of values_files in the schema and the check of the daemon
// (config.ValuesFile) take the same entries: every entry of up to five
// pieces that a path, the placeholder and the suffix are made of.
func TestSpec_ValuesFilesPatternIsTheGoCheck(t *testing.T) {
	t.Parallel()

	var doc schemaNode
	if err := json.Unmarshal(SchemaJSON, &doc); err != nil {
		t.Fatalf("the schema is no JSON: %v", err)
	}
	pattern := regexp.MustCompile(doc.Properties["spec"].Properties["values_files"].Items.Pattern)

	pieces := []string{"a", ".", "..", "/", "$", "{", "}", "?", " ", config.RegionPlaceholder, ".vars.hcl"}
	entries := []string{""}
	for range 5 {
		longer := make([]string, 0, len(entries)*len(pieces))
		for _, e := range entries {
			for _, p := range pieces {
				longer = append(longer, e+p)
			}
		}
		entries = longer

		for _, entry := range entries {
			_, _, err := config.ValuesFile(entry, "eu-1")
			if schema, goCheck := pattern.MatchString(entry), err == nil; schema != goCheck {
				t.Errorf("%q: the schema takes it: %t, the Go check: %t (%v)", entry, schema, goCheck, err)
			}
		}
	}
}

func TestSpec_MapsPublishedBinding(t *testing.T) {
	s := decodeSpec(t, `{"published": {"source": "norca/nats", "version": "~> 0.3", "registry": "global"},
		"tokens": {"default": "gitops/nats/token"}}`)

	b, err := s.GitOpsBinding("team-a", "nats")
	if err != nil {
		t.Fatalf("GitOpsBinding: %v", err)
	}
	if b.Source != "norca/nats" || b.Version != "~> 0.3" || b.Registry != "global" || !b.IsSource() {
		t.Errorf("binding = %+v", b)
	}
	if _, repo := b.RepoBlock(); repo != nil {
		t.Errorf("a published binding has no repository block: %+v", repo)
	}
	if err := s.Validate("team-a", "nats", "", "norca-system"); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestSpec_Validate(t *testing.T) {
	tests := []struct {
		name      string
		doc       string
		namespace string
		edit      func(s *BindingSpec)
		wantErr   string
	}{
		{name: "design example", doc: designExample},
		{name: "workbook outside norca-system", doc: designExample, namespace: "team-a",
			wantErr: "workbook bindings only in norca-system"},
		{name: "region other than the local one", doc: designExample,
			edit:    func(s *BindingSpec) { s.Region = "other" },
			wantErr: `region "other"`},
		{name: "region empty", doc: designExample, edit: func(s *BindingSpec) { s.Region = "" }},
		{name: "two sources", doc: designExample,
			edit:    func(s *BindingSpec) { s.Published = &PublishedSpec{Source: "norca/nats"} },
			wantErr: "exactly one source"},
		{name: "no source", doc: designExample,
			edit:    func(s *BindingSpec) { s.Repository = nil },
			wantErr: "exactly one source"},
		{name: "published without source", doc: stackExample, namespace: "team-a",
			edit:    func(s *BindingSpec) { s.Repository, s.Published = nil, &PublishedSpec{Version: "1.0"} },
			wantErr: "published.source"},
		{name: "unknown policy key", doc: designExample,
			edit:    func(s *BindingSpec) { s.Policy["foo"] = true },
			wantErr: `policy: unknown key "foo"`},
		{name: "policy value of a wrong type", doc: designExample,
			edit:    func(s *BindingSpec) { s.Policy["max_failures"] = "three" },
			wantErr: "policy"},
		{name: "policy value with a fraction", doc: designExample,
			edit:    func(s *BindingSpec) { s.Policy["max_failures"] = 2.5 },
			wantErr: "policy"},
		{name: "unknown limits key", doc: designExample,
			edit:    func(s *BindingSpec) { s.Limits["max_change"] = 3 },
			wantErr: `limits: unknown key "max_change"`},
		{name: "limits value refused", doc: designExample,
			edit:    func(s *BindingSpec) { s.Limits["on_failure"] = "ignore" },
			wantErr: "limits.on_failure"},
		{name: "limits of a stack binding", doc: stackExample, namespace: "team-a",
			edit:    func(s *BindingSpec) { s.Limits = map[string]any{"max_changes": 3} },
			wantErr: "limits is a key of a workbook binding"},
		{name: "scoped tokens of a stack binding", doc: stackExample, namespace: "team-a",
			edit: func(s *BindingSpec) {
				s.Tokens.Scoped = []ScopedTokenSpec{{Name: "x", Secret: "gitops/web/x", Stacks: []string{"a"}}}
			},
			wantErr: "tokens.scoped is a key of a workbook binding"},
		{name: "scoped token without stacks", doc: designExample,
			edit:    func(s *BindingSpec) { s.Tokens.Scoped[0].Stacks = nil },
			wantErr: `tokens.scoped "apps"`},
		{name: "policy refused by the binding checks", doc: designExample,
			edit:    func(s *BindingSpec) { s.Policy["mode"] = "sometimes" },
			wantErr: `policy mode "sometimes"`},
		{name: "auth secret of another binding", doc: designExample,
			edit:    func(s *BindingSpec) { s.Repository.AuthSecret = "gitops/other/git" },
			wantErr: "repository.auth_secret"},
		{name: "token outside gitops", doc: designExample,
			edit:    func(s *BindingSpec) { s.Tokens.Default = "secrets/x" },
			wantErr: "tokens.default"},
		{name: "scoped token secret leaves the prefix", doc: designExample,
			edit:    func(s *BindingSpec) { s.Tokens.Scoped[0].Secret = "gitops/platform/../other/t" },
			wantErr: `tokens.scoped "apps".secret`},
		{name: "values secret absolute", doc: designExample,
			edit:    func(s *BindingSpec) { s.ValuesSecret = "/gitops/platform/values" },
			wantErr: "values_secret"},
		{name: "key secret of another binding", doc: designExample,
			edit:    func(s *BindingSpec) { s.KeySecret = "gitops/other/key" },
			wantErr: "key_secret"},
		{name: "webhook secret of another binding", doc: designExample,
			edit:    func(s *BindingSpec) { s.Webhook.Secret = "gitops/other/webhook" },
			wantErr: "webhook.secret"},
		{name: "webhook without a secret", doc: designExample,
			edit:    func(s *BindingSpec) { s.Webhook.Secret = "" },
			wantErr: "webhook.secret"},
		{name: "notification url secret of another binding", doc: designExample,
			edit:    func(s *BindingSpec) { s.Notifications[0].URLSecret = "gitops/other/chat" },
			wantErr: `notification "ops"`},
		{name: "notification without url secret", doc: designExample,
			edit:    func(s *BindingSpec) { s.Notifications[0].URLSecret = "" },
			wantErr: `notification "ops"`},
		{name: "notification format unknown", doc: designExample,
			edit:    func(s *BindingSpec) { s.Notifications[0].Format = "teams" },
			wantErr: `format "teams"`},
		{name: "notification event unknown", doc: designExample,
			edit:    func(s *BindingSpec) { s.Notifications[0].Events = []string{"exploded"} },
			wantErr: `event "exploded"`},
		{name: "notification name twice", doc: designExample,
			edit:    func(s *BindingSpec) { s.Notifications = append(s.Notifications, s.Notifications[0]) },
			wantErr: "given twice"},
		{name: "shared secret allowed", doc: designExample,
			edit: func(s *BindingSpec) { s.Repository.AuthSecret = "gitops/shared/git" }},
		{name: "unknown provider", doc: designExample,
			edit:    func(s *BindingSpec) { s.Repository.Provider = "bitbucket" },
			wantErr: `provider "bitbucket"`},
		{name: "api_url of a forgejo repository", doc: designExample,
			edit:    func(s *BindingSpec) { s.Repository.APIURL = "https://git.example.com/api" },
			wantErr: "api_url"},
		{name: "project_path of a github repository", doc: stackExample, namespace: "team-a",
			edit:    func(s *BindingSpec) { s.Repository.ProjectPath = "acme/web" },
			wantErr: "project_path"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := decodeSpec(t, tt.doc)
			if tt.edit != nil {
				tt.edit(s)
			}
			namespace, name := "norca-system", "platform"
			if tt.namespace != "" {
				namespace = tt.namespace
			}
			if tt.doc == stackExample {
				name = "web"
			}

			err := s.Validate(namespace, name, "eu-1", "norca-system")

			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("Validate: %v", err)
			case tt.wantErr != "" && err == nil:
				t.Fatalf("Validate passed, want an error with %q", tt.wantErr)
			case tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr):
				t.Fatalf("Validate: %v, want an error with %q", err, tt.wantErr)
			}
		})
	}
}

// schemaNode is the part of a JSON Schema the mirror test reads.
type schemaNode struct {
	Properties map[string]*schemaNode `json:"properties"`
	Items      *schemaNode            `json:"items"`
	Pattern    string                 `json:"pattern"`
	Enum       []string               `json:"enum"`
}

// tagNames are the names of the fields of t in its tag key.
func tagNames(t reflect.Type, key string) []string {
	var names []string
	for f := range t.Fields() {
		if name, _, _ := strings.Cut(f.Tag.Get(key), ","); name != "" && name != "-" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// assertMirrors fails when the properties of node are not the JSON fields of
// t, for t and the struct types below it.
func assertMirrors(t *testing.T, at string, node *schemaNode, typ reflect.Type) {
	t.Helper()
	for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice {
		typ = typ.Elem()
		if node.Items != nil {
			node = node.Items
		}
	}
	if typ.Kind() != reflect.Struct {
		return
	}
	if got, want := slices.Sorted(maps.Keys(node.Properties)), tagNames(typ, "json"); !slices.Equal(got, want) {
		t.Errorf("%s: schema properties %v, fields %v", at, got, want)
	}
	for f := range typ.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if child := node.Properties[name]; child != nil {
			assertMirrors(t, at+"."+name, child, f.Type)
		}
	}
}

// patterns are the patterns of node and the nodes below it.
func patterns(node *schemaNode) []string {
	var res []string
	if node.Pattern != "" {
		res = append(res, node.Pattern)
	}
	if node.Items != nil {
		res = append(res, patterns(node.Items)...)
	}
	for _, child := range node.Properties {
		res = append(res, patterns(child)...)
	}
	return res
}

func TestSchema_MirrorsSpec(t *testing.T) {
	var doc schemaNode
	if err := json.Unmarshal(SchemaJSON, &doc); err != nil {
		t.Fatalf("the schema is no JSON: %v", err)
	}
	spec := doc.Properties["spec"]
	if spec == nil {
		t.Fatal("the schema has no spec")
	}

	assertMirrors(t, "spec", spec, reflect.TypeFor[BindingSpec]())

	// Policy and limits are maps in the spec, decoded as the daemon's blocks.
	if got, want := slices.Sorted(maps.Keys(spec.Properties["policy"].Properties)), tagNames(reflect.TypeFor[config.GitOpsPolicy](), "yaml"); !slices.Equal(got, want) {
		t.Errorf("spec.policy: schema properties %v, keys of the policy %v", got, want)
	}
	if got, want := slices.Sorted(maps.Keys(spec.Properties["limits"].Properties)), tagNames(reflect.TypeFor[tree.LimitsConfig](), "yaml"); !slices.Equal(got, want) {
		t.Errorf("spec.limits: schema properties %v, keys of the limits %v", got, want)
	}

	events := spec.Properties["notifications"].Items.Properties["events"].Items.Enum
	if !slices.Equal(events, config.NotificationEvents) {
		t.Errorf("notification events %v, want %v", events, config.NotificationEvents)
	}

	// Every secret reference has the pattern CheckSecretRef checks; the
	// pattern of values_files is no secret's (TestSpec_ValuesFilesPlaceholder).
	delete(spec.Properties, "values_files")
	found := patterns(spec)
	if len(found) != 8 {
		t.Errorf("%d secret patterns in the schema, want 8 (auth, values, key, default, scoped, plan, webhook, url)", len(found))
	}
	for _, p := range found {
		if p != refPattern {
			t.Errorf("schema pattern %q, want %q", p, refPattern)
		}
	}
}

// The operator runs in the cluster: it has no SSH agent, and nobody renews a certificate for
// it. The schema refuses both keys of a login with them, as each key that it does not know.
func TestSchema_NoAgentAndNoCertificate(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(SchemaJSON, &doc); err != nil {
		t.Fatal(err)
	}
	var walk func(at string, node any)
	walk = func(at string, node any) {
		m, _ := node.(map[string]any)
		properties, _ := m["properties"].(map[string]any)
		if more, ok := m["additionalProperties"].(bool); properties != nil && (!ok || more) {
			t.Errorf("%s takes keys that it does not know", at)
		}
		for name, child := range properties {
			if name == "ssh_agent" || name == "ssh_certificate_path" {
				t.Errorf("%s has %s", at, name)
			}
			walk(at+"."+name, child)
		}
		if items := m["items"]; items != nil {
			walk(at+"[]", items)
		}
	}
	walk("spec", doc["properties"].(map[string]any)["spec"])
}

func TestSpec_ValidateDoesNotChangeTheSpec(t *testing.T) {
	s := decodeSpec(t, designExample)
	before, _ := json.Marshal(s)

	if err := s.Validate("norca-system", "platform", "eu-1", "norca-system"); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	after, _ := json.Marshal(s)
	if string(before) != string(after) {
		t.Fatalf("Validate changed the spec:\n%s\n%s", before, after)
	}
}

func TestRepositorySpec_Local(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		url   string
		local bool
	}{
		{"file:///srv/git/platform.git", true},
		{"FILE:///srv/git/platform.git", true},
		{"/srv/git/platform.git", true},
		{"./platform.git", true},
		{"https://git.example.com/acme/platform.git", false},
		{"ssh://git@git.example.com/acme/platform.git", false},
		{"git@git.example.com:acme/platform.git", false},
		{"git://git.example.com/acme/platform.git", false},
	} {
		t.Run(tc.url, func(t *testing.T) {
			t.Parallel()

			if got := (&RepositorySpec{URL: tc.url}).Local(); got != tc.local {
				t.Fatalf("Local() = %t, want %t", got, tc.local)
			}
		})
	}
}
