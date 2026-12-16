// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const watchBlock = `
watch {
  listen   = ":9196"
  debounce = "10s"

  self {
    namespace = "apps"
    job       = "api"
  }

  binding "platform" {
    region = "eu-1"

    forgejo {
      url     = "https://git.example/acme/platform"
      branch  = "main"
      subpath = "cluster-config"
    }

    policy {
      mode          = "plan-only"
      poll_interval = "off"
      auto_apply    = ["job"]
    }
  }

  notification "chat" {
    url    = "https://chat.example/hook"
    events = ["failed"]
  }
}
`

func TestLoadConfig_Watch(t *testing.T) {
	t.Parallel()

	cfg, _, err := LoadConfig(writeConfig(t, t.TempDir(), watchBlock), "")
	if err != nil {
		t.Fatal(err)
	}

	w := cfg.Watch
	if w == nil || w.Listen != ":9196" || w.DebounceDuration() != 10*time.Second || len(w.Notifications) != 1 {
		t.Fatalf("watch %+v", w)
	}

	b := w.Binding()
	if b.Name != "platform" || !b.IsTree() || b.Region != "eu-1" || b.Mode() != config.GitOpsModePlanOnly || b.EffectiveRepo().Subpath != "cluster-config" {
		t.Fatalf("binding %+v", b)
	}

	if w.Bindings[0].Tree != nil {
		t.Error("Binding changed the block it was read from")
	}

	if s := w.SelfJob(); s == nil || s.String() != "apps/api" {
		t.Fatalf("self %v", s)
	}
}

func TestLoadConfig_WatchRefused(t *testing.T) {
	t.Parallel()

	repo := "forgejo {\n url = \"https://git.example/a/b\"\n}\n"
	verify := "verify {\n public_keys = [\"KEY\"]\n}\n"
	for _, tt := range []struct {
		name, body, want string
	}{
		{"no binding", "watch {\n listen = \":1\"\n}\n", "a binding block names the workbook"},
		{"two bindings", "watch {\n binding \"a\" {\n" + repo + "}\n binding \"b\" {\n" + repo + "}\n}\n", "one binding block, not 2"},
		{"a namespace", "watch {\n binding \"a\" {\n namespace = \"apps\"\n" + repo + "}\n}\n", "a workbook binding has no namespace"},
		{"a published stack", "watch {\n binding \"a\" {\n source = \"acme/x\"\n}\n}\n", "not as a published stack"},
		{"a bad debounce", "watch {\n debounce = \"soon\"\n binding \"a\" {\n" + repo + "}\n}\n", `debounce "soon"`},
		{"half of TLS", "watch {\n tls_cert = \"c.pem\"\n binding \"a\" {\n" + repo + "}\n}\n", "tls_cert and tls_key go together"},
		{"half a self", "watch {\n self {\n job = \"w\"\n }\n binding \"a\" {\n" + repo + "}\n}\n", "self names the namespace and the job"},
		// The watch block has no plan, so no state directory where apply
		// keeps generated values (review G1).
		{"a generated value", "watch {\n binding \"a\" {\n" + repo + " values = {\n nested = { password = \"!generate:db\" }\n }\n}\n}\n", `"!generate:db": a generated value`},
		{"an NKey", "watch {\n binding \"a\" {\n" + repo + " values = {\n bus = \"!nkey-public:bus\"\n }\n}\n}\n", `"!nkey-public:bus": a generated value`},
		// Nothing makes a generated secret of a binding: it would be the
		// literal text (review of fix/review-2026-12-01, B3).
		{"a generated webhook secret", "watch {\n binding \"a\" {\n" + repo + verify + " webhook {\n secret_key = \"!generate:hook\"\n }\n}\n}\n",
			`webhook.secret_key: "!generate:hook": a generated value`},
		{"a generated token", "watch {\n binding \"a\" {\n" + verify + " forgejo {\n url = \"https://git.example/a/b\"\n auth_secret = \"!generate:tok\"\n }\n}\n}\n",
			`auth_secret: "!generate:tok": a generated value`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, _, err := LoadConfig(writeConfig(t, t.TempDir(), tt.body), "")
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("LoadConfig error %v, want one with %q", err, tt.want)
			}
		})
	}
}

// A watch binding without a verify block is taken: whether the servers
// evaluate stacks in a process of their own is known only when it runs.
// The startup configuration warns of the rule, as validate does for a plan.
func TestLoadConfig_WatchWarnsOfAnUnsignedBinding(t *testing.T) {
	t.Parallel()

	repo := "forgejo {\n url = \"https://git.example/a/b\"\n}\n"
	for name, tc := range map[string]struct {
		binding string
		want    string
	}{
		"apply":            {repo, "watch: gitops binding a: mode apply needs a verify block"},
		"a polled plan":    {repo + "policy {\n mode = \"plan-only\"\n}\n", "watch: gitops binding a: a plan-only binding that a webhook or the poll runs"},
		"a plan by hand":   {repo + "policy {\n mode = \"plan-only\"\n poll_interval = \"off\"\n}\n", ""},
		"a signed binding": {repo + "verify {\n public_keys = [\"KEY\"]\n}\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, warnings, err := LoadConfig(writeConfig(t, t.TempDir(), "watch {\n binding \"a\" {\n"+tc.binding+"}\n}\n"), "")
			if err != nil {
				t.Fatal(err)
			}

			got := strings.Join(warnings, "\n")
			if tc.want == "" {
				if strings.Contains(got, "verify") {
					t.Fatalf("warned: %s", got)
				}

				return
			}

			if !strings.Contains(got, tc.want) || !strings.Contains(got, "checked when the binding runs") {
				t.Fatalf("warnings %q, want %q", got, tc.want)
			}
		})
	}
}

// Without a self block, a watcher that runs as a Norca job knows its job
// from the task environment.
func TestWatchConfig_SelfFromTheTaskEnvironment(t *testing.T) {
	t.Setenv(envJobID, "norca-platform")
	t.Setenv(envNamespace, "platform")

	if s := (&WatchConfig{}).SelfJob(); s == nil || s.String() != "platform/norca-platform" {
		t.Fatalf("self %v", s)
	}

	if s := (&WatchConfig{Self: &SelfJob{Namespace: "a", Job: "b"}}).SelfJob(); s.String() != "a/b" {
		t.Fatalf("the self block does not win: %v", s)
	}

	t.Setenv(envJobID, "")

	if s := (*WatchConfig)(nil).SelfJob(); s != nil {
		t.Fatalf("self %v outside a job", s)
	}
}

// The watcher never applies a stack that changes its own job, and holds the
// stacks after it.
func TestBindingApplier_Self(t *testing.T) {
	t.Parallel()

	origin := &gitops.Origin{Commit: strings.Repeat("a", 40)}
	// The guards allow deletes: the self guard holds what they let pass.
	binding := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModeApply, Prune: true}}
	self := &SelfJob{Namespace: "apps", Job: "api"}

	for _, tt := range []struct {
		name    string
		apps    string
		applies string
		held    bool
	}{
		{name: "an update of the job", apps: planOf("workbook-ns-apps", "apps", "upgrade", `{"kind":"job","name":"api","action":"update"}`), held: true},
		{name: "a delete of the job", apps: planOf("workbook-ns-apps", "apps", "upgrade", `{"kind":"job","name":"api","action":"delete"}`), held: true},
		{name: "an install with the job", apps: planOf("workbook-ns-apps", "apps", "install", ""), held: true},
		{name: "another job", apps: planOf("workbook-ns-apps", "apps", "upgrade", `{"kind":"job","name":"worker","action":"update"}`), applies: "apps,web"},
		{name: "a Variable", apps: planOf("workbook-ns-apps", "apps", "upgrade", `{"kind":"variable","name":"api","action":"update"}`), applies: "apps,web"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := &cluster{members: oneServer, plans: map[string]string{
				"default": planOf("workbook-cluster", "default", "unchanged", ""),
				"apps":    tt.apps,
				"web":     planOf("workbook-ns-web", "web", "upgrade", `{"kind":"job","name":"site","action":"update"}`),
			}}

			res, err := (&BindingApplier{Self: self, PruneJobs: true}).ApplyTree(context.Background(), binding, fetchedTree(), origin, c, func(gitops.Event) {}, nil)
			if err != nil {
				t.Fatal(err)
			}

			if got := strings.Join(c.applies, ","); got != tt.applies {
				t.Errorf("applies %q, want %q", got, tt.applies)
			}

			if tt.held {
				if res.Stacks[1].Outcome != gitops.OutcomeHeld || !strings.Contains(res.Stacks[1].Reason, "the watcher's own job apps/api") {
					t.Errorf("apps %+v", res.Stacks[1])
				}

				if res.Stacks[2].Outcome != gitops.OutcomeHeld {
					t.Errorf("web %+v", res.Stacks[2])
				}
			}
		})
	}
}

func TestBindingApplier_SelfIsNeverHealed(t *testing.T) {
	t.Parallel()

	b := &config.GitOpsBinding{Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Heal: []string{"job"}}}
	a := &BindingApplier{Self: &SelfJob{Namespace: "platform", Job: "watch"}}
	drift := func(ns, name string) []gitops.DriftedRelease {
		return []gitops.DriftedRelease{{Namespace: ns, Release: "workbook-ns-" + ns, Resources: []gitops.DriftResource{{Type: "job", Name: name, Reason: "modified"}}}}
	}

	if ok, err := a.HealAllowed(b, drift("platform", "watch")); err != nil || ok {
		t.Errorf("own job healed: %v, %v", ok, err)
	}

	if ok, err := a.HealAllowed(b, drift("platform", "other")); err != nil || !ok {
		t.Errorf("another job not healed: %v, %v", ok, err)
	}

	if ok, err := a.HealAllowed(b, drift("apps", "watch")); err != nil || !ok {
		t.Errorf("a job of the same name in another namespace not healed: %v, %v", ok, err)
	}
}

// A run keeps the graph of its tree for the API of tree watch.
func TestBindingApplier_Graph(t *testing.T) {
	t.Parallel()

	a := &BindingApplier{}
	if _, _, ok, _ := a.RenderGraph("cluster", "text"); ok {
		t.Fatal("a graph before a run")
	}

	c := &cluster{members: oneServer, plans: map[string]string{
		"default": planOf("workbook-cluster", "default", "unchanged", ""),
		"apps":    planOf("workbook-ns-apps", "apps", "unchanged", ""),
		"web":     planOf("workbook-ns-web", "web", "unchanged", ""),
	}}
	b := &config.GitOpsBinding{Name: "cluster", Tree: &config.GitOpsTree{}, Policy: &config.GitOpsPolicy{Mode: config.GitOpsModePlanOnly}}
	fetched := fetchedTree()
	if _, err := a.ApplyTree(context.Background(), b, fetched, nil, c, func(gitops.Event) {}, nil); err != nil {
		t.Fatal(err)
	}

	commit, out, ok, err := a.RenderGraph("cluster", "text")
	if err != nil || !ok || commit != fetched.CommitSHA || !strings.HasPrefix(string(out), "1. workbook-cluster\n") {
		t.Fatalf("graph %q, %q, %v, %v", commit, out, ok, err)
	}
	if _, out, _, err := a.RenderGraph("cluster", "json"); err != nil || !strings.Contains(string(out), `"stack":"workbook-ns-apps"`) {
		t.Fatalf("json %s, %v", out, err)
	}
	if _, _, _, err := a.RenderGraph("cluster", "svg"); err == nil {
		t.Fatal("an unknown format is accepted")
	}
}
