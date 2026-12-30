// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestGitOpsConfigYAML(t *testing.T) {
	yamlData := `
metadata:
  name: "test-cluster"
rigger:
  gitops:
    enabled: true
    debounce_duration: "5s"
    bindings:
      - name: "platform"
        namespace: "platform"
        region: "eu-1"
        forgejo:
          url: "https://forgejo.internal/org/repo.git"
          branch: "main"
          subpath: "stacks/platform"
        webhook:
          secret_key: "my-secret"
          events: ["push"]
        values:
          replicas: 3
        policy:
          mode: plan-only
          prune: true
`
	var plan DeploymentPlan
	if err := yaml.Unmarshal([]byte(yamlData), &plan); err != nil {
		t.Fatalf("failed to decode YAML: %v", err)
	}

	bindings := plan.AllGitOpsBindings()
	if len(bindings) != 1 {
		t.Fatalf("expected 1 binding, got %d", len(bindings))
	}
	b := bindings[0]
	if b.Name != "platform" || b.Namespace != "platform" || b.Region != "eu-1" {
		t.Errorf("got %+v", b)
	}
	if b.EffectiveProvider() != "forgejo" {
		t.Errorf("expected provider forgejo, got %s", b.EffectiveProvider())
	}
	if b.EffectiveRepo().URL != "https://forgejo.internal/org/repo.git" || b.EffectiveRepo().Subpath != "stacks/platform" {
		t.Errorf("unexpected repo: %+v", b.EffectiveRepo())
	}
	if b.Values["replicas"] != 3 {
		t.Errorf("expected replicas 3, got %v", b.Values["replicas"])
	}
	if !b.PlanOnly() || !b.Prune() {
		t.Errorf("policy %+v", b.Policy)
	}
}

func TestGitOpsConfigHCL(t *testing.T) {
	hclData := `
metadata {
  name = "test-cluster"
}
rigger {
  gitops {
    enabled = true
    binding {
      name      = "github-frontend"
      namespace = "web"
      github {
        url     = "https://github.com/org/frontend.git"
        branch  = "release"
        subpath = "stack"
      }
      webhook {
        secret_key = "gh-secret"
        events     = ["push", "release"]
      }
      values {
        env = "production"
      }
      policy {
        mode  = "plan-only"
        prune = true
      }
    }
  }
}
`
	var plan DeploymentPlan
	if err := decodeHCL([]byte(hclData), "", &plan); err != nil {
		t.Fatalf("failed to decode HCL: %v", err)
	}

	bindings := plan.AllGitOpsBindings()
	if len(bindings) != 1 {
		t.Fatalf("expected 1 binding, got %d", len(bindings))
	}
	b := bindings[0]
	if b.Name != "github-frontend" || b.Namespace != "web" {
		t.Errorf("got %+v", b)
	}
	if b.EffectiveProvider() != "github" {
		t.Errorf("expected provider github, got %s", b.EffectiveProvider())
	}
	if b.EffectiveRepo().URL != "https://github.com/org/frontend.git" {
		t.Errorf("unexpected repo URL: %s", b.EffectiveRepo().URL)
	}
	if b.Values["env"] != "production" {
		t.Errorf("values %v", b.Values)
	}
	if !b.PlanOnly() || !b.Prune() {
		t.Errorf("policy %+v", b.Policy)
	}
}

func writePlan(t *testing.T, name, gitops string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	head := "inventory:\n  masters:\n    - host: 10.0.0.1\n"
	if strings.HasSuffix(name, ".hcl") {
		head = "inventory {\n  masters {\n    host = \"10.0.0.1\"\n  }\n}\n"
	}
	if err := os.WriteFile(path, []byte(head+gitops), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestGitOpsLabelledBindingsHCL(t *testing.T) {
	plan, err := LoadFromFile(writePlan(t, "p.hcl", `
rigger {
  gitops {
    enabled = true
    binding "payment" {
      namespace = "shop"
      forgejo {
        url = "https://f.example/o/r.git"
      }
      webhook {
        secret_key = "s"
        events     = ["push"]
      }
      verify {
        public_keys = ["KEY"]
      }
      values = {
        replicas = 5
      }
    }
    binding "orders" {
      gitea {
        url = "https://g.example/o/r.git"
      }
      policy {
        mode          = "plan-only"
        poll_interval = "off"
      }
    }
  }
}
`))
	if err != nil {
		t.Fatal(err)
	}
	b := plan.AllGitOpsBindings()
	if len(b) != 2 || b[0].Name != "payment" || b[1].Name != "orders" {
		t.Fatalf("got %+v", b)
	}
	if b[0].Namespace != "shop" || b[0].Webhook.SecretKey != "s" || b[0].PlanOnly() || b[0].Prune() {
		t.Fatalf("got %+v", b[0])
	}
	if b[1].EffectiveProvider() != "gitea" || b[1].EffectiveRepo().URL != "https://g.example/o/r.git" || !b[1].PlanOnly() {
		t.Fatalf("got %+v", b[1])
	}
}

// The label of a binding or a notification may be the name of one of its
// keys: binding "github" { github { ... } } is the binding github, not an
// unlabelled binding whose key github is given twice.
func TestGitOpsLabelsThatAreKeyNames(t *testing.T) {
	for _, label := range []string{"name", "namespace", "region", "values", "provider", "forgejo", "gitea", "github", "gitlab", "webhook", "verify", "policy"} {
		t.Run(label, func(t *testing.T) {
			repo := "    forgejo {\n      url = \"https://f.example/o/r.git\"\n    }\n"
			if label == "github" {
				repo = "    github {\n      url = \"https://github.com/o/r.git\"\n    }\n"
			}
			plan, err := LoadFromFile(writePlan(t, "p.hcl", "gitops {\n  enabled = true\n  binding \""+label+"\" {\n"+repo+
				"    policy {\n      mode = \"plan-only\"\n      poll_interval = \"off\"\n    }\n  }\n  notification \""+label+"\" {\n    url = \"https://hooks.example/x\"\n  }\n}\n"))
			if err != nil {
				t.Fatal(err)
			}
			b := plan.AllGitOpsBindings()
			if len(b) != 1 || b[0].Name != label || b[0].EffectiveRepo().URL == "" || !b[0].PlanOnly() {
				t.Fatalf("got %+v", b)
			}
			n := plan.GitOps.AllNotifications()
			if len(n) != 1 || n[0].Name != label || n[0].URL != "https://hooks.example/x" {
				t.Fatalf("got %+v", n)
			}
		})
	}

	// A notification named after its only key.
	plan, err := LoadFromFile(writePlan(t, "p.hcl", "gitops {\n  enabled = true\n  notification \"url\" {\n    url = \"https://hooks.example/x\"\n  }\n}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if n := plan.GitOps.AllNotifications(); len(n) != 1 || n[0].Name != "url" {
		t.Fatalf("got %+v", n)
	}

	// An unlabelled block keeps its name key.
	plan, err = LoadFromFile(writePlan(t, "p.hcl", "gitops {\n  enabled = true\n  binding {\n    name = \"a\"\n"+
		"    forgejo {\n      url = \"https://f.example/o/r.git\"\n    }\n    policy {\n      mode = \"plan-only\"\n      poll_interval = \"off\"\n    }\n  }\n}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if b := plan.AllGitOpsBindings(); len(b) != 1 || b[0].Name != "a" {
		t.Fatalf("got %+v", b)
	}
}

// A rigger section may hold bindings only: the stack of the plan and the
// stacks of repositories are apart.
func TestGitOpsUnderRiggerNeedsNoStackOfThePlan(t *testing.T) {
	plan, err := LoadFromFile(writePlan(t, "p.yaml", `rigger:
  gitops:
    enabled: true
    bindings:
      - name: a
        forgejo:
          url: https://f.example/o/r.git
        policy:
          mode: plan-only
          poll_interval: "off"
`))
	if err != nil {
		t.Fatal(err)
	}
	if plan.Rigger.HasStack() || len(plan.AllGitOpsBindings()) != 1 {
		t.Fatalf("got %+v", plan.Rigger)
	}

	// A setting of the stack of the plan without that stack is still an error.
	_, err = LoadFromFile(writePlan(t, "p.yaml", `rigger:
  prune: true
  gitops:
    enabled: true
`))
	if err == nil || !strings.Contains(err.Error(), "stack or stack_dir is required") {
		t.Fatalf("got %v", err)
	}
}

// The bindings of rigger.gitops come before those of the top-level gitops;
// a setting of the daemon comes from the block that sets it.
func TestGitOpsBothPlaces(t *testing.T) {
	plan, err := LoadFromFile(writePlan(t, "p.yaml", `rigger:
  gitops:
    enabled: true
    debounce_duration: 2s
    bindings:
      - name: a
        forgejo: {url: "https://f.example/o/a.git"}
        policy: {mode: plan-only, poll_interval: "off"}
gitops:
  enabled: true
  bindings:
    - name: b
      forgejo: {url: "https://f.example/o/b.git"}
      policy: {mode: plan-only, poll_interval: "off"}
`))
	if err != nil {
		t.Fatal(err)
	}
	b := plan.AllGitOpsBindings()
	if len(b) != 2 || b[0].Name != "a" || b[1].Name != "b" {
		t.Fatalf("got %+v", b)
	}
	if plan.GitOpsDebounce() != 2*time.Second {
		t.Fatalf("debounce %s", plan.GitOpsDebounce())
	}
}

func TestGitOpsDisabledHasNoBindings(t *testing.T) {
	plan, err := LoadFromFile(writePlan(t, "p.yaml", `gitops:
  enabled: false
  bindings:
    - name: a
      forgejo:
        url: https://f.example/o/r.git
`))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(plan.AllGitOpsBindings()); n != 0 {
		t.Fatalf("%d bindings", n)
	}
}

// The workbook of the plan and a binding can both be there, and a binding may have the name workbook.
func TestWorkbookBinding(t *testing.T) {
	const binding = "gitops:\n  enabled: true\n  bindings:\n    - name: workbook\n" +
		"      forgejo: {url: \"https://f.example/o/b.git\"}\n      policy: {mode: plan-only}\n"
	for text, has := range map[string]bool{binding: false, binding + "workbook: {path: a}\n": true} {
		plan, err := LoadFromFile(writePlan(t, "p.yaml", text))
		if err != nil || (plan.WorkbookBinding() != nil) != has {
			t.Fatalf("%v, %v", err, plan.WorkbookBinding())
		}
		if all := plan.AllGitOpsBindings(); len(all) != 1 || all[0].Name != "workbook" {
			t.Errorf("the bindings are %+v", all)
		}
	}
	if gitOpsNameRe.MatchString(WorkbookStatus) {
		t.Errorf("a binding can have the name %s, and then the workbook has its pause", WorkbookStatus)
	}
	for text, want := range map[string]GitOpsBinding{
		"{path: a}": {Region: "eu", Policy: &GitOpsPolicy{Mode: GitOpsModeApply}},
		"{path: a, region: us, mode: plan-only, prune: true, prune_data: true}": {Region: "us", Policy: &GitOpsPolicy{Mode: GitOpsModePlanOnly, Prune: true, PruneData: true}},
	} {
		plan, err := LoadFromFile(writePlan(t, "p.yaml", "metadata: {name: x, region: eu}\nworkbook: "+text+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		if b := plan.WorkbookBinding(); b.Name != WorkbookStatus || !b.IsTree() || b.Region != want.Region || !reflect.DeepEqual(b.Policy, want.Policy) {
			t.Errorf("%s: %+v, %+v", text, b, b.Policy)
		}
	}
}

func TestGitOpsValidation(t *testing.T) {
	bind := func(rest string) string {
		return "gitops:\n  enabled: true\n  bindings:\n" + rest
	}
	planOnly := "      policy:\n        mode: plan-only\n"
	good := "    - name: a\n      forgejo:\n        url: https://f/o/r.git\n      verify:\n        public_keys: [KEY]\n" + planOnly
	for name, tc := range map[string]struct{ plan, want string }{
		"a name of our own": {bind(strings.Replace(good, "name: a", "name: "+WorkbookStatus, 1)), "is invalid"},
		"no name":           {bind("    - forgejo:\n        url: https://f/o/r.git\n" + planOnly), "binding name"},
		"no provider":       {bind("    - name: a\n" + planOnly), "exactly one"},
		"two blocks":        {bind("    - name: a\n      forgejo:\n        url: u\n      gitea:\n        url: u\n" + planOnly), "exactly one"},
		"no url":            {bind("    - name: a\n      forgejo:\n        branch: main\n" + planOnly), "url"},
		"duplicate":         {bind(good + good), "duplicate"},
		"subpath":           {bind("    - name: a\n      forgejo:\n        url: u\n        subpath: ../x\n" + planOnly), "leaves"},
		"no secret":         {bind(good + "      webhook:\n        events: [push]\n"), "secret_key"},
		"pattern":           {bind(good + "      webhook:\n        secret_key: s\n        filter_branches: ['[']\n"), "invalid filter"},
		// Webhook settings that can never fire (review G6.6).
		"event":            {bind(good + "      webhook:\n        secret_key: s\n        events: [pushes]\n"), `webhook event "pushes" is not push or release`},
		"release, no tags": {bind(good + "      webhook:\n        secret_key: s\n        events: [release]\n"), "the release event needs filter_tags"},
		"debounce":         {"gitops:\n  enabled: true\n  debounce_duration: soon\n", "debounce_duration"},
		"mode":             {bind("    - name: a\n      forgejo:\n        url: u\n      policy:\n        mode: dry-run\n"), `mode "dry-run"`},
		"poll":             {bind("    - name: a\n      forgejo:\n        url: u\n" + planOnly + "        poll_interval: 2s\n"), `poll_interval "2s": a duration of at least 10s`},
		"poll text":        {bind("    - name: a\n      forgejo:\n        url: u\n" + planOnly + "        poll_interval: often\n"), `poll_interval "often"`},
		"failures":         {bind("    - name: a\n      forgejo:\n        url: u\n" + planOnly + "        max_failures: -1\n"), "max_failures can't be negative"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := LoadFromFile(writePlan(t, "p.yaml", tc.plan))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

// The secrets of a binding are never generated: apply resolves them as
// secrets only and gitops run and the daemon have no value apply made, so
// a generated form there is refused when the plan loads, not used as the
// literal text or failing every run (review of fix/review-2026-12-01, B3
// and B11).
func TestGitOpsBindingSecretsAreNotGenerated(t *testing.T) {
	head := "gitops:\n  enabled: true\n  bindings:\n    - name: a\n      policy:\n        mode: plan-only\n        poll_interval: 'off'\n"
	repo := func(key, value string) string {
		return head + "      forgejo:\n        url: https://f/o/r.git\n        " + key + ": \"" + value + "\"\n"
	}
	verified := head + "      forgejo:\n        url: https://f/o/r.git\n      verify:\n"
	for name, tc := range map[string]struct{ plan, want string }{
		"auth_secret":     {repo("auth_secret", "!generate:tok"), `auth_secret: "!generate:tok": a generated value`},
		"ssh_private_key": {repo("ssh_private_key", "!nkey-seed:k"), `ssh_private_key: "!nkey-seed:k": a generated value`},
		"known_hosts":     {repo("known_hosts", "!generate:h"), `known_hosts: "!generate:h": a generated value`},
		"ca_cert_pem":     {repo("ca_cert_pem", "!nkey-public:c"), `ca_cert_pem: "!nkey-public:c": a generated value`},
		"secret_key": {verified + "        public_keys: [KEY]\n      webhook:\n        secret_key: \"!generate:hook\"\n",
			`webhook.secret_key: "!generate:hook": a generated value`},
		"public_keys": {verified + "        public_keys: [\"!generate:k\"]\n", `verify.public_keys: "!generate:k": a generated value`},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadFromFile(writePlan(t, "p.yaml", tc.plan)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}

	// A notification URL is an http(s) URL unless it is !enc: or !file:,
	// so a generated form is refused there already, in a plan and in the
	// watch block of a workbook.
	notes := "gitops:\n  enabled: true\n  notifications:\n    - name: ops\n      url: \"!generate:hook\"\n"
	if _, err := LoadFromFile(writePlan(t, "n.yaml", notes)); err == nil || !strings.Contains(err.Error(), "an http or https URL") {
		t.Fatalf("notification of a plan: %v", err)
	}
	_, _, err := ResolveGitOps(t.TempDir(), nil, []GitOpsNotification{{Name: "ops", URL: "!generate:hook"}},
		func(v string) (string, error) { return v, nil })
	if err == nil || !strings.Contains(err.Error(), "an http or https URL") {
		t.Fatalf("notification of a watch block: %v", err)
	}
}

// A binding without a verify block sends its stack unsigned to the servers:
// to apply it, and to plan it when a webhook or the poll runs it. Whether
// the servers evaluate stacks in a process of their own (Rigger 4.6d-4) is
// known only when the binding runs, so validation takes such a binding and
// warns of the rule; a plan run only by hand, a signed binding and a
// published stack are not warned about.
func TestGitOpsUnverifiedBindingsWarn(t *testing.T) {
	head := "gitops:\n  enabled: true\n  bindings:\n    - name: a\n      forgejo:\n        url: https://f/o/r.git\n"
	verify := "      verify:\n        public_keys: [KEY]\n"
	hook := "      webhook:\n        secret_key: s\n"
	apply := []string{"gitops binding a: mode apply needs a verify block with public_keys", "unless the servers evaluate stacks in a process of their own",
		"GET /v1/rigger/info", "checked when the binding runs"}
	unattended := []string{"gitops binding a: a plan-only binding that a webhook or the poll runs needs a verify block", "process of their own", "checked when the binding runs"}
	for name, tc := range map[string]struct {
		rest string
		want []string
	}{
		"the default mode without verify":  {"", apply},
		"apply without verify":             {"      policy:\n        mode: apply\n", apply},
		"apply with verify turned off":     {"      policy:\n        mode: apply\n      verify:\n        enabled: false\n        public_keys: [KEY]\n", apply},
		"the default mode with verify":     {verify, nil},
		"apply with verify":                {verify + "      policy:\n        mode: apply\n        prune: true\n", nil},
		"plan-only, polled, no verify":     {"      policy:\n        mode: plan-only\n", unattended},
		"plan-only with verify turned off": {"      policy:\n        mode: plan-only\n      verify:\n        enabled: false\n", unattended},
		"plan-only, a webhook, no verify":  {hook + "      policy:\n        mode: plan-only\n        poll_interval: \"off\"\n", unattended},
		"plan-only by hand, no verify":     {"      policy:\n        mode: plan-only\n        poll_interval: \"off\"\n", nil},
		"plan-only with verify":            {verify + hook + "      policy:\n        mode: plan-only\n", nil},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := LoadFromFile(writePlan(t, "p.yaml", head+tc.rest))
			if err != nil {
				t.Fatal(err)
			}
			warnings := strings.Join(p.Warnings(), "\n")
			if tc.want == nil {
				if strings.Contains(warnings, "gitops binding") {
					t.Fatalf("warned: %s", warnings)
				}
				return
			}
			for _, want := range tc.want {
				if !strings.Contains(warnings, want) {
					t.Errorf("%q is not in: %s", want, warnings)
				}
			}
		})
	}

	// A disabled block runs nothing, and a published stack is signed by its
	// registry: nothing to warn of.
	for name, plan := range map[string]string{
		"disabled":  strings.Replace(head, "enabled: true", "enabled: false", 1),
		"published": "gitops:\n  enabled: true\n  bindings:\n    - name: a\n      source: acme/data\n",
	} {
		p, err := LoadFromFile(writePlan(t, "p.yaml", plan))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if w := p.Warnings(); len(w) != 0 {
			t.Fatalf("%s: warned: %v", name, w)
		}
	}

	// A verify block without keys is still refused.
	if _, err := LoadFromFile(writePlan(t, "p.yaml", head+"      verify:\n        enabled: true\n")); err == nil || !strings.Contains(err.Error(), "verify needs public_keys") {
		t.Fatalf("got %v", err)
	}
}

// A binding and its policy take only their own keys, in YAML and JSON too:
// a key that is ignored would leave a stack applied in another way than
// written.
func TestGitOpsUnknownKeysAreRefused(t *testing.T) {
	yamlPlan := func(binding, policy string) string {
		return "gitops:\n  enabled: true\n  bindings:\n    - name: a\n" + binding +
			"      forgejo:\n        url: https://f/o/r.git\n      policy:\n        mode: plan-only\n        poll_interval: 'off'\n" + policy
	}
	hclPlan := func(binding, policy string) string {
		return "gitops {\n  enabled = true\n  binding \"a\" {\n" + binding +
			"    forgejo {\n      url = \"https://f/o/r.git\"\n    }\n    policy {\n      mode = \"plan-only\"\n" + policy + "    }\n  }\n}\n"
	}
	jsonPlan := `{"inventory":{"masters":[{"host":"10.0.0.1"}]},"gitops":{"enabled":true,"bindings":[` +
		`{"name":"a","forgejo":{"url":"u"},"policy":{"mode":"plan-only","schedule":"x"}}]}}`
	for name, tc := range map[string]struct{ file, plan, key string }{
		"yaml: a key of the policy": {"p.yaml", yamlPlan("", "        schedule: Mon-Fri\n"), "schedule"},
		"yaml: notify":              {"p.yaml", yamlPlan("", "        notify: chat\n"), "notify"},
		"yaml: release_name":        {"p.yaml", yamlPlan("      release_name: r\n", ""), "release_name"},
		"yaml: atomic":              {"p.yaml", yamlPlan("      atomic: true\n", ""), "atomic"},
		"yaml: max_history":         {"p.yaml", yamlPlan("      max_history: 5\n", ""), "max_history"},
		"yaml: a chart":             {"p.yaml", yamlPlan("      chart: acme/data\n", ""), "chart"},
		"yaml: not enabled":         {"p.yaml", strings.Replace(yamlPlan("      release_name: r\n", ""), "enabled: true", "enabled: false", 1), "release_name"},
		"hcl: a key of the policy":  {"p.hcl", hclPlan("", "      schedule = \"Mon-Fri\"\n"), "schedule"},
		"hcl: release_name":         {"p.hcl", hclPlan("    release_name = \"r\"\n", ""), "release_name"},
		"hcl: atomic":               {"p.hcl", hclPlan("    atomic = true\n", ""), "atomic"},
		"hcl: max_history":          {"p.hcl", hclPlan("    max_history = 5\n", ""), "max_history"},
		"json: a key of the policy": {"p.json", jsonPlan, "schedule"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.file)
			if tc.file == "p.json" {
				// A JSON plan is whole: writePlan puts a head before it.
				if err := os.WriteFile(path, []byte(tc.plan), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				path = writePlan(t, tc.file, tc.plan)
			}
			_, err := LoadFromFile(path)
			if err == nil || !strings.Contains(err.Error(), `unknown key "`+tc.key+`"`) {
				t.Fatalf("got %v", err)
			}
		})
	}

	// The keys a binding has are taken.
	all := yamlPlan("      namespace: n\n      region: r\n      provider: forgejo\n      values: {a: 1}\n", "        prune: true\n")
	if _, err := LoadFromFile(writePlan(t, "p.yaml", all)); err != nil {
		t.Fatal(err)
	}
}

func TestGitOpsResolvedBindings(t *testing.T) {
	path := writePlan(t, "p.yaml", `gitops:
  enabled: true
  debounce_duration: 2s
  log_buffer_size: 9
  bindings:
    - name: a
      github:
        url: https://ghe.example/o/r.git
        api_url: https://api.ghe.example
        auth_secret: "!enc:token"
        ca_cert_pem: "!file:ca.pem"
      webhook:
        secret_key: "!enc:hook"
      verify:
        public_keys: [KEY]
      policy:
        mode: plan-only
      values:
        password: "!enc:value"
        nested:
          list: ["!enc:item", 5]
`)
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "ca.pem"), []byte("PEM"), 0600); err != nil {
		t.Fatal(err)
	}
	plan, err := LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	resolve := func(v string) (string, error) {
		if after, ok := strings.CutPrefix(v, "!enc:"); ok {
			return "plain-" + after, nil
		}
		return v, nil
	}
	got, err := plan.ResolvedGitOpsBindings(resolve)
	if err != nil {
		t.Fatal(err)
	}
	b := got[0]
	repo := b.EffectiveRepo()
	if repo.AuthSecret != "plain-token" || repo.CACertPEM != "PEM" || b.Webhook.SecretKey != "plain-hook" {
		t.Fatalf("got %+v %+v", repo, b.Webhook)
	}
	if b.EffectiveAPIURL() != "https://api.ghe.example" {
		t.Fatalf("api url %s", b.EffectiveAPIURL())
	}
	if b.Values["password"] != "plain-value" {
		t.Fatalf("values %v", b.Values)
	}
	nested := b.Values["nested"].(map[string]any)["list"].([]any)
	if nested[0] != "plain-item" || nested[1] != 5 {
		t.Fatalf("nested %v", nested)
	}
	// The values resolve changed are secrets, redacted from what a run
	// reports (doc/errors.md 2.10).
	slices.Sort(b.SecretValues)
	if strings.Join(b.SecretValues, ",") != "plain-item,plain-value" {
		t.Fatalf("secret values %q", b.SecretValues)
	}
	// What was written stays, also when the binding is resolved again.
	written, _ := b.WrittenValues.(map[string]any)
	if written["password"] != "!enc:value" {
		t.Fatalf("written values %v", b.WrittenValues)
	}
	again, _, err := ResolveGitOps("", []GitOpsBinding{b}, nil, resolve)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again[0].WrittenValues, b.WrittenValues) {
		t.Fatalf("written values %v", again[0].WrittenValues)
	}
	if plan.GitOpsDebounce() != 2*time.Second || plan.GitOpsLogBufferSize() != 9 {
		t.Fatalf("settings %s %d", plan.GitOpsDebounce(), plan.GitOpsLogBufferSize())
	}

	// The plan keeps the encrypted values.
	if orig := plan.AllGitOpsBindings()[0]; orig.EffectiveRepo().AuthSecret != "!enc:token" || orig.Webhook.SecretKey != "!enc:hook" {
		t.Fatalf("the plan was changed: %+v", orig.EffectiveRepo())
	}

	// A value that can't be decrypted is an error.
	if _, err := plan.ResolvedGitOpsBindings(func(v string) (string, error) {
		if strings.HasPrefix(v, "!enc:") {
			return "", errors.New("no key")
		}
		return v, nil
	}); err == nil {
		t.Fatal("expected an error")
	}
}

// A one-line secret read by !file: loses the line break that echo and
// editors write after it; a PEM or known_hosts file stays as it is (review
// G5.1).
func TestGitOpsResolvedBindings_FileSecretsEndWithoutALineBreak(t *testing.T) {
	path := writePlan(t, "p.yaml", `gitops:
  enabled: true
  bindings:
    - name: a
      forgejo:
        url: https://f/o/r.git
        auth_secret: "!file:token"
        ca_cert_pem: "!file:ca.pem"
      webhook:
        secret_key: "!file:hook.secret"
      verify:
        public_keys: [KEY]
      policy:
        mode: plan-only
`)
	dir := filepath.Dir(path)
	for name, content := range map[string]string{"token": "git-token\r\n", "hook.secret": "s3cret\n", "ca.pem": "PEM\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := plan.ResolvedGitOpsBindings(func(v string) (string, error) { return v, nil })
	if err != nil {
		t.Fatal(err)
	}
	repo := got[0].EffectiveRepo()
	if got[0].Webhook.SecretKey != "s3cret" || repo.AuthSecret != "git-token" || repo.CACertPEM != "PEM\n" {
		t.Fatalf("secret_key %q, auth_secret %q, ca_cert_pem %q", got[0].Webhook.SecretKey, repo.AuthSecret, repo.CACertPEM)
	}
}

func TestGitOpsVerifyConfig(t *testing.T) {
	head := "gitops:\n  enabled: true\n  bindings:\n    - name: a\n      forgejo:\n        url: https://f/o/r.git\n      policy:\n        mode: plan-only\n        poll_interval: 'off'\n"
	if _, err := LoadFromFile(writePlan(t, "p.yaml", head+"      verify:\n        public_keys: []\n")); err == nil || !strings.Contains(err.Error(), "public_keys") {
		t.Fatalf("got %v", err)
	}
	plan, err := LoadFromFile(writePlan(t, "p.yaml", head+"      verify:\n        enabled: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if plan.AllGitOpsBindings()[0].Verify.Active() {
		t.Fatal("enabled: false must turn it off")
	}

	path := writePlan(t, "p.hcl", `
gitops {
  enabled = true
  binding "a" {
    forgejo {
      url = "https://f/o/r.git"
    }
    verify {
      public_keys = ["!file:k.asc"]
    }
  }
}
`)
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "k.asc"), []byte("KEY"), 0600); err != nil {
		t.Fatal(err)
	}
	plan, err = LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := plan.ResolvedGitOpsBindings(func(v string) (string, error) { return v, nil })
	if err != nil {
		t.Fatal(err)
	}
	if !got[0].Verify.Active() || got[0].Verify.PublicKeys[0] != "KEY" {
		t.Fatalf("got %+v", got[0].Verify)
	}
	if plan.AllGitOpsBindings()[0].Verify.PublicKeys[0] != "!file:k.asc" {
		t.Fatal("the plan was changed")
	}
	// The default policy applies, and prunes nothing.
	if got[0].PlanOnly() || got[0].Prune() {
		t.Fatalf("policy %+v", got[0].Policy)
	}
}

// The poll interval and the failures of a policy, with their defaults.
func TestGitOpsPolicyPollAndFailures(t *testing.T) {
	zero := 0
	for name, tc := range map[string]struct {
		policy   *GitOpsPolicy
		poll     time.Duration
		failures int
	}{
		"defaults": {nil, DefaultGitOpsPollInterval, DefaultGitOpsMaxFailures},
		"set":      {&GitOpsPolicy{PollInterval: "5m", MaxFailures: &zero}, 5 * time.Minute, 0},
		"off":      {&GitOpsPolicy{PollInterval: GitOpsPollOff}, 0, DefaultGitOpsMaxFailures},
	} {
		t.Run(name, func(t *testing.T) {
			b := &GitOpsBinding{Policy: tc.policy}
			if b.PollInterval() != tc.poll || b.MaxFailures() != tc.failures {
				t.Fatalf("poll %s, failures %d", b.PollInterval(), b.MaxFailures())
			}
		})
	}
}

// A tree binding: the tree block, in YAML and HCL; it has no keys and the
// binding no namespace.
func TestGitOpsTreeBinding(t *testing.T) {
	hcl := "rigger {\n  gitops {\n    enabled = true\n    binding \"cluster\" {\n      region = \"eu-1\"\n" +
		"      forgejo {\n        url     = \"https://f/o/r.git\"\n        subpath = \"cluster-config\"\n      }\n      workbook {}\n" +
		"      policy {\n        mode = \"plan-only\"\n        poll_interval = \"off\"\n      }\n    }\n  }\n}\n"
	plan, err := LoadFromFile(writePlan(t, "p.hcl", hcl))
	if err != nil {
		t.Fatal(err)
	}
	if b := plan.AllGitOpsBindings(); len(b) != 1 || !b[0].IsTree() || b[0].Region != "eu-1" {
		t.Fatalf("bindings %+v", b)
	}

	yaml := "gitops:\n  enabled: true\n  bindings:\n    - name: cluster\n      forgejo:\n        url: https://f/o/r.git\n      workbook: {}\n      policy:\n        mode: plan-only\n        poll_interval: 'off'\n"
	plan, err = LoadFromFile(writePlan(t, "p.yaml", yaml))
	if err != nil {
		t.Fatal(err)
	}
	if b := plan.AllGitOpsBindings(); len(b) != 1 || !b[0].IsTree() {
		t.Fatalf("yaml bindings %+v", b)
	}

	for name, tc := range map[string]struct{ file, plan, want string }{
		"a namespace": {"p.yaml", strings.Replace(yaml, "      workbook: {}\n", "      namespace: apps\n      workbook: {}\n", 1), "a workbook binding has no namespace"},
		"a key":       {"p.yaml", strings.Replace(yaml, "workbook: {}", "workbook:\n        auto_apply: [job]", 1), `unknown key "auto_apply"`},
		// A value that is no mapping made the binding a workbook binding:
		// false most of all (doc/errors.md 3.1).
		"workbook: false":               {"p.yaml", strings.Replace(yaml, "workbook: {}", "workbook: false", 1), "workbook is a block"},
		"workbook: true":                {"p.yaml", strings.Replace(yaml, "workbook: {}", "workbook: true", 1), "workbook is a block"},
		"workbook: []":                  {"p.yaml", strings.Replace(yaml, "workbook: {}", "workbook: []", 1), "workbook is a block"},
		"auto_apply of a stack binding": {"p.yaml", strings.Replace(yaml, "      workbook: {}\n", "", 1) + "        auto_apply: [job]\n", "auto_apply is a key of a workbook binding"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadFromFile(writePlan(t, tc.file, tc.plan)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

// The drift policy: drift for a stack binding, heal for a tree binding, the
// interval.
func TestGitOpsDriftPolicy(t *testing.T) {
	stack := "gitops:\n  enabled: true\n  bindings:\n    - name: a\n      forgejo:\n        url: u\n      policy:\n        mode: plan-only\n        poll_interval: 'off'\n"
	tree := "gitops:\n  enabled: true\n  bindings:\n    - name: a\n      forgejo:\n        url: u\n      workbook: {}\n      policy:\n        mode: plan-only\n        poll_interval: 'off'\n"
	for name, tc := range map[string]struct{ plan, want string }{
		"drift of a stack binding":    {stack + "        drift: heal\n", ""},
		"a bad drift":                 {stack + "        drift: fix\n", `drift "fix" is not report or heal`},
		"heal of a stack binding":     {stack + "        heal: [job]\n", "heal is a key of a workbook binding"},
		"heal of a workbook binding":  {tree + "        heal: [admission-policy]\n", ""},
		"drift of a workbook binding": {tree + "        drift: heal\n", "drift is a key of a stack binding"},
		"a short interval":            {stack + "        drift_interval: 10s\n", "drift_interval \"10s\": a duration of at least 1m0s"},
	} {
		t.Run(name, func(t *testing.T) {
			plan, err := LoadFromFile(writePlan(t, "p.yaml", tc.plan))
			switch {
			case tc.want == "" && err != nil:
				t.Fatal(err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("got %v, want %q", err, tc.want)
			case tc.want == "" && name == "drift of a stack binding":
				if b := plan.AllGitOpsBindings()[0]; !b.Heals() || b.DriftInterval() != DefaultGitOpsDriftInterval {
					t.Fatalf("heals %v, interval %s", b.Heals(), b.DriftInterval())
				}
			}
		})
	}
}

// The tree line of a plan.
func TestPlanTreeLine(t *testing.T) {
	plan, err := LoadFromFile(writePlan(t, "p.hcl", "workbook {\n  path       = \"cluster-config\"\n  prune      = true\n  prune_jobs = true\n}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if plan.Tree == nil || plan.Tree.Path != "cluster-config" || !plan.Tree.Prune || !plan.Tree.PruneJobs || plan.Tree.PruneData {
		t.Fatalf("workbook %+v", plan.Tree)
	}

	for name, tc := range map[string]struct{ plan, want string }{
		"no path":    {"workbook:\n  prune: true\n", "path is the root of the workbook"},
		"a bad mode": {"workbook:\n  path: t\n  mode: dry\n", `mode "dry"`},
		"a key":      {"workbook:\n  path: t\n  watch: true\n", `unknown key "watch"`},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadFromFile(writePlan(t, "p.yaml", tc.plan)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

// Notifications in HCL and YAML, and what the plan refuses of them; the
// URL is resolved as a secret.
func TestGitOpsNotifications(t *testing.T) {
	hclPlan := `
gitops {
  enabled = true
  binding "shop" {
    forgejo { url = "u" }
    policy {
      mode          = "plan-only"
      poll_interval = "off"
    }
  }
  notification "ops" {
    url      = "https://hooks.example/T0/secret"
    format   = "slack"
    events   = ["failed", "drifted"]
    bindings = ["shop"]
  }
}
`
	plan, err := LoadFromFile(writePlan(t, "p.hcl", hclPlan))
	if err != nil {
		t.Fatal(err)
	}
	ns := plan.GitOps.AllNotifications()
	if len(ns) != 1 || ns[0].Name != "ops" || ns[0].Format != NotificationFormatSlack || !ns[0].Wants(NotifyFailed, "shop") ||
		ns[0].Wants(NotifyApplied, "shop") || ns[0].Wants(NotifyFailed, "other") {
		t.Fatalf("notifications %+v", ns)
	}

	base := "gitops:\n  enabled: true\n  bindings:\n    - name: shop\n      forgejo:\n        url: u\n      policy:\n        mode: plan-only\n        poll_interval: 'off'\n  notifications:\n    - name: ops\n"
	plan, err = LoadFromFile(writePlan(t, "p.yaml", base+"      url: \"!enc:abc\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := plan.ResolvedGitOpsNotifications(func(v string) (string, error) {
		return strings.Replace(v, "!enc:abc", "https://hooks.example/x", 1), nil
	})
	if err != nil || resolved[0].URL != "https://hooks.example/x" || plan.GitOps.Notifications[0].URL != "!enc:abc" {
		t.Fatalf("resolved %+v, %v", resolved, err)
	}

	for name, tc := range map[string]struct{ plan, want string }{
		"no url":      {base, "url is required"},
		"not http":    {base + "      url: ftp://x\n", "an http or https URL with a host"},
		"format":      {base + "      url: https://x\n      format: teams\n", `format "teams" is not json, slack or mattermost`},
		"event":       {base + "      url: https://x\n      events: [started]\n", `event "started" is not one of`},
		"binding":     {base + "      url: https://x\n      bindings: [nope]\n", `binding "nope" is not in the plan`},
		"unknown key": {base + "      url: https://x\n      channel: ops\n", `unknown key "channel"`},
		"name twice":  {base + "      url: https://x\n    - name: ops\n      url: https://y\n", "the name is given twice"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadFromFile(writePlan(t, "p.yaml", tc.plan)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

// A binding of a published stack: source, version and registry, without a
// repository, a webhook, verify or values files; mode apply needs no verify.
func TestGitOpsSourceBinding(t *testing.T) {
	base := "gitops:\n  enabled: true\n  bindings:\n    - name: data\n      namespace: data\n"
	plan, err := LoadFromFile(writePlan(t, "p.yaml", base+"      source: acme/data-platform\n      version: \"~> 1.2\"\n      policy:\n        mode: apply\n"))
	if err != nil {
		t.Fatal(err)
	}
	b := plan.AllGitOpsBindings()[0]
	if !b.IsSource() || b.Version != "~> 1.2" || b.RegistryName() != DefaultGitOpsRegistry || b.PlanOnly() {
		t.Fatalf("binding %+v", b)
	}

	hclPlan := "gitops {\n  enabled = true\n  binding \"data\" {\n    source   = \"data-platform\"\n    registry = \"acme\"\n  }\n}\n"
	plan, err = LoadFromFile(writePlan(t, "p.hcl", hclPlan))
	if err != nil {
		t.Fatal(err)
	}
	if b := plan.AllGitOpsBindings()[0]; b.RegistryName() != "acme" || b.Source != "data-platform" {
		t.Fatalf("hcl binding %+v", b)
	}

	for name, tc := range map[string]struct{ plan, want string }{
		"a repository":  {base + "      source: acme/data\n      forgejo:\n        url: u\n", "has no repository"},
		"a webhook":     {base + "      source: acme/data\n      webhook:\n        secret_key: s\n", "has no webhook"},
		"verify":        {base + "      source: acme/data\n      verify:\n        public_keys: [k]\n", "has no verify block"},
		"values files":  {base + "      source: acme/data\n      values_files: [v.vars.hcl]\n", "takes values, not values_files"},
		"a workbook":    {base + "      source: acme/data\n      workbook: {}\n", "a workbook binding has a repository"},
		"a bad name":    {base + "      source: \"https://x/y\"\n", "is not <namespace>/<name> or <name>"},
		"version alone": {base + "      version: \"1.0\"\n      forgejo:\n        url: u\n      policy:\n        mode: plan-only\n        poll_interval: 'off'\n", "version and registry are keys of a binding of a published stack"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadFromFile(writePlan(t, "p.yaml", tc.plan)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

// values_files, sync_registries and cancel_on_shutdown of a binding.
func TestGitOpsBindingAdditions(t *testing.T) {
	base := "gitops:\n  enabled: true\n  bindings:\n    - name: a\n      forgejo:\n        url: u\n"
	plan, err := LoadFromFile(writePlan(t, "p.yaml", base+"      values_files: [values/prod.vars.hcl]\n      sync_registries: [global]\n      policy:\n        mode: plan-only\n        poll_interval: 'off'\n        cancel_on_shutdown: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	b := plan.AllGitOpsBindings()[0]
	if b.ValuesFiles[0] != "values/prod.vars.hcl" || b.SyncRegistries[0] != "global" || !b.Policy.CancelOnShutdown {
		t.Fatalf("binding %+v", b)
	}

	for name, tc := range map[string]struct{ plan, want string }{
		"a file outside":     {base + "      values_files: [../x.vars.hcl]\n      policy:\n        mode: plan-only\n        poll_interval: 'off'\n", "a *.vars.hcl file below the subpath"},
		"not vars.hcl":       {base + "      values_files: [values/x.yaml]\n      policy:\n        mode: plan-only\n        poll_interval: 'off'\n", "a *.vars.hcl file below the subpath"},
		"a workbook":         {base + "      workbook: {}\n      values_files: [v.vars.hcl]\n      policy:\n        mode: plan-only\n        poll_interval: 'off'\n", "a workbook binding takes no values_files"},
		"test value":         {base + "      policy:\n        mode: plan-only\n        test: always\n", `policy test "always" is not off or after-apply`},
		"on_test alone":      {base + "      policy:\n        mode: plan-only\n        on_test_failure: rollback\n", "policy on_test_failure needs test"},
		"on_test value":      {base + "      policy:\n        mode: plan-only\n        test: after-apply\n        on_test_failure: retry\n", `policy on_test_failure "retry" is not report or rollback`},
		"test of a workbook": {base + "      workbook: {}\n      policy:\n        mode: plan-only\n        test: after-apply\n", "policy test and on_test_failure are keys of a stack binding"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadFromFile(writePlan(t, "p.yaml", tc.plan)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

// A values_files entry may name the region (${region}) and end in ? (an
// optional file); another placeholder is refused, naming the binding and the
// entry. The path is checked with the placeholder replaced and the ?
// removed: by the binding's region, else by a stand-in.
func TestValidate_ValuesFilesUnknownPlaceholder(t *testing.T) {
	t.Parallel()

	binding := func(region string, files ...string) *GitOpsBinding {
		return &GitOpsBinding{Name: "web", Region: region, ValuesFiles: files, Forgejo: &RepoConfig{URL: "u"},
			Policy: &GitOpsPolicy{Mode: GitOpsModePlanOnly, PollInterval: GitOpsPollOff}}
	}

	for _, entry := range []string{
		"regions/${region}.vars.hcl",
		"regions/${region}.vars.hcl?",
		"values/${region}/base.vars.hcl",
		"values/prod.vars.hcl?",
		"./values/${region}-${region}.vars.hcl",
	} {
		for _, region := range []string{"", "eu"} {
			if err := ValidateGitOpsBinding(binding(region, entry)); err != nil {
				t.Errorf("%q in region %q: %v", entry, region, err)
			}
		}
	}

	for _, tc := range []struct{ region, entry, want string }{
		{"", "regions/${zone}.vars.hcl", "${region} is the only placeholder"},
		{"eu", "regions/${region}-${zone}.vars.hcl?", "${region} is the only placeholder"},
		{"", "regions/$region.vars.hcl", "${region} is the only placeholder"},
		{"", "regions/${REGION}.vars.hcl", "${region} is the only placeholder"},
		{"", "../${region}.vars.hcl?", "a *.vars.hcl file below the subpath"},
		{"", "regions/${region}.vars.hcl??", "a *.vars.hcl file below the subpath"},
		{"", "regions/${region}.vars.hcl?.bak", "a *.vars.hcl file below the subpath"},
		{"", "?", "a *.vars.hcl file below the subpath"},
		{"..", "${region}/x.vars.hcl", "a *.vars.hcl file below the subpath"},
		{"", "values/../prod.vars.hcl", "a *.vars.hcl file below the subpath"},
		{"eu", "${region}/../prod.vars.hcl?", "a *.vars.hcl file below the subpath"},
		{"", "/etc/prod.vars.hcl", "a *.vars.hcl file below the subpath"},
		{"", "values//prod.vars.hcl", "a *.vars.hcl file below the subpath"},
		{"", "values/prod.vars.hcl/.", "a *.vars.hcl file below the subpath"},
	} {
		err := ValidateGitOpsBinding(binding(tc.region, tc.entry))
		named := fmt.Sprintf("gitops binding web: values file %q: ", tc.entry)
		if err == nil || !strings.Contains(err.Error(), named+tc.want) {
			t.Errorf("%q in region %q: %v, want %q", tc.entry, tc.region, err, named+tc.want)
		}
	}

	// The plan of HCL keeps ${region} as it is written.
	hclPlan := "gitops {\n  enabled = true\n  binding \"web\" {\n    values_files = [\"regions/${region}.vars.hcl?\"]\n" +
		"    forgejo {\n      url = \"u\"\n    }\n    policy {\n      mode          = \"plan-only\"\n      poll_interval = \"off\"\n    }\n  }\n}\n"
	plan, err := LoadFromFile(writePlan(t, "p.hcl", hclPlan))
	if err != nil {
		t.Fatal(err)
	}
	if got := plan.AllGitOpsBindings()[0].ValuesFiles; !slices.Equal(got, []string{"regions/${region}.vars.hcl?"}) {
		t.Fatalf("values_files %q", got)
	}
}

// A region that stands for ${region} is a region name: nothing that could
// name another file, such as a separator, a .. or a space.
func TestCheckRegionName(t *testing.T) {
	t.Parallel()

	for _, region := range []string{"eu", "global", "eu-west_1", "eu.1"} {
		if err := CheckRegionName(region); err != nil {
			t.Errorf("%q: %v", region, err)
		}
	}
	for _, region := range []string{"", "eu/../us", "eu/us", `eu\us`, "..", "eu..us", "eu us", " eu", "eu\n", "-eu"} {
		if err := CheckRegionName(region); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("the region %q is no region name", region)) {
			t.Errorf("%q: %v", region, err)
		}
	}
}

// A self-managed GitLab whose API is not at the root of its host (one
// under a path prefix) is named by api_url, as a GitHub Enterprise Server
// is (review G6.1).
func TestGitOpsGitLabAPIURL(t *testing.T) {
	for _, tc := range []struct{ file, plan string }{
		{"p.yaml", "gitops:\n  enabled: true\n  bindings:\n    - name: a\n      gitlab:\n        url: https://example.com/gitlab/g/p.git\n" +
			"        api_url: https://example.com/gitlab/api/v4\n      policy:\n        mode: plan-only\n        poll_interval: 'off'\n"},
		{"p.hcl", "gitops {\n  enabled = true\n  binding \"a\" {\n    gitlab {\n      url     = \"https://example.com/gitlab/g/p.git\"\n" +
			"      api_url = \"https://example.com/gitlab/api/v4\"\n    }\n    policy {\n      mode = \"plan-only\"\n      poll_interval = \"off\"\n    }\n  }\n}\n"},
	} {
		plan, err := LoadFromFile(writePlan(t, tc.file, tc.plan))
		if err != nil {
			t.Fatalf("%s: %v", tc.file, err)
		}
		b := plan.AllGitOpsBindings()[0]
		if got := b.EffectiveAPIURL(); got != "https://example.com/gitlab/api/v4" {
			t.Fatalf("%s: api url %q", tc.file, got)
		}
	}
}

// auto_apply: [] (apply no stack) stays itself through a save and a load,
// and through JSON; left out it applies every stack (doc/errors.md 3.6).
func TestAutoApplyNoneSurvivesASave(t *testing.T) {
	for name, auto := range map[string]*[]string{"none": {}, "unset": nil, "jobs": {"job"}} {
		t.Run(name, func(t *testing.T) {
			p := validPlan()
			p.Rigger = &RiggerConfig{GitOps: &GitOpsConfig{Enabled: true, Bindings: []GitOpsBinding{{
				Name: "cluster", Tree: &GitOpsTree{},
				Forgejo: &RepoConfig{URL: "https://git.example/o/r.git"},
				Policy:  &GitOpsPolicy{Mode: GitOpsModePlanOnly, AutoApply: auto},
			}}}}
			path := filepath.Join(t.TempDir(), "plan.yaml")
			if err := p.SaveToFile(path); err != nil {
				t.Fatal(err)
			}
			back, err := LoadFromFile(path)
			if err != nil {
				t.Fatal(err)
			}
			got := back.Rigger.GitOps.Bindings[0].Policy.AutoApply
			if (got == nil) != (auto == nil) || (got != nil && strings.Join(*got, ",") != strings.Join(*auto, ",")) {
				t.Fatalf("auto_apply %v after the save, want %v", got, auto)
			}

			raw, _ := json.Marshal(p.Rigger.GitOps.Bindings[0].Policy)
			var policy GitOpsPolicy
			if err := json.Unmarshal(raw, &policy); err != nil || (policy.AutoApply == nil) != (auto == nil) {
				t.Fatalf("auto_apply %v after JSON (%s)", policy.AutoApply, raw)
			}
		})
	}
}

// The daemon runs the bindings of rigger.gitops and gitops with one set of
// notifications: a notification of either block names a binding of the
// other (doc/errors.md 3.9). An unknown binding is still refused.
func TestNotificationNamesABindingOfTheOtherBlock(t *testing.T) {
	binding := func(name string) GitOpsBinding {
		return GitOpsBinding{Name: name, Namespace: "production", Forgejo: &RepoConfig{URL: "https://git.example/o/" + name + ".git"},
			Policy: &GitOpsPolicy{Mode: GitOpsModePlanOnly}}
	}
	plan := func(names ...string) *DeploymentPlan {
		p := validPlan()
		p.Rigger = &RiggerConfig{GitOps: &GitOpsConfig{Enabled: true, Bindings: []GitOpsBinding{binding("platform")}}}
		p.GitOps = &GitOpsConfig{Enabled: true, Bindings: []GitOpsBinding{binding("shop")},
			Notifications: []GitOpsNotification{{Name: "chat", URL: "https://chat.example/hook", Bindings: names}}}
		p.SetDefaults()
		return p
	}
	if err := plan("platform", "shop").Validate(); err != nil {
		t.Fatalf("refused: %v", err)
	}
	if err := plan("nope").Validate(); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("err = %v, want the unknown binding", err)
	}
}

// A binding of another region than the plan's warns: the run refuses it,
// since the plan's servers are of its own region only.
func TestGitOpsBindingOfAnotherRegionWarns(t *testing.T) {
	t.Parallel()

	head := "metadata:\n  region: eu\ngitops:\n  enabled: true\n  bindings:\n    - name: a\n      source: acme/data\n"
	for name, tc := range map[string]struct {
		region string
		want   string // "": no warning
	}{
		"no region":         {"", ""},
		"the plan's region": {"      region: eu\n", ""},
		"another region":    {"      region: us\n", "gitops binding a: region us is not the region of the plan (eu): every region is its own cluster, and the run refuses it"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, err := LoadFromFile(writePlan(t, "p.yaml", head+tc.region))
			if err != nil {
				t.Fatal(err)
			}
			warnings := strings.Join(p.Warnings(), "\n")
			if tc.want == "" && warnings != "" || tc.want != "" && !strings.Contains(warnings, tc.want) {
				t.Fatalf("warnings %q, want %q", warnings, tc.want)
			}
		})
	}
}
