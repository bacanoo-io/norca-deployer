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
