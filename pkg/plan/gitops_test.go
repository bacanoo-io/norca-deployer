// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"strings"
	"testing"
)

// provider names the forge API a binding uses; the repository block gives
// the URL, the credentials and the other repository settings. Any provider
// goes with any block, and the settings are read from the block that is
// there.
func TestGitOpsProviderAndRepositoryBlock(t *testing.T) {
	for _, provider := range []string{"", "forgejo", "gitea", "github", "gitlab"} {
		for _, block := range []string{"forgejo", "gitea", "github", "gitlab"} {
			t.Run(provider+"/"+block, func(t *testing.T) {
				binding := "gitops:\n  enabled: true\n  bindings:\n    - name: a\n"
				if provider != "" {
					binding += "      provider: " + provider + "\n"
				}
				binding += "      policy: {mode: plan-only}\n      " + block + ":\n        url: https://git.example/o/r.git\n        auth_secret: token\n"
				plan, err := LoadFromFile(writePlan(t, "p.yaml", binding))
				if err != nil {
					t.Fatal(err)
				}
				want := provider
				if want == "" {
					want = block
				}
				b := plan.AllGitOpsBindings()[0]
				if b.EffectiveProvider() != want || b.EffectiveRepo().URL != "https://git.example/o/r.git" {
					t.Fatalf("provider %q, repository %+v", b.EffectiveProvider(), b.EffectiveRepo())
				}

				resolved, err := plan.ResolvedGitOpsBindings(func(v string) (string, error) { return "resolved-" + v, nil })
				if err != nil {
					t.Fatal(err)
				}
				r := resolved[0].EffectiveRepo()
				if r.URL != "https://git.example/o/r.git" || r.AuthSecret != "resolved-token" {
					t.Fatalf("resolved repository %+v", r)
				}
				// The plan keeps its own values.
				if plan.AllGitOpsBindings()[0].EffectiveRepo().AuthSecret != "token" {
					t.Fatal("the plan's binding was changed")
				}

				// The url of the block that is there is required.
				noURL := strings.Replace(binding, "        url: https://git.example/o/r.git\n", "", 1)
				if _, err := LoadFromFile(writePlan(t, "p.yaml", noURL)); err == nil || !strings.Contains(err.Error(), "the url of the "+block+" block is required") {
					t.Fatalf("without url: %v", err)
				}
			})
		}
	}
}

// A binding pinned with ref takes no branch and no webhook that filters on
// branches: a push to such a branch would make the daemon deploy that
// branch in place of the pinned revision, and the next apply go back.
func TestGitOpsRefIsPinned(t *testing.T) {
	head := "gitops:\n  enabled: true\n  bindings:\n    - name: a\n      policy: {mode: plan-only}\n      forgejo:\n        url: https://git.example/o/r.git\n"
	tests := []struct {
		name, binding, err string
	}{
		{"ref", head + "        ref: v1.4.0\n", ""},
		{"ref with a webhook", head + "        ref: v1.4.0\n      webhook: {secret_key: s}\n", ""},
		{"ref with tag filters", head + "        ref: v1.4.0\n      webhook: {secret_key: s, filter_tags: [\"v*\"]}\n", ""},
		{"branch with branch filters", head + "        branch: main\n      webhook: {secret_key: s, filter_branches: [main]}\n", ""},
		{"branch and ref", head + "        branch: main\n        ref: v1.4.0\n", "branch and ref exclude each other"},
		{"ref with branch filters", head + "        ref: v1.4.0\n      webhook: {secret_key: s, filter_branches: [main]}\n", "webhook.filter_branches"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := LoadFromFile(writePlan(t, "p.yaml", tt.binding))
			if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Fatalf("got %v, want %q", err, tt.err)
			}
		})
	}
}
